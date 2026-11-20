package diagnose

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/EsmeAbha/kubectl-why/internal/cluster"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// ---- containers ---------------------------------------------------------------------

// container pairs a container spec with its status.
type container struct {
	Spec   *corev1.Container
	Status *corev1.ContainerStatus // nil if the kubelet has not reported it yet
	Init   bool
}

func (c container) label() string {
	if c.Init {
		return fmt.Sprintf("init container %q", c.Spec.Name)
	}
	return fmt.Sprintf("container %q", c.Spec.Name)
}

func (c container) field() string {
	if c.Init {
		return "status.initContainerStatuses[" + c.Spec.Name + "]"
	}
	return "status.containerStatuses[" + c.Spec.Name + "]"
}

func containers(p *corev1.Pod) []container {
	var out []container
	find := func(list []corev1.ContainerStatus, name string) *corev1.ContainerStatus {
		for i := range list {
			if list[i].Name == name {
				return &list[i]
			}
		}
		return nil
	}
	for i := range p.Spec.InitContainers {
		c := &p.Spec.InitContainers[i]
		out = append(out, container{Spec: c, Status: find(p.Status.InitContainerStatuses, c.Name), Init: true})
	}
	for i := range p.Spec.Containers {
		c := &p.Spec.Containers[i]
		out = append(out, container{Spec: c, Status: find(p.Status.ContainerStatuses, c.Name)})
	}
	return out
}

// lastTermination returns the most relevant terminated state: the current one if the
// container is terminated, else the previous one.
func lastTermination(st *corev1.ContainerStatus) *corev1.ContainerStateTerminated {
	if st == nil {
		return nil
	}
	if st.State.Terminated != nil {
		return st.State.Terminated
	}
	return st.LastTerminationState.Terminated
}

func waitingReason(st *corev1.ContainerStatus) string {
	if st == nil || st.State.Waiting == nil {
		return ""
	}
	return st.State.Waiting.Reason
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func podCondition(p *corev1.Pod, t corev1.PodConditionType) *corev1.PodCondition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == t {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

func terminal(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

// ---- events -------------------------------------------------------------------------

func podEvents(c *Ctx, p *corev1.Pod) []*corev1.Event {
	return c.S.EventsFor("Pod", p.Namespace, p.Name, p.UID)
}

// matchingEvents returns events whose reason is in reasons (any, if empty) and whose
// message contains substr (any, if empty), newest last.
func matchingEvents(evs []*corev1.Event, substr string, reasons ...string) []*corev1.Event {
	var out []*corev1.Event
	for _, e := range evs {
		if len(reasons) > 0 && !contains(reasons, e.Reason) {
			continue
		}
		if substr != "" && !strings.Contains(e.Message, substr) {
			continue
		}
		out = append(out, e)
	}
	return out
}

func describeEvent(now time.Time, e *corev1.Event) string {
	count := ""
	n := e.Count
	if e.Series != nil && e.Series.Count > n {
		n = e.Series.Count
	}
	if n > 1 {
		count = fmt.Sprintf(" (x%d", n)
		if t := cluster.EventTime(e); !t.IsZero() {
			count += ", last " + age(now, t) + " ago"
		}
		count += ")"
	} else if t := cluster.EventTime(e); !t.IsZero() {
		count = " (" + age(now, t) + " ago)"
	}
	return fmt.Sprintf("event %s %s: %s%s", e.Type, e.Reason, oneLine(e.Message, 300), count)
}

func lastEvent(evs []*corev1.Event) *corev1.Event {
	if len(evs) == 0 {
		return nil
	}
	return evs[len(evs)-1]
}

// ---- resources ----------------------------------------------------------------------

// podRequests computes what the scheduler counts for a pod: the larger of the sum of the
// app containers (plus restartable "sidecar" init containers) and the largest regular init
// container, plus pod overhead. A container with a limit and no request is counted at its
// limit, which is what API server defaulting does.
func podRequests(p *corev1.Pod) corev1.ResourceList {
	sum := corev1.ResourceList{}
	add := func(dst corev1.ResourceList, src corev1.ResourceList) {
		for k, v := range src {
			q := dst[k]
			q.Add(v)
			dst[k] = q
		}
	}
	reqs := func(c *corev1.Container) corev1.ResourceList {
		out := corev1.ResourceList{}
		for k, v := range c.Resources.Limits {
			out[k] = v.DeepCopy()
		}
		for k, v := range c.Resources.Requests {
			out[k] = v.DeepCopy()
		}
		return out
	}
	for i := range p.Spec.Containers {
		add(sum, reqs(&p.Spec.Containers[i]))
	}
	// Sidecars (restartPolicy: Always) run for the pod's whole life, so they add to the app
	// containers. A regular init container runs alone, next to the sidecars started before it.
	initMax := corev1.ResourceList{}
	sidecars := corev1.ResourceList{}
	for i := range p.Spec.InitContainers {
		c := &p.Spec.InitContainers[i]
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			add(sum, reqs(c))
			add(sidecars, reqs(c))
			continue
		}
		r := reqs(c)
		add(r, sidecars)
		for k, v := range r {
			if cur, ok := initMax[k]; !ok || v.Cmp(cur) > 0 {
				initMax[k] = v
			}
		}
	}
	for k, v := range initMax {
		if cur, ok := sum[k]; !ok || v.Cmp(cur) > 0 {
			sum[k] = v
		}
	}
	add(sum, p.Spec.Overhead)
	return sum
}

// formatQty prints a quantity the way people write it in manifests: CPU as cores or
// millicores, memory and storage in Mi/Gi.
func formatQty(name corev1.ResourceName, q resource.Quantity) string {
	if name == corev1.ResourceCPU || strings.HasSuffix(string(name), ".cpu") {
		m := q.MilliValue()
		if m%1000 == 0 {
			return strconv.FormatInt(m/1000, 10)
		}
		return strconv.FormatInt(m, 10) + "m"
	}
	if name == corev1.ResourceMemory || name == corev1.ResourceEphemeralStorage || name == corev1.ResourceStorage ||
		strings.HasSuffix(string(name), ".memory") || strings.HasSuffix(string(name), ".storage") || strings.HasSuffix(string(name), "ephemeral-storage") {
		return bytes(q.Value())
	}
	return q.String()
}

func bytes(b int64) string {
	neg := b < 0
	if neg {
		b = -b
	}
	units := []string{"Ki", "Mi", "Gi", "Ti"}
	f := float64(b)
	u := ""
	for _, x := range units {
		if f < 1024 {
			break
		}
		f /= 1024
		u = x
	}
	s := strconv.FormatFloat(f, 'f', 1, 64)
	s = strings.TrimSuffix(s, ".0")
	if neg {
		s = "-" + s
	}
	return s + u
}

// ---- matching -----------------------------------------------------------------------

func tolerates(tols []corev1.Toleration, t corev1.Taint) bool {
	for _, tol := range tols {
		if tol.Effect != "" && tol.Effect != t.Effect {
			continue
		}
		if tol.Key != "" && tol.Key != t.Key {
			continue
		}
		switch tol.Operator {
		case corev1.TolerationOpExists:
			return true
		case "", corev1.TolerationOpEqual:
			if tol.Key == "" {
				continue // Equal with an empty key matches nothing
			}
			if tol.Value == t.Value {
				return true
			}
		}
	}
	return false
}

func matchRequirement(r corev1.NodeSelectorRequirement, value string, has bool) bool {
	switch r.Operator {
	case corev1.NodeSelectorOpIn:
		return has && contains(r.Values, value)
	case corev1.NodeSelectorOpNotIn:
		return !has || !contains(r.Values, value)
	case corev1.NodeSelectorOpExists:
		return has
	case corev1.NodeSelectorOpDoesNotExist:
		return !has
	case corev1.NodeSelectorOpGt, corev1.NodeSelectorOpLt:
		if !has || len(r.Values) != 1 {
			return false
		}
		v, err1 := strconv.ParseInt(value, 10, 64)
		w, err2 := strconv.ParseInt(r.Values[0], 10, 64)
		if err1 != nil || err2 != nil {
			return false
		}
		if r.Operator == corev1.NodeSelectorOpGt {
			return v > w
		}
		return v < w
	}
	return false
}

// matchNodeSelectorTerms is the scheduler's required node affinity: terms are ORed, the
// expressions and fields inside a term are ANDed, and an empty term matches nothing.
func matchNodeSelectorTerms(terms []corev1.NodeSelectorTerm, n *corev1.Node) bool {
	for _, t := range terms {
		if len(t.MatchExpressions) == 0 && len(t.MatchFields) == 0 {
			continue
		}
		ok := true
		for _, r := range t.MatchExpressions {
			v, has := n.Labels[r.Key]
			if !matchRequirement(r, v, has) {
				ok = false
				break
			}
		}
		for _, r := range t.MatchFields {
			if !ok {
				break
			}
			if r.Key != "metadata.name" || !matchRequirement(r, n.Name, true) {
				ok = false
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func requirementString(r corev1.NodeSelectorRequirement) string {
	switch r.Operator {
	case corev1.NodeSelectorOpExists, corev1.NodeSelectorOpDoesNotExist:
		return fmt.Sprintf("%s %s", r.Key, r.Operator)
	}
	return fmt.Sprintf("%s %s [%s]", r.Key, r.Operator, strings.Join(r.Values, ","))
}

// ---- formatting ---------------------------------------------------------------------

func age(now, t time.Time) string {
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max > 0 && len(s) > max {
		// Runtime errors wrap the root cause at the end ("...: no such host"), so keep the
		// start for context and most of the end.
		head := max / 3
		tail := max - head - 5
		s = s[:head] + " ... " + s[len(s)-tail:]
	}
	return s
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func joinLimit(items []string, n int) string {
	if len(items) <= n {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:n], ", ") + fmt.Sprintf(" and %d more", len(items)-n)
}

func nsFlag(ns string) string {
	if ns == "" {
		return ""
	}
	return " -n " + ns
}

func labelString(m map[string]string) string {
	keys := sortedKeys(m)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ",")
}

func portString(p intstr.IntOrString) string { return p.String() }

// describeProbe renders a probe like `kubectl describe` does.
func describeProbe(p *corev1.Probe) string {
	if p == nil {
		return "<none>"
	}
	var what string
	switch {
	case p.HTTPGet != nil:
		scheme := strings.ToLower(string(p.HTTPGet.Scheme))
		if scheme == "" {
			scheme = "http"
		}
		what = fmt.Sprintf("http-get %s://%s:%s%s", scheme, hostOr(p.HTTPGet.Host), p.HTTPGet.Port.String(), p.HTTPGet.Path)
	case p.TCPSocket != nil:
		what = fmt.Sprintf("tcp-socket %s:%s", hostOr(p.TCPSocket.Host), p.TCPSocket.Port.String())
	case p.Exec != nil:
		what = fmt.Sprintf("exec %v", p.Exec.Command)
	case p.GRPC != nil:
		what = fmt.Sprintf("grpc :%d", p.GRPC.Port)
	default:
		what = "unknown handler"
	}
	return fmt.Sprintf("%s delay=%ds timeout=%ds period=%ds #success=%d #failure=%d",
		what, p.InitialDelaySeconds, orDefault(p.TimeoutSeconds, 1), orDefault(p.PeriodSeconds, 10),
		orDefault(p.SuccessThreshold, 1), orDefault(p.FailureThreshold, 3))
}

func hostOr(h string) string {
	if h == "" {
		return "<pod-ip>"
	}
	return h
}

func orDefault(v, d int32) int32 {
	if v == 0 {
		return d
	}
	return v
}
