package diagnose

import (
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// The scheduling rules re-run the scheduler's main filters against every node, so they can
// say *which* nodes were rejected and *by how much*, even when the scheduler's own message
// has been truncated or the FailedScheduling event has expired. They model: cordoned nodes,
// nodeSelector, required node affinity, taints, resource requests (CPU, memory,
// ephemeral-storage, pods, extended resources) and topology spread (DoNotSchedule). They do
// not model inter-pod affinity, host ports, volume topology or scheduler plugins; when those
// are the cause, sched-unschedulable quotes the scheduler instead.

type reasonKind string

const (
	rCordoned  reasonKind = "cordoned"
	rSelector  reasonKind = "selector"
	rAffinity  reasonKind = "affinity"
	rTaint     reasonKind = "taint"
	rResources reasonKind = "resources"
	rTopology  reasonKind = "topology"
)

type shortage struct {
	Name        corev1.ResourceName
	Need, Free  resource.Quantity
	Allocatable resource.Quantity
}

type nodeFit struct {
	Node      *corev1.Node
	Reasons   map[reasonKind]string
	Shortages []shortage
}

func (n nodeFit) fits() bool { return len(n.Reasons) == 0 }

type schedResult struct {
	Requests corev1.ResourceList
	Nodes    []nodeFit
	Feasible int
	// Topology domains (key -> domain -> matching pod count), for the evidence.
	Spread []spreadInfo
}

type spreadInfo struct {
	Constraint corev1.TopologySpreadConstraint
	Counts     map[string]int
	Min        int
	Allowed    []string
	NoDomain   bool
}

func unscheduled(p *corev1.Pod) bool {
	return p.Spec.NodeName == "" && !terminal(p) && p.DeletionTimestamp == nil
}

func (c *Ctx) cached(k string, f func() any) any {
	if c.cache == nil {
		c.cache = map[string]any{}
	}
	if v, ok := c.cache[k]; ok {
		return v
	}
	v := f()
	c.cache[k] = v
	return v
}

func (c *Ctx) simulate(p *corev1.Pod) *schedResult {
	return c.cached("sched/"+p.Namespace+"/"+p.Name, func() any { return simulate(c, p) }).(*schedResult)
}

func simulate(c *Ctx, p *corev1.Pod) *schedResult {
	res := &schedResult{Requests: podRequests(p)}
	for i := range c.S.Nodes {
		n := &c.S.Nodes[i]
		fit := nodeFit{Node: n, Reasons: map[reasonKind]string{}}

		if n.Spec.Unschedulable && !tolerates(p.Spec.Tolerations, corev1.Taint{Key: "node.kubernetes.io/unschedulable", Effect: corev1.TaintEffectNoSchedule}) {
			fit.Reasons[rCordoned] = "cordoned (spec.unschedulable=true)"
		}
		var miss []string
		for _, k := range sortedKeys(p.Spec.NodeSelector) {
			if got, ok := n.Labels[k]; !ok || got != p.Spec.NodeSelector[k] {
				if ok {
					miss = append(miss, fmt.Sprintf("%s=%s (node has %s)", k, p.Spec.NodeSelector[k], got))
				} else {
					miss = append(miss, fmt.Sprintf("%s=%s (label missing)", k, p.Spec.NodeSelector[k]))
				}
			}
		}
		if len(miss) > 0 {
			fit.Reasons[rSelector] = strings.Join(miss, ", ")
		}
		if a := p.Spec.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
			terms := a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			if !matchNodeSelectorTerms(terms, n) {
				fit.Reasons[rAffinity] = "no required nodeAffinity term matches"
			}
		}
		var untol []string
		for _, t := range n.Spec.Taints {
			if t.Effect == corev1.TaintEffectPreferNoSchedule {
				continue
			}
			if !tolerates(p.Spec.Tolerations, t) {
				untol = append(untol, taintString(t))
			}
		}
		if len(untol) > 0 {
			fit.Reasons[rTaint] = strings.Join(untol, ", ")
		}
		fit.Shortages = shortages(c, p, n, res.Requests)
		if len(fit.Shortages) > 0 {
			var parts []string
			for _, s := range fit.Shortages {
				parts = append(parts, "Insufficient "+string(s.Name))
			}
			fit.Reasons[rResources] = strings.Join(parts, ", ")
		}
		res.Nodes = append(res.Nodes, fit)
	}
	topologyFilter(c, p, res)
	for _, n := range res.Nodes {
		if n.fits() {
			res.Feasible++
		}
	}
	return res
}

func taintString(t corev1.Taint) string {
	if t.Value == "" {
		return fmt.Sprintf("%s:%s", t.Key, t.Effect)
	}
	return fmt.Sprintf("%s=%s:%s", t.Key, t.Value, t.Effect)
}

// shortages compares the pod's requests with what is free on the node: allocatable minus
// the requests of every non-terminal pod already bound to it.
func shortages(c *Ctx, p *corev1.Pod, n *corev1.Node, req corev1.ResourceList) []shortage {
	used := corev1.ResourceList{}
	podCount := int64(0)
	for _, other := range c.S.PodsOnNode(n.Name) {
		if terminal(other) || (other.Namespace == p.Namespace && other.Name == p.Name) {
			continue
		}
		podCount++
		for k, v := range podRequests(other) {
			q := used[k]
			q.Add(v)
			used[k] = q
		}
	}
	var out []shortage
	names := make([]string, 0, len(req))
	for k := range req {
		names = append(names, string(k))
	}
	sort.Strings(names)
	for _, name := range names {
		rn := corev1.ResourceName(name)
		need := req[rn]
		if need.IsZero() {
			continue
		}
		alloc, ok := n.Status.Allocatable[rn]
		if !ok {
			// A node that does not advertise a standard resource is treated as having none of
			// it, except ephemeral storage, which nodes may omit.
			if rn == corev1.ResourceEphemeralStorage {
				continue
			}
			alloc = resource.Quantity{}
		}
		free := alloc.DeepCopy()
		free.Sub(used[rn])
		if need.Cmp(free) > 0 {
			out = append(out, shortage{Name: rn, Need: need.DeepCopy(), Free: free, Allocatable: alloc})
		}
	}
	if maxPods, ok := n.Status.Allocatable[corev1.ResourcePods]; ok && podCount+1 > maxPods.Value() {
		out = append(out, shortage{Name: corev1.ResourcePods, Need: *resource.NewQuantity(1, resource.DecimalSI),
			Free: *resource.NewQuantity(maxPods.Value()-podCount, resource.DecimalSI), Allocatable: maxPods})
	}
	return out
}

// topologyFilter applies DoNotSchedule topology spread constraints to the nodes that pass
// every other filter, using the scheduler's definition of skew: placing the pod in domain D
// is allowed if count(D)+1 - min(count over eligible domains) <= maxSkew.
func topologyFilter(c *Ctx, p *corev1.Pod, res *schedResult) {
	for _, tsc := range p.Spec.TopologySpreadConstraints {
		if tsc.WhenUnsatisfiable != corev1.DoNotSchedule {
			continue
		}
		info := spreadInfo{Constraint: tsc, Counts: map[string]int{}}
		// Domains come from nodes that match the pod's nodeSelector/affinity (the default
		// nodeAffinityPolicy is Honor); taints are ignored (nodeTaintsPolicy default Ignore).
		for _, nf := range res.Nodes {
			if nf.Reasons[rSelector] != "" || nf.Reasons[rAffinity] != "" {
				continue
			}
			if v, ok := nf.Node.Labels[tsc.TopologyKey]; ok {
				info.Counts[v] += 0
			}
		}
		if len(info.Counts) == 0 {
			info.NoDomain = true
			for i := range res.Nodes {
				if res.Nodes[i].fits() {
					res.Nodes[i].Reasons[rTopology] = fmt.Sprintf("node has no %q label", tsc.TopologyKey)
				}
			}
			res.Spread = append(res.Spread, info)
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(tsc.LabelSelector)
		if err != nil {
			continue
		}
		for i := range c.S.Pods {
			o := &c.S.Pods[i]
			if o.Namespace != p.Namespace || o.Spec.NodeName == "" || terminal(o) || !sel.Matches(labels.Set(o.Labels)) {
				continue
			}
			n := c.S.Node(o.Spec.NodeName)
			if n == nil {
				continue
			}
			if v, ok := n.Labels[tsc.TopologyKey]; ok {
				if _, known := info.Counts[v]; known {
					info.Counts[v]++
				}
			}
		}
		info.Min = -1
		for _, n := range info.Counts {
			if info.Min < 0 || n < info.Min {
				info.Min = n
			}
		}
		if tsc.MinDomains != nil && int(*tsc.MinDomains) > len(info.Counts) {
			info.Min = 0
		}
		for _, d := range sortedKeys(info.Counts) {
			if info.Counts[d]+1-info.Min <= int(tsc.MaxSkew) {
				info.Allowed = append(info.Allowed, d)
			}
		}
		for i := range res.Nodes {
			nf := &res.Nodes[i]
			if !nf.fits() {
				continue
			}
			v, ok := nf.Node.Labels[tsc.TopologyKey]
			if !ok {
				nf.Reasons[rTopology] = fmt.Sprintf("node has no %q label", tsc.TopologyKey)
			} else if !contains(info.Allowed, v) {
				nf.Reasons[rTopology] = fmt.Sprintf("%s=%s already has %d matching pods (min %d, maxSkew %d)", tsc.TopologyKey, v, info.Counts[v], info.Min, tsc.MaxSkew)
			}
		}
		res.Spread = append(res.Spread, info)
	}
}

// schedulerSays returns the scheduler's own explanation, from the PodScheduled condition
// and the latest FailedScheduling event.
func schedulerSays(c *Ctx, p *corev1.Pod) []string {
	var out []string
	if cond := podCondition(p, corev1.PodScheduled); cond != nil && cond.Status == corev1.ConditionFalse && cond.Message != "" {
		out = append(out, fmt.Sprintf("status.conditions[PodScheduled]: %s: %s", cond.Reason, oneLine(cond.Message, 400)))
	}
	if e := lastEvent(matchingEvents(podEvents(c, p), "", "FailedScheduling")); e != nil {
		out = append(out, describeEvent(c.S.Now, e))
	}
	return out
}

func schedPreamble(c *Ctx, p *corev1.Pod, res *schedResult) []string {
	ev := []string{fmt.Sprintf("spec.nodeName is empty: the pod fits on %d of %d nodes", res.Feasible, len(res.Nodes))}
	return append(ev, schedulerSays(c, p)...)
}

func nodesWith(res *schedResult, k reasonKind) []nodeFit {
	var out []nodeFit
	for _, n := range res.Nodes {
		if _, ok := n.Reasons[k]; ok {
			out = append(out, n)
		}
	}
	return out
}

func schedVerify(p *corev1.Pod) []string {
	return []string{
		fmt.Sprintf("kubectl get events%s --field-selector involvedObject.name=%s,reason=FailedScheduling", nsFlag(p.Namespace), p.Name),
	}
}

// schedRule builds a rule that fires when no node fits and some nodes fail for reason k.
func schedRule(id, title string, k reasonKind, build func(c *Ctx, p *corev1.Pod, res *schedResult, nodes []nodeFit) Finding) Rule {
	return podRule(id, "scheduling", title, func(c *Ctx, p *corev1.Pod) []Finding {
		if !unscheduled(p) || c.S.Unavailable["nodes"] || len(c.S.Nodes) == 0 {
			return nil
		}
		res := c.simulate(p)
		if res.Feasible > 0 {
			return nil
		}
		nodes := nodesWith(res, k)
		if len(nodes) == 0 {
			return nil
		}
		f := build(c, p, res, nodes)
		f.Severity = Error
		f.Evidence = append(schedPreamble(c, p, res), f.Evidence...)
		f.Verify = append(f.Verify, schedVerify(p)...)
		return []Finding{f}
	})
}

func nodeNames(nodes []nodeFit) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.Node.Name
	}
	return out
}

func schedulingRules() []Rule {
	return []Rule{
		schedRule("sched-insufficient-resources", "Not enough free CPU, memory or other resources on any node", rResources,
			func(c *Ctx, p *corev1.Pod, res *schedResult, nodes []nodeFit) Finding {
				var ev []string
				var reqParts []string
				for _, k := range sortedKeys(toStringMap(res.Requests)) {
					q := res.Requests[corev1.ResourceName(k)]
					if !q.IsZero() {
						reqParts = append(reqParts, k+"="+formatQty(corev1.ResourceName(k), q))
					}
				}
				ev = append(ev, "pod requests (all containers, as the scheduler counts them): "+strings.Join(reqParts, ", "))
				names := map[string]bool{}
				for _, n := range nodes {
					var parts []string
					for _, s := range n.Shortages {
						names[string(s.Name)] = true
						short := s.Need.DeepCopy()
						short.Sub(s.Free)
						parts = append(parts, fmt.Sprintf("%s: needs %s, %s free of %s allocatable (short by %s)",
							s.Name, formatQty(s.Name, s.Need), formatQty(s.Name, s.Free), formatQty(s.Name, s.Allocatable), formatQty(s.Name, short)))
					}
					ev = append(ev, fmt.Sprintf("node %s: %s", n.Node.Name, strings.Join(parts, "; ")))
				}
				// A request larger than every node's total allocatable can never fit.
				biggerThanAnyNode := map[corev1.ResourceName]bool{}
				for r := range names {
					rn := corev1.ResourceName(r)
					need := res.Requests[rn]
					huge := true
					for _, n := range res.Nodes {
						if a, ok := n.Node.Status.Allocatable[rn]; ok && need.Cmp(a) <= 0 {
							huge = false
							break
						}
					}
					biggerThanAnyNode[rn] = huge
				}
				list := sortedKeys(names)
				fix := []string{
					"Lower the pod's requests to what it really uses (check with `kubectl top pod` if metrics-server is installed).",
					"Or add capacity: a bigger node pool, or let the cluster autoscaler add nodes.",
					"Or free room: scale down or evict lower-priority workloads on these nodes.",
				}
				var huge []string
				for _, r := range list {
					if biggerThanAnyNode[corev1.ResourceName(r)] && r != string(corev1.ResourcePods) {
						huge = append(huge, r)
					}
				}
				cause := fmt.Sprintf("No node has enough free %s for this pod's requests. Requests are reserved, not measured: a node is full when the sum of its pods' requests reaches its allocatable, however idle it is.", strings.Join(list, " and "))
				if len(huge) > 0 {
					cause += fmt.Sprintf(" The %s request is larger than any single node's total allocatable, so it can never fit without bigger nodes.", strings.Join(huge, " and "))
					fix = append([]string{fmt.Sprintf("The %s request exceeds every node's allocatable: either it is a typo (e.g. `8` cores instead of `800m`, `16Gi` instead of `1.6Gi`) or you need a node pool with bigger machines.", strings.Join(huge, "/"))}, fix...)
				}
				return Finding{
					Summary:  fmt.Sprintf("Pending: insufficient %s on %d/%d nodes", strings.Join(list, ", "), len(nodes), len(res.Nodes)),
					Cause:    cause,
					Evidence: ev,
					Fix:      fix,
					Verify: []string{
						"kubectl describe nodes | grep -A 8 'Allocated resources'",
						fmt.Sprintf("kubectl get pod %s%s -o jsonpath='{range .spec.containers[*]}{.name}{\"\\t\"}{.resources}{\"\\n\"}{end}'", p.Name, nsFlag(p.Namespace)),
					},
					Explain: "kubectl-why recomputed the scheduler's NodeResourcesFit filter: for every node, allocatable minus the requests of the non-terminal pods bound to it, compared with this pod's requests (the larger of the sum of its containers and its largest init container, plus overhead).",
				}
			}),
		schedRule("sched-taint-untolerated", "Nodes have taints the pod does not tolerate", rTaint,
			func(c *Ctx, p *corev1.Pod, res *schedResult, nodes []nodeFit) Finding {
				var ev []string
				taints := map[string]bool{}
				for _, n := range nodes {
					ev = append(ev, fmt.Sprintf("node %s: untolerated taint %s", n.Node.Name, n.Reasons[rTaint]))
					for _, t := range strings.Split(n.Reasons[rTaint], ", ") {
						taints[t] = true
					}
				}
				if len(p.Spec.Tolerations) == 0 {
					ev = append(ev, "spec.tolerations: none (besides the defaults)")
				} else {
					var tl []string
					for _, t := range p.Spec.Tolerations {
						tl = append(tl, fmt.Sprintf("%s %s %s:%s", t.Key, t.Operator, t.Value, t.Effect))
					}
					ev = append(ev, "spec.tolerations: "+strings.Join(tl, "; "))
				}
				tlist := sortedKeys(taints)
				first := tlist[0]
				k, v, eff := splitTaint(first)
				tol := fmt.Sprintf("tolerations: [{key: %q, operator: Equal, value: %q, effect: %s}]", k, v, eff)
				if v == "" {
					tol = fmt.Sprintf("tolerations: [{key: %q, operator: Exists, effect: %s}]", k, eff)
				}
				fix := []string{
					"If the pod is meant to run on those nodes, add a toleration to the pod template: " + tol,
					"If the taint is left over (for example a finished maintenance), remove it: kubectl taint nodes <node> " + k + ":" + eff + "-",
				}
				for _, t := range tlist {
					if tk, _, _ := splitTaint(t); strings.HasPrefix(tk, "node.kubernetes.io/") {
						fix = append([]string{"`" + tk + "` is set by Kubernetes itself because of the node's condition. Fix the node (kubectl why node/<name>) rather than tolerating it."}, fix...)
						break
					}
				}
				return Finding{
					Summary:  fmt.Sprintf("Pending: untolerated taint %s on %d/%d nodes", joinLimit(tlist, 2), len(nodes), len(res.Nodes)),
					Cause:    "A NoSchedule or NoExecute taint keeps pods off a node unless the pod has a matching toleration. Every node is tainted and the pod tolerates none of them.",
					Evidence: ev,
					Fix:      fix,
					Verify:   []string{"kubectl get nodes -o custom-columns=NAME:.metadata.name,TAINTS:.spec.taints"},
				}
			}),
		schedRule("sched-node-selector-mismatch", "nodeSelector matches no node", rSelector,
			func(c *Ctx, p *corev1.Pod, res *schedResult, nodes []nodeFit) Finding {
				ev := []string{"spec.nodeSelector: " + labelString(p.Spec.NodeSelector)}
				for _, n := range nodes {
					ev = append(ev, fmt.Sprintf("node %s: %s", n.Node.Name, n.Reasons[rSelector]))
				}
				return Finding{
					Summary:  fmt.Sprintf("Pending: nodeSelector %s matches %d of %d nodes", labelString(p.Spec.NodeSelector), len(res.Nodes)-len(nodes), len(res.Nodes)),
					Cause:    "spec.nodeSelector requires every listed label, with exactly that value, on the node. No node that is otherwise usable has them.",
					Evidence: ev,
					Fix: []string{
						"Fix the selector in the pod template (a typo in the key or value is the usual cause), or",
						"label the nodes that should run it: kubectl label node <node> " + firstLabel(p.Spec.NodeSelector),
					},
					Verify: []string{"kubectl get nodes -L " + strings.Join(sortedKeys(p.Spec.NodeSelector), ",")},
				}
			}),
		schedRule("sched-node-affinity-mismatch", "Required node affinity matches no node", rAffinity,
			func(c *Ctx, p *corev1.Pod, res *schedResult, nodes []nodeFit) Finding {
				var ev []string
				var keys []string
				for i, t := range p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
					var rs []string
					for _, r := range t.MatchExpressions {
						rs = append(rs, requirementString(r))
						keys = append(keys, r.Key)
					}
					for _, r := range t.MatchFields {
						rs = append(rs, "field "+requirementString(r))
					}
					ev = append(ev, fmt.Sprintf("requiredDuringScheduling term %d: %s", i, strings.Join(rs, " AND ")))
				}
				ev = append(ev, "nodes rejected: "+joinLimit(nodeNames(nodes), 8))
				return Finding{
					Summary:  fmt.Sprintf("Pending: required node affinity matches none of %d nodes", len(res.Nodes)),
					Cause:    "spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution is a hard rule: at least one term must match all of its expressions. No node satisfies any term.",
					Evidence: ev,
					Fix: []string{
						"Check the label keys and values in the affinity terms against the real node labels (zone and instance-type labels differ between clouds).",
						"If it is a preference rather than a requirement, move it to preferredDuringSchedulingIgnoredDuringExecution.",
					},
					Verify: []string{"kubectl get nodes -L " + strings.Join(uniq(keys), ",")},
				}
			}),
		schedRule("sched-node-cordoned", "Nodes are cordoned", rCordoned,
			func(c *Ctx, p *corev1.Pod, res *schedResult, nodes []nodeFit) Finding {
				return Finding{
					Summary:  fmt.Sprintf("Pending: %d/%d nodes are cordoned", len(nodes), len(res.Nodes)),
					Cause:    "Cordoned nodes (spec.unschedulable=true, set by `kubectl cordon` or `kubectl drain`) accept no new pods.",
					Evidence: []string{"cordoned nodes: " + joinLimit(nodeNames(nodes), 8)},
					Fix:      []string{"If the maintenance is over: kubectl uncordon <node>", "Otherwise add capacity elsewhere."},
					Verify:   []string{"kubectl get nodes"},
				}
			}),
		schedRule("sched-topology-spread", "Topology spread constraints cannot be satisfied", rTopology,
			func(c *Ctx, p *corev1.Pod, res *schedResult, nodes []nodeFit) Finding {
				var ev []string
				for _, s := range res.Spread {
					t := s.Constraint
					sel := ""
					if t.LabelSelector != nil {
						sel = metav1.FormatLabelSelector(t.LabelSelector)
					}
					if s.NoDomain {
						ev = append(ev, fmt.Sprintf("topologySpreadConstraint topologyKey=%s: no eligible node has this label", t.TopologyKey))
						continue
					}
					var counts []string
					for _, d := range sortedKeys(s.Counts) {
						counts = append(counts, fmt.Sprintf("%s=%d", d, s.Counts[d]))
					}
					ev = append(ev, fmt.Sprintf("topologySpreadConstraint topologyKey=%s maxSkew=%d whenUnsatisfiable=DoNotSchedule selector=%s: matching pods per domain: %s; domains allowed by skew: %s",
						t.TopologyKey, t.MaxSkew, sel, strings.Join(counts, ", "), orNone(s.Allowed)))
				}
				for _, n := range nodes {
					ev = append(ev, fmt.Sprintf("node %s: %s", n.Node.Name, n.Reasons[rTopology]))
				}
				return Finding{
					Summary:  "Pending: topology spread constraint (DoNotSchedule) cannot be met on any node",
					Cause:    "With whenUnsatisfiable=DoNotSchedule, a pod may only go to a domain where it would not push the skew (pods in that domain minus pods in the emptiest domain) above maxSkew. Every node that is otherwise usable is in a domain that is already too full, or has no value for the topology key.",
					Evidence: ev,
					Fix: []string{
						"Add capacity in the under-filled domains (often a zone with no usable nodes), or",
						"relax the constraint: raise maxSkew or use whenUnsatisfiable: ScheduleAnyway.",
						"Check that every node carries the topologyKey label; nodes without it are not counted as a domain.",
					},
					Verify: []string{"kubectl get nodes -L " + res.Spread[0].Constraint.TopologyKey,
						fmt.Sprintf("kubectl get pods%s -o wide -l %s", nsFlag(p.Namespace), labelSelectorString(res.Spread[0].Constraint.LabelSelector))},
				}
			}),
		podRule("sched-unschedulable", "scheduling", "The scheduler reports the pod unschedulable for a reason kubectl-why does not model", func(c *Ctx, p *corev1.Pod) []Finding {
			if !unscheduled(p) {
				return nil
			}
			msgs := schedulerSays(c, p)
			if !c.S.Unavailable["nodes"] && len(c.S.Nodes) == 0 {
				return []Finding{{Severity: Error, Summary: "Pending: the cluster has no nodes",
					Cause:    "There are no Node objects, so nothing can be scheduled.",
					Evidence: append([]string{"kubectl get nodes returned no nodes"}, msgs...),
					Fix:      []string{"Add nodes, or check that the kubelets can register with the API server."},
					Verify:   []string{"kubectl get nodes"}}}
			}
			if len(msgs) == 0 {
				return nil
			}
			if !c.S.Unavailable["nodes"] && c.simulate(p).Feasible == 0 {
				return nil // a modelled rule explains it
			}
			return []Finding{{Severity: Error, Summary: "Pending: " + firstSchedulerReason(p, msgs),
				Cause:    "The scheduler rejected every node, but for a reason kubectl-why does not recompute (for example inter-pod affinity, host ports, volume zone or a scheduler plugin). Its message is quoted below.",
				Evidence: msgs,
				Fix:      []string{"Read the scheduler message: each `N node(s) ...` clause is one filter and how many nodes it rejected."},
				Verify:   schedVerify(p)}}
		}),
	}
}

func firstSchedulerReason(p *corev1.Pod, msgs []string) string {
	if cond := podCondition(p, corev1.PodScheduled); cond != nil && cond.Message != "" {
		return oneLine(cond.Message, 120)
	}
	return oneLine(msgs[0], 120)
}

func splitTaint(s string) (key, value, effect string) {
	kv, eff, _ := strings.Cut(s, ":")
	k, v, _ := strings.Cut(kv, "=")
	return k, v, eff
}

func firstLabel(m map[string]string) string {
	for _, k := range sortedKeys(m) {
		return k + "=" + m[k]
	}
	return ""
}

func toStringMap(l corev1.ResourceList) map[string]bool {
	out := map[string]bool{}
	for k := range l {
		out[string(k)] = true
	}
	return out
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

func labelSelectorString(s *metav1.LabelSelector) string {
	if s == nil {
		return ""
	}
	return metav1.FormatLabelSelector(s)
}
