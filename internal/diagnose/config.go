package diagnose

import (
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// configRef is one place a pod uses a ConfigMap or Secret.
type configRef struct {
	Kind     string // ConfigMap or Secret
	Name     string
	Key      string // "" when the whole object is used
	Optional bool
	Where    string
}

func optional(b *bool) bool { return b != nil && *b }

func configRefs(p *corev1.Pod) []configRef {
	var out []configRef
	for _, ct := range containers(p) {
		c := ct.Spec
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				continue
			}
			if r := e.ValueFrom.ConfigMapKeyRef; r != nil {
				out = append(out, configRef{"ConfigMap", r.Name, r.Key, optional(r.Optional), fmt.Sprintf("env %s of %s", e.Name, ct.label())})
			}
			if r := e.ValueFrom.SecretKeyRef; r != nil {
				out = append(out, configRef{"Secret", r.Name, r.Key, optional(r.Optional), fmt.Sprintf("env %s of %s", e.Name, ct.label())})
			}
		}
		for _, e := range c.EnvFrom {
			if r := e.ConfigMapRef; r != nil {
				out = append(out, configRef{"ConfigMap", r.Name, "", optional(r.Optional), "envFrom of " + ct.label()})
			}
			if r := e.SecretRef; r != nil {
				out = append(out, configRef{"Secret", r.Name, "", optional(r.Optional), "envFrom of " + ct.label()})
			}
		}
	}
	for _, v := range p.Spec.Volumes {
		if cm := v.ConfigMap; cm != nil {
			out = append(out, configRef{"ConfigMap", cm.Name, "", optional(cm.Optional), "volume " + v.Name})
			for _, it := range cm.Items {
				out = append(out, configRef{"ConfigMap", cm.Name, it.Key, optional(cm.Optional), "volume " + v.Name + " items"})
			}
		}
		if s := v.Secret; s != nil {
			out = append(out, configRef{"Secret", s.SecretName, "", optional(s.Optional), "volume " + v.Name})
			for _, it := range s.Items {
				out = append(out, configRef{"Secret", s.SecretName, it.Key, optional(s.Optional), "volume " + v.Name + " items"})
			}
		}
		if pr := v.Projected; pr != nil {
			for _, src := range pr.Sources {
				if cm := src.ConfigMap; cm != nil {
					out = append(out, configRef{"ConfigMap", cm.Name, "", optional(cm.Optional), "projected volume " + v.Name})
					for _, it := range cm.Items {
						out = append(out, configRef{"ConfigMap", cm.Name, it.Key, optional(cm.Optional), "projected volume " + v.Name + " items"})
					}
				}
				if s := src.Secret; s != nil {
					out = append(out, configRef{"Secret", s.Name, "", optional(s.Optional), "projected volume " + v.Name})
					for _, it := range s.Items {
						out = append(out, configRef{"Secret", s.Name, it.Key, optional(s.Optional), "projected volume " + v.Name + " items"})
					}
				}
			}
		}
	}
	return out
}

// lookup returns (exists, keys, readable).
func lookup(c *Ctx, ns string, r configRef) (bool, map[string]bool, bool) {
	keys := map[string]bool{}
	if r.Kind == "ConfigMap" {
		if c.S.Unavailable["configmaps"] {
			return false, nil, false
		}
		cm := c.S.ConfigMap(ns, r.Name)
		if cm == nil {
			return false, nil, true
		}
		for k := range cm.Data {
			keys[k] = true
		}
		for k := range cm.BinaryData {
			keys[k] = true
		}
		return true, keys, true
	}
	s, err := c.S.GetSecret(ns, r.Name)
	if apierrors.IsNotFound(err) {
		return false, nil, true
	}
	if err != nil {
		return false, nil, false
	}
	for k := range s.Data {
		keys[k] = true
	}
	for k := range s.StringData {
		keys[k] = true
	}
	return true, keys, true
}

// configBlocked reports whether the pod is currently blocked on config (so a missing
// reference is the cause, not a time bomb).
func configBlocked(c *Ctx, p *corev1.Pod) (bool, []string) {
	var ev []string
	blocked := false
	for _, ct := range containers(p) {
		if w := ct.Status; w != nil && w.State.Waiting != nil && (w.State.Waiting.Reason == "CreateContainerConfigError" || w.State.Waiting.Reason == "ContainerCreating") {
			blocked = true
			if w.State.Waiting.Message != "" {
				ev = append(ev, fmt.Sprintf("%s.state.waiting: reason=%s message=%q", ct.field(), w.State.Waiting.Reason, oneLine(w.State.Waiting.Message, 200)))
			}
		}
	}
	if e := lastEvent(matchingEvents(podEvents(c, p), "", "FailedMount")); e != nil {
		blocked = true
		ev = append(ev, describeEvent(c.S.Now, e))
	}
	// A pod that has not started all its containers yet is blocked by a missing reference;
	// only a pod already running is merely at risk.
	if p.Status.Phase != corev1.PodRunning {
		blocked = true
	}
	for _, st := range p.Status.ContainerStatuses {
		if st.State.Running == nil {
			blocked = true
		}
	}
	return blocked, ev
}

func configRule(id, kind string, wantKey bool) Rule {
	what := kind
	if wantKey {
		what += " key"
	}
	return podRule(id, "config", "The pod references a "+what+" that does not exist", func(c *Ctx, p *corev1.Pod) []Finding {
		if terminal(p) {
			return nil
		}
		type miss struct {
			r     configRef
			where []string
			keys  map[string]bool
		}
		found := map[string]*miss{}
		var order []string
		for _, r := range configRefs(p) {
			if r.Kind != kind || r.Optional || (wantKey && r.Key == "") {
				continue
			}
			exists, keys, readable := lookup(c, p.Namespace, r)
			if !readable {
				continue
			}
			if wantKey && (!exists || keys[r.Key]) {
				continue // the missing-object rule covers !exists
			}
			if !wantKey && exists {
				continue
			}
			k := r.Name
			if wantKey {
				k += "/" + r.Key
			}
			if m, ok := found[k]; ok {
				m.where = append(m.where, r.Where)
				continue
			}
			found[k] = &miss{r: r, where: []string{r.Where}, keys: keys}
			order = append(order, k)
		}
		blocked, stateEv := configBlocked(c, p)
		sev := Warning
		effect := "The pod is running now, but it will fail to start the next time it restarts or is rescheduled."
		if blocked {
			sev, effect = Error, "The kubelet will not start the container until it exists (CreateContainerConfigError, or ContainerCreating with FailedMount for volumes)."
		}
		var out []Finding
		for _, k := range order {
			m := found[k]
			lower := strings.ToLower(kind)
			ev := []string{"referenced by: " + strings.Join(m.where, "; ")}
			var f Finding
			if wantKey {
				ev = append(ev, fmt.Sprintf("%s %s has keys: %s", kind, m.r.Name, orNone(sortedKeys(m.keys))))
				f = Finding{Summary: fmt.Sprintf("%s %q has no key %q", kind, m.r.Name, m.r.Key),
					Cause: fmt.Sprintf("The %s exists but has no key %q. %s", kind, m.r.Key, effect),
					Fix: []string{fmt.Sprintf("Add the key to the %s, or fix the key name in the pod template (keys are case-sensitive).", kind),
						"If the key is genuinely optional, mark the reference optional: true."},
					Verify: []string{fmt.Sprintf("kubectl get %s %s%s -o jsonpath='{.data}'", lower, m.r.Name, nsFlag(p.Namespace))}}
				if kind == "Secret" {
					f.Verify = []string{fmt.Sprintf("kubectl get secret %s%s -o go-template='{{range $k, $v := .data}}{{$k}}{{\"\\n\"}}{{end}}'", m.r.Name, nsFlag(p.Namespace))}
				}
			} else {
				f = Finding{Summary: fmt.Sprintf("%s %q does not exist", kind, m.r.Name),
					Cause: fmt.Sprintf("The pod uses %s %q, which is not in namespace %s. %s", kind, m.r.Name, p.Namespace, effect),
					Fix: []string{fmt.Sprintf("Create it in namespace %s (ConfigMaps and Secrets are namespaced: one in another namespace does not count), or fix the name.", p.Namespace),
						"If the pod can run without it, mark the reference optional: true."},
					Verify: []string{fmt.Sprintf("kubectl get %s %s%s", lower, m.r.Name, nsFlag(p.Namespace))}}
			}
			f.Severity = sev
			ev = append(ev, stateEv...)
			f.Evidence = ev
			out = append(out, f)
		}
		return out
	})
}

func configRules() []Rule {
	return []Rule{
		configRule("config-configmap-missing", "ConfigMap", false),
		configRule("config-configmap-key-missing", "ConfigMap", true),
		configRule("config-secret-missing", "Secret", false),
		configRule("config-secret-key-missing", "Secret", true),
		podRule("config-create-container-error", "config", "CreateContainerConfigError not explained by a missing reference", func(c *Ctx, p *corev1.Pod) []Finding {
			var out []Finding
			for _, ct := range containers(p) {
				if waitingReason(ct.Status) != "CreateContainerConfigError" {
					continue
				}
				msg := ct.Status.State.Waiting.Message
				// Missing ConfigMaps/Secrets/keys are reported by the rules above with more
				// detail; only report the messages they cannot explain.
				if strings.Contains(msg, "not found") || strings.Contains(msg, "couldn't find key") {
					unreadable := false
					for _, r := range configRefs(p) {
						if _, _, ok := lookup(c, p.Namespace, r); !ok {
							unreadable = true
						}
					}
					if !unreadable {
						continue
					}
				}
				cause, fix := "The kubelet could not build the container's configuration.", "Read the message in the evidence."
				switch {
				case strings.Contains(msg, "runAsNonRoot"):
					cause = "securityContext.runAsNonRoot is true, but the image runs as root (or as a user name, not a numeric UID, so the kubelet cannot verify it)."
					fix = "Set securityContext.runAsUser to a non-zero UID, or build the image with a numeric USER."
				case strings.Contains(msg, "not found") || strings.Contains(msg, "couldn't find key"):
					cause = "A referenced ConfigMap, Secret or key is missing (kubectl-why could not read it to say which)."
					fix = "Check the names in the message exist in namespace " + p.Namespace + "."
				}
				out = append(out, Finding{Severity: Error,
					Summary:  fmt.Sprintf("CreateContainerConfigError for %s: %s", ct.label(), oneLine(msg, 100)),
					Cause:    cause,
					Evidence: []string{fmt.Sprintf("%s.state.waiting: reason=CreateContainerConfigError message=%q", ct.field(), oneLine(msg, 300))},
					Fix:      []string{fix},
					Verify:   []string{fmt.Sprintf("kubectl describe pod %s%s", p.Name, nsFlag(p.Namespace))}})
			}
			return out
		}),
	}
}

func podLifecycleRules() []Rule {
	return []Rule{
		podRule("pod-evicted", "lifecycle", "The pod was evicted by the kubelet", func(c *Ctx, p *corev1.Pod) []Finding {
			if p.Status.Phase != corev1.PodFailed || p.Status.Reason != "Evicted" {
				return nil
			}
			return []Finding{{Severity: Warning,
				Summary:  "Evicted: " + oneLine(p.Status.Message, 120),
				Cause:    "The kubelet evicted the pod because the node ran low on a resource (memory, disk or PIDs). Pods using more than they request are evicted first. Evicted pods stay as Failed records until deleted; their controller has already replaced them.",
				Evidence: []string{"status.phase=Failed status.reason=Evicted", "status.message: " + oneLine(p.Status.Message, 300), "node: " + p.Spec.NodeName},
				Fix: []string{"Set requests close to real usage (especially memory and ephemeral-storage), so the pod is not first in line.",
					"Check the node's pressure conditions: kubectl why node/" + p.Spec.NodeName,
					"Clean up the records: kubectl delete pods" + nsFlag(p.Namespace) + " --field-selector=status.phase=Failed"},
				Verify: []string{fmt.Sprintf("kubectl get pod %s%s -o jsonpath='{.status.message}'", p.Name, nsFlag(p.Namespace))}}}
		}),
		podRule("pod-stuck-terminating", "lifecycle", "The pod has been terminating for too long", func(c *Ctx, p *corev1.Pod) []Finding {
			if p.DeletionTimestamp == nil || c.S.Now.Sub(p.DeletionTimestamp.Time) < 2*time.Minute {
				return nil
			}
			ev := []string{fmt.Sprintf("metadata.deletionTimestamp: %s (%s ago, grace period included)", p.DeletionTimestamp.UTC().Format(time.RFC3339), age(c.S.Now, p.DeletionTimestamp.Time))}
			cause := "The kubelet has not confirmed the containers stopped."
			fix := []string{"Find out why the kubelet cannot stop it before forcing anything."}
			if len(p.Finalizers) > 0 {
				ev = append(ev, "metadata.finalizers: "+strings.Join(p.Finalizers, ", "))
				cause = "The pod has finalizers, and the controller that owns them has not removed them."
				fix = []string{"Find the controller responsible for the finalizer and why it is not finishing. Removing it by hand (kubectl patch pod ... -p '{\"metadata\":{\"finalizers\":null}}') skips its cleanup."}
			}
			if n := c.S.Node(p.Spec.NodeName); n != nil && !nodeReady(n) {
				ev = append(ev, "node "+n.Name+" is NotReady")
				cause = "The pod's node is NotReady, so no kubelet is there to confirm the containers stopped. The API server keeps the pod until it hears back."
				fix = []string{"Recover the node, or if it is gone for good delete the Node object (its pods are then cleaned up).",
					"As a last resort: kubectl delete pod " + p.Name + nsFlag(p.Namespace) + " --grace-period=0 --force (for StatefulSets, only once you are sure the old pod is not running)."}
			}
			return []Finding{{Severity: Warning, Summary: "Stuck terminating for " + age(c.S.Now, p.DeletionTimestamp.Time), Cause: cause, Evidence: ev, Fix: fix,
				Verify: []string{fmt.Sprintf("kubectl get pod %s%s -o jsonpath='{.metadata.finalizers} {.spec.nodeName}'", p.Name, nsFlag(p.Namespace))}}}
		}),
		podRule("pod-sandbox-or-mount-stuck", "lifecycle", "ContainerCreating for a long time: volume mount or pod sandbox (CNI) failures", func(c *Ctx, p *corev1.Pod) []Finding {
			if p.Status.Phase != corev1.PodPending || p.Spec.NodeName == "" {
				return nil
			}
			evs := podEvents(c, p)
			var out []Finding
			if e := lastEvent(matchingEvents(evs, "", "FailedCreatePodSandBox")); e != nil {
				out = append(out, Finding{Severity: Error, Summary: "ContainerCreating: the pod sandbox (network) cannot be created",
					Cause:    "The container runtime could not set up the pod's sandbox, nearly always the CNI plugin failing to give it a network (no IPs left in the node's range, CNI pods down, or a misconfigured plugin).",
					Evidence: []string{describeEvent(c.S.Now, e)},
					Fix:      []string{"Check the CNI daemonset pods on node " + p.Spec.NodeName + " (calico, cilium, aws-node...) and their logs; IP exhaustion shows up there."},
					Verify:   []string{"kubectl get pods -n kube-system -o wide --field-selector spec.nodeName=" + p.Spec.NodeName}})
			}
			mounts := matchingEvents(evs, "", "FailedMount", "FailedAttachVolume")
			if e := lastEvent(mounts); e != nil && !strings.Contains(e.Message, "configmap") && !strings.Contains(e.Message, "secret") {
				out = append(out, Finding{Severity: Error, Summary: "ContainerCreating: volume cannot be attached or mounted",
					Cause:    "A volume could not be attached to the node or mounted into the pod. A Multi-Attach error means a ReadWriteOnce volume is still attached to another node (often after a node failure).",
					Evidence: []string{describeEvent(c.S.Now, e)},
					Fix:      []string{"For Multi-Attach: make sure the old pod on the other node is gone; the attach/detach controller waits about 6 minutes before force-detaching.", "Otherwise check the CSI node plugin on " + p.Spec.NodeName + "."},
					Verify:   []string{"kubectl get volumeattachments"}})
			}
			return out
		}),
	}
}
