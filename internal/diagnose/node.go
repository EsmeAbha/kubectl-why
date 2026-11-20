package diagnose

import (
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
)

func nodeCondition(n *corev1.Node, t corev1.NodeConditionType) *corev1.NodeCondition {
	for i := range n.Status.Conditions {
		if n.Status.Conditions[i].Type == t {
			return &n.Status.Conditions[i]
		}
	}
	return nil
}

func nodeReady(n *corev1.Node) bool {
	c := nodeCondition(n, corev1.NodeReady)
	return c != nil && c.Status == corev1.ConditionTrue
}

func condEvidence(now time.Time, c *corev1.NodeCondition) string {
	s := fmt.Sprintf("status.conditions[%s]: %s reason=%s message=%q", c.Type, c.Status, c.Reason, oneLine(c.Message, 200))
	if !c.LastHeartbeatTime.IsZero() {
		s += ", lastHeartbeat " + age(now, c.LastHeartbeatTime.Time) + " ago"
	}
	if !c.LastTransitionTime.IsZero() {
		s += ", since " + age(now, c.LastTransitionTime.Time)
	}
	return s
}

func nodeVerify(n *corev1.Node) []string {
	return []string{
		fmt.Sprintf("kubectl get node %s -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{\"\\n\"}{end}'", n.Name),
		"kubectl get pods -A -o wide --field-selector spec.nodeName=" + n.Name,
	}
}

func nodeRules() []Rule {
	return []Rule{
		nodeRule("node-not-ready", "nodes", "The node is NotReady or its kubelet stopped reporting", func(c *Ctx, n *corev1.Node) []Finding {
			cond := nodeCondition(n, corev1.NodeReady)
			if cond == nil || cond.Status == corev1.ConditionTrue {
				return nil
			}
			ev := []string{condEvidence(c.S.Now, cond)}
			var cause string
			fix := []string{}
			if cond.Status == corev1.ConditionUnknown {
				cause = "The kubelet stopped posting status (NodeStatusUnknown): the machine is down, the kubelet crashed, or it lost its connection to the API server. After the eviction timeout (5 minutes by default) its pods are marked for deletion and replaced elsewhere."
				fix = append(fix, "Check the machine is up (cloud console), then on it: systemctl status kubelet; journalctl -u kubelet --since -30m.",
					"If it is gone for good, delete the Node object so its pods are rescheduled: kubectl delete node "+n.Name)
			} else {
				cause = "The kubelet runs but reports itself not ready. The message says why; most often the container runtime is down or the CNI plugin is not initialised (\"network plugin is not ready: cni config uninitialized\")."
				fix = append(fix, "Fix what the message names: restart containerd, or check the CNI daemonset pod on this node.")
			}
			for _, t := range n.Spec.Taints {
				if t.Key == "node.kubernetes.io/not-ready" || t.Key == "node.kubernetes.io/unreachable" {
					ev = append(ev, "taint: "+taintString(t)+" (set by the node lifecycle controller)")
				}
			}
			pods := 0
			for _, p := range c.S.PodsOnNode(n.Name) {
				if !terminal(p) {
					pods++
				}
			}
			ev = append(ev, fmt.Sprintf("%d non-terminal pod(s) bound to this node", pods))
			return []Finding{{Severity: Error, Summary: fmt.Sprintf("NotReady (%s): %s", cond.Status, firstNonEmpty(cond.Reason, "no reason")),
				Cause: cause, Evidence: ev, Fix: fix, Verify: nodeVerify(n)}}
		}),
		nodeRule("node-pressure", "nodes", "The node reports memory, disk or PID pressure", func(c *Ctx, n *corev1.Node) []Finding {
			var out []Finding
			for _, t := range []struct {
				t   corev1.NodeConditionType
				why string
				fix string
			}{
				{corev1.NodeMemoryPressure, "Available memory is below the kubelet's eviction threshold (memory.available, 100Mi by default). The kubelet is evicting pods, starting with those using the most memory above their requests, and the node is tainted so no new BestEffort pods land on it.",
					"Find the biggest users (kubectl top pods -A --sort-by=memory, if metrics-server is installed) and set realistic memory requests and limits so the scheduler stops overcommitting this node."},
				{corev1.NodeDiskPressure, "The root or image filesystem is below the eviction threshold (nodefs.available 10%, imagefs.available 15% by default). The kubelet garbage-collects images and evicts pods using the most ephemeral storage.",
					"Look for pods writing large logs or emptyDir data; set ephemeral-storage limits. On the node: crictl rmi --prune, check /var/log and /var/lib/containerd."},
				{corev1.NodePIDPressure, "The node is running out of process IDs; something is forking processes without reaping them.",
					"Find the pod with the most processes and fix it; set the kubelet's podPidsLimit to contain it."},
			} {
				cond := nodeCondition(n, t.t)
				if cond == nil || cond.Status != corev1.ConditionTrue {
					continue
				}
				out = append(out, Finding{Severity: Warning, Summary: string(t.t) + ": " + firstNonEmpty(cond.Message, cond.Reason),
					Cause: t.why, Evidence: []string{condEvidence(c.S.Now, cond)}, Fix: []string{t.fix},
					Verify: []string{fmt.Sprintf("kubectl get events -A --field-selector involvedObject.name=%s,reason=Evicted", n.Name)}})
			}
			if cond := nodeCondition(n, corev1.NodeNetworkUnavailable); cond != nil && cond.Status == corev1.ConditionTrue {
				out = append(out, Finding{Severity: Error, Summary: "NetworkUnavailable: " + firstNonEmpty(cond.Message, cond.Reason),
					Cause:    "The node's network (routes or CNI) is not configured, so pods on it cannot talk to the rest of the cluster.",
					Evidence: []string{condEvidence(c.S.Now, cond)},
					Fix:      []string{"Check the CNI daemonset pod on this node and the cloud route controller."},
					Verify:   nodeVerify(n)})
			}
			return out
		}),
		nodeRule("node-cordoned", "nodes", "The node is cordoned", func(c *Ctx, n *corev1.Node) []Finding {
			if !n.Spec.Unschedulable {
				return nil
			}
			return []Finding{{Severity: Warning, Summary: "Cordoned: no new pods will be scheduled here",
				Cause:    "spec.unschedulable is true (kubectl cordon or drain). Pods already on the node keep running; new ones go elsewhere.",
				Evidence: []string{"spec.unschedulable: true"},
				Fix:      []string{"When maintenance is done: kubectl uncordon " + n.Name},
				Verify:   []string{"kubectl get node " + n.Name}}}
		}),
	}
}
