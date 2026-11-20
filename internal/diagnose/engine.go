package diagnose

import (
	"sort"
	"strings"

	"github.com/EsmeAbha/kubectl-why/internal/cluster"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Rule is one check. Kind is the object kind it runs on. Check returns zero or more
// findings; the engine fills in Rule and Object.
type Rule struct {
	ID       string
	Kind     string
	Category string
	Title    string
	check    func(c *Ctx, obj metav1.Object) []Finding
}

// Ctx is what a rule sees: the snapshot and the run options.
type Ctx struct {
	S     *cluster.Snapshot
	Opts  Options
	cache map[string]any
}

// Options are the engine knobs.
type Options struct {
	// Logs enables fetching the previous container's log for crash findings.
	Logs bool
	// LogLines is how many lines to fetch (default 20).
	LogLines int64
}

func podRule(id, cat, title string, f func(*Ctx, *corev1.Pod) []Finding) Rule {
	return Rule{ID: id, Kind: "Pod", Category: cat, Title: title, check: func(c *Ctx, o metav1.Object) []Finding { return f(c, o.(*corev1.Pod)) }}
}

func deployRule(id, cat, title string, f func(*Ctx, *appsv1.Deployment) []Finding) Rule {
	return Rule{ID: id, Kind: "Deployment", Category: cat, Title: title, check: func(c *Ctx, o metav1.Object) []Finding { return f(c, o.(*appsv1.Deployment)) }}
}

func svcRule(id, cat, title string, f func(*Ctx, *corev1.Service) []Finding) Rule {
	return Rule{ID: id, Kind: "Service", Category: cat, Title: title, check: func(c *Ctx, o metav1.Object) []Finding { return f(c, o.(*corev1.Service)) }}
}

func pvcRule(id, cat, title string, f func(*Ctx, *corev1.PersistentVolumeClaim) []Finding) Rule {
	return Rule{ID: id, Kind: "PersistentVolumeClaim", Category: cat, Title: title, check: func(c *Ctx, o metav1.Object) []Finding { return f(c, o.(*corev1.PersistentVolumeClaim)) }}
}

func nodeRule(id, cat, title string, f func(*Ctx, *corev1.Node) []Finding) Rule {
	return Rule{ID: id, Kind: "Node", Category: cat, Title: title, check: func(c *Ctx, o metav1.Object) []Finding { return f(c, o.(*corev1.Node)) }}
}

// Rules returns every rule, in a stable order.
func Rules() []Rule {
	var all []Rule
	all = append(all, schedulingRules()...)
	all = append(all, volumeRules()...)
	all = append(all, imageRules()...)
	all = append(all, crashRules()...)
	all = append(all, probeRules()...)
	all = append(all, configRules()...)
	all = append(all, podLifecycleRules()...)
	all = append(all, deploymentRules()...)
	all = append(all, serviceRules()...)
	all = append(all, pvcRules()...)
	all = append(all, nodeRules()...)
	return all
}

// Engine runs rules over a snapshot.
type Engine struct {
	ctx   *Ctx
	rules []Rule
}

// New returns an engine over s.
func New(s *cluster.Snapshot, opts Options) *Engine {
	if opts.LogLines <= 0 {
		opts.LogLines = 20
	}
	s.Index()
	return &Engine{ctx: &Ctx{S: s, Opts: opts}, rules: Rules()}
}

func (e *Engine) run(kind string, obj metav1.Object, ref Ref) []Finding {
	var out []Finding
	for _, r := range e.rules {
		if r.Kind != kind {
			continue
		}
		for _, f := range r.check(e.ctx, obj) {
			f.Rule = r.ID
			if f.Object.Name == "" {
				f.Object = ref
			}
			out = append(out, f)
		}
	}
	SortFindings(out)
	return out
}

// Pod diagnoses one pod.
func (e *Engine) Pod(p *corev1.Pod) []Finding {
	return e.run("Pod", p, Ref{Kind: "Pod", Namespace: p.Namespace, Name: p.Name})
}

// Node diagnoses one node.
func (e *Engine) Node(n *corev1.Node) []Finding {
	return e.run("Node", n, Ref{Kind: "Node", Name: n.Name})
}

// PVC diagnoses one claim.
func (e *Engine) PVC(p *corev1.PersistentVolumeClaim) []Finding {
	return e.run("PersistentVolumeClaim", p, Ref{Kind: "PersistentVolumeClaim", Namespace: p.Namespace, Name: p.Name})
}

// Service diagnoses one Service.
func (e *Engine) Service(svc *corev1.Service) []Finding {
	return e.run("Service", svc, Ref{Kind: "Service", Namespace: svc.Namespace, Name: svc.Name})
}

// Deployment diagnoses a Deployment and the pods of its current ReplicaSet. Pod findings
// that are the same across pods are reported once, with the other pods in AlsoAffects.
func (e *Engine) Deployment(d *appsv1.Deployment) []Finding {
	out := e.run("Deployment", d, Ref{Kind: "Deployment", Namespace: d.Namespace, Name: d.Name})
	pods := DeploymentPods(e.ctx.S, d)
	type group struct {
		f    Finding
		more []string
	}
	groups := map[string]*group{}
	var order []string
	for _, p := range pods {
		for _, f := range e.Pod(p) {
			k := f.Rule + "|" + stripName(f.Summary, p.Name)
			if g, ok := groups[k]; ok {
				g.more = append(g.more, "pod/"+p.Name)
				continue
			}
			groups[k] = &group{f: f}
			order = append(order, k)
		}
	}
	for _, k := range order {
		g := groups[k]
		g.f.AlsoAffects = g.more
		out = append(out, g.f)
	}
	SortFindings(out)
	return out
}

func stripName(s, name string) string { return strings.ReplaceAll(s, name, "<pod>") }

// DeploymentPods returns the pods of a Deployment's newest ReplicaSet (the one a rollout is
// waiting on). If ReplicaSets are not visible it falls back to the selector.
func DeploymentPods(s *cluster.Snapshot, d *appsv1.Deployment) []*corev1.Pod {
	rss := OwnedReplicaSets(s, d)
	if len(rss) == 0 {
		sel, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
		if err != nil {
			return nil
		}
		return s.PodsMatching(d.Namespace, sel)
	}
	newest := rss[0]
	var out []*corev1.Pod
	for i := range s.Pods {
		p := &s.Pods[i]
		if p.Namespace == d.Namespace && isOwnedBy(p.OwnerReferences, "ReplicaSet", newest.Name, newest.UID) {
			out = append(out, p)
		}
	}
	return out
}

// OwnedReplicaSets returns a Deployment's ReplicaSets, newest revision first.
func OwnedReplicaSets(s *cluster.Snapshot, d *appsv1.Deployment) []*appsv1.ReplicaSet {
	var out []*appsv1.ReplicaSet
	for i := range s.ReplicaSets {
		rs := &s.ReplicaSets[i]
		if rs.Namespace == d.Namespace && isOwnedBy(rs.OwnerReferences, "Deployment", d.Name, d.UID) {
			out = append(out, rs)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return revision(out[i]) > revision(out[j]) })
	return out
}

func revision(rs *appsv1.ReplicaSet) int {
	n := 0
	for _, ch := range rs.Annotations["deployment.kubernetes.io/revision"] {
		if ch < '0' || ch > '9' {
			return n
		}
		n = n*10 + int(ch-'0')
	}
	return n
}

func isOwnedBy(refs []metav1.OwnerReference, kind, name string, uid types.UID) bool {
	for _, r := range refs {
		if r.Kind == kind && r.Name == name && (uid == "" || r.UID == uid) {
			return true
		}
	}
	return false
}

// Owner returns "deploy/x", "rs/x", "sts/x"... for a pod, following ReplicaSet to Deployment.
func Owner(s *cluster.Snapshot, p *corev1.Pod) string {
	for _, r := range p.OwnerReferences {
		if r.Controller == nil || !*r.Controller {
			continue
		}
		if r.Kind == "ReplicaSet" {
			for i := range s.ReplicaSets {
				rs := &s.ReplicaSets[i]
				if rs.Namespace == p.Namespace && rs.Name == r.Name {
					for _, o := range rs.OwnerReferences {
						if o.Kind == "Deployment" {
							return "deploy/" + o.Name
						}
					}
				}
			}
			return "rs/" + r.Name
		}
		return strings.ToLower(r.Kind) + "/" + r.Name
	}
	return ""
}

// Report is the result for one object in a scan.
type Report struct {
	Object   Ref       `json:"object"`
	Owner    string    `json:"owner,omitempty"`
	Findings []Finding `json:"findings"`
}

// Scan diagnoses every object in the snapshot and returns the ones with findings of
// warning severity or worse. Pods owned by a Deployment are reported under the Deployment
// only when the Deployment has findings of its own; otherwise each pod is listed.
func (e *Engine) Scan() []Report {
	s := e.ctx.S
	var out []Report
	add := func(ref Ref, owner string, fs []Finding) {
		var keep []Finding
		for _, f := range fs {
			if f.Severity != Info {
				keep = append(keep, f)
			}
		}
		if len(keep) > 0 {
			out = append(out, Report{Object: ref, Owner: owner, Findings: keep})
		}
	}
	for i := range s.Nodes {
		n := &s.Nodes[i]
		add(Ref{Kind: "Node", Name: n.Name}, "", e.Node(n))
	}
	for i := range s.Deployments {
		d := &s.Deployments[i]
		add(Ref{Kind: "Deployment", Namespace: d.Namespace, Name: d.Name}, "", e.run("Deployment", d, Ref{Kind: "Deployment", Namespace: d.Namespace, Name: d.Name}))
	}
	for i := range s.Pods {
		p := &s.Pods[i]
		add(Ref{Kind: "Pod", Namespace: p.Namespace, Name: p.Name}, Owner(s, p), e.Pod(p))
	}
	for i := range s.Services {
		svc := &s.Services[i]
		add(Ref{Kind: "Service", Namespace: svc.Namespace, Name: svc.Name}, "", e.Service(svc))
	}
	for i := range s.PVCs {
		p := &s.PVCs[i]
		add(Ref{Kind: "PersistentVolumeClaim", Namespace: p.Namespace, Name: p.Name}, "", e.PVC(p))
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if wa, wb := Worst(a.Findings).rank(), Worst(b.Findings).rank(); wa != wb {
			return wa < wb
		}
		if a.Object.Namespace != b.Object.Namespace {
			return a.Object.Namespace < b.Object.Namespace
		}
		return a.Object.Short() < b.Object.Short()
	})
	return out
}
