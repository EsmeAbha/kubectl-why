package diagnose

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func deployCondition(d *appsv1.Deployment, t appsv1.DeploymentConditionType) *appsv1.DeploymentCondition {
	for i := range d.Status.Conditions {
		if d.Status.Conditions[i].Type == t {
			return &d.Status.Conditions[i]
		}
	}
	return nil
}

func replicas(d *appsv1.Deployment) int32 {
	if d.Spec.Replicas == nil {
		return 1
	}
	return *d.Spec.Replicas
}

func rolloutCounts(d *appsv1.Deployment) string {
	return fmt.Sprintf("replicas: desired=%d updated=%d ready=%d available=%d unavailable=%d (observedGeneration %d of %d)",
		replicas(d), d.Status.UpdatedReplicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas, d.Status.UnavailableReplicas,
		d.Status.ObservedGeneration, d.Generation)
}

func deployVerify(d *appsv1.Deployment) []string {
	return []string{
		fmt.Sprintf("kubectl rollout status deploy/%s%s --timeout=10s", d.Name, nsFlag(d.Namespace)),
		fmt.Sprintf("kubectl get deploy %s%s -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{\"\\n\"}{end}'", d.Name, nsFlag(d.Namespace)),
	}
}

// podSummary is the top finding of the deployment's newest pods, used to say *why* a
// rollout is not progressing.
func podSummary(c *Ctx, d *appsv1.Deployment) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range DeploymentPods(c.S, d) {
		for _, r := range Rules() {
			if r.Kind != "Pod" {
				continue
			}
			for _, f := range r.check(c, p) {
				if f.Severity == Error && !seen[r.ID] {
					seen[r.ID] = true
					out = append(out, fmt.Sprintf("pod/%s: %s", p.Name, f.Summary))
				}
			}
		}
	}
	return out
}

func classifyCreateFailure(msg string) (string, string) {
	switch {
	case strings.Contains(msg, "exceeded quota"):
		return "A ResourceQuota in the namespace rejects the new pods: creating them would exceed its hard limit.",
			"Raise the quota, lower the pods' requests/limits, or scale down something else in the namespace."
	case strings.Contains(msg, "must specify"):
		return "A ResourceQuota covers requests/limits for this resource, so every pod must set them, and the template does not (and no LimitRange provides a default).",
			"Set the resources in the pod template, or add a LimitRange with defaults."
	case strings.Contains(msg, "violates PodSecurity"):
		return "Pod Security admission rejects the pod template for the namespace's enforced level.",
			"Make the template comply (runAsNonRoot, drop capabilities, seccompProfile RuntimeDefault, no privileged/hostPath), or change the namespace's pod-security.kubernetes.io/enforce label."
	case strings.Contains(msg, "admission webhook") || strings.Contains(msg, "denied the request"):
		return "An admission webhook (a policy engine such as Kyverno or Gatekeeper, or a custom one) rejects the pods.",
			"Read the webhook's message in the evidence; it names the policy."
	case strings.Contains(msg, "serviceaccount") || strings.Contains(msg, "service account"):
		return "The pod template's ServiceAccount does not exist.",
			"Create the ServiceAccount, or fix spec.template.spec.serviceAccountName."
	}
	return "The ReplicaSet controller cannot create pods; the API server's reason is quoted below.", "Read the message in the evidence."
}

func deploymentRules() []Rule {
	return []Rule{
		deployRule("rollout-progress-deadline", "rollouts", "The rollout exceeded its progress deadline", func(c *Ctx, d *appsv1.Deployment) []Finding {
			cond := deployCondition(d, appsv1.DeploymentProgressing)
			if cond == nil || cond.Status != corev1.ConditionFalse || cond.Reason != "ProgressDeadlineExceeded" {
				return nil
			}
			deadline := int32(600)
			if d.Spec.ProgressDeadlineSeconds != nil {
				deadline = *d.Spec.ProgressDeadlineSeconds
			}
			ev := []string{fmt.Sprintf("status.conditions[Progressing]: False ProgressDeadlineExceeded: %s", oneLine(cond.Message, 200)),
				fmt.Sprintf("spec.progressDeadlineSeconds: %d", deadline), rolloutCounts(d)}
			ev = append(ev, podSummary(c, d)...)
			return []Finding{{Severity: Error,
				Summary:  fmt.Sprintf("Rollout stuck: no progress for %ds (ProgressDeadlineExceeded)", deadline),
				Cause:    "The new ReplicaSet's pods did not become available within progressDeadlineSeconds. Kubernetes does not roll back by itself; old pods keep serving if maxUnavailable allowed them to stay. The pod findings below say why the new pods are not available.",
				Evidence: ev,
				Fix: []string{"Fix the pod problem below and the rollout resumes on its own, or",
					"roll back: kubectl rollout undo deploy/" + d.Name + nsFlag(d.Namespace)},
				Verify: deployVerify(d)}}
		}),
		deployRule("rollout-replica-failure", "rollouts", "Pods cannot be created (quota, admission, PodSecurity...)", func(c *Ctx, d *appsv1.Deployment) []Finding {
			var ev []string
			msg := ""
			if cond := deployCondition(d, appsv1.DeploymentReplicaFailure); cond != nil && cond.Status == corev1.ConditionTrue {
				ev = append(ev, fmt.Sprintf("status.conditions[ReplicaFailure]: %s: %s", cond.Reason, oneLine(cond.Message, 300)))
				msg = cond.Message
			}
			if rss := OwnedReplicaSets(c.S, d); len(rss) > 0 {
				rs := rss[0] // the newest ReplicaSet is the one the rollout waits on
				for _, rc := range rs.Status.Conditions {
					if rc.Type == appsv1.ReplicaSetReplicaFailure && rc.Status == corev1.ConditionTrue && msg == "" {
						ev = append(ev, fmt.Sprintf("rs/%s status.conditions[ReplicaFailure]: %s", rs.Name, oneLine(rc.Message, 300)))
						msg = rc.Message
					}
				}
				if e := lastEvent(matchingEvents(c.S.EventsFor("ReplicaSet", rs.Namespace, rs.Name, rs.UID), "", "FailedCreate")); e != nil {
					ev = append(ev, "rs/"+rs.Name+": "+describeEvent(c.S.Now, e))
					if msg == "" {
						msg = e.Message
					}
				}
			}
			if msg == "" {
				return nil
			}
			cause, fix := classifyCreateFailure(msg)
			return []Finding{{Severity: Error,
				Summary:  "Pods cannot be created: " + oneLine(msgCore(msg), 110),
				Cause:    cause,
				Evidence: append(ev, rolloutCounts(d)),
				Fix:      []string{fix},
				Verify: []string{fmt.Sprintf("kubectl get events%s --field-selector reason=FailedCreate", nsFlag(d.Namespace)),
					"kubectl describe resourcequota" + nsFlag(d.Namespace)}}}
		}),
		deployRule("rollout-quota-exceeded", "rollouts", "A ResourceQuota leaves no room for the missing pods", func(c *Ctx, d *appsv1.Deployment) []Finding {
			missing := replicas(d) - d.Status.Replicas
			if missing <= 0 || len(c.S.Quotas) == 0 {
				return nil
			}
			per := templateUsage(&d.Spec.Template)
			var out []Finding
			for _, q := range c.S.Quotas {
				if q.Namespace != d.Namespace {
					continue
				}
				var ev []string
				for _, name := range sortedKeys(toStringMap(q.Spec.Hard)) {
					rn := corev1.ResourceName(name)
					need, ok := per[rn]
					if !ok {
						if needsExplicit(rn) && !hasLimitRangeDefault(c, d.Namespace, rn) && missingResource(&d.Spec.Template, rn) {
							ev = append(ev, fmt.Sprintf("quota %s limits %s, and the pod template does not set it (pods are rejected with \"must specify %s\")", q.Name, rn, rn))
						}
						continue
					}
					hard := q.Spec.Hard[rn]
					used := q.Status.Used[rn]
					after := used.DeepCopy()
					after.Add(need)
					if after.Cmp(hard) > 0 {
						ev = append(ev, fmt.Sprintf("quota %s: %s used %s of %s hard; one more pod needs %s", q.Name, rn, formatQty(baseName(rn), used), formatQty(baseName(rn), hard), formatQty(baseName(rn), need)))
					}
				}
				if len(ev) == 0 {
					continue
				}
				out = append(out, Finding{Severity: Error,
					Summary:  fmt.Sprintf("%d replica(s) missing: ResourceQuota %s has no room for another pod", missing, q.Name),
					Cause:    "ResourceQuota admission rejects any pod that would push the namespace over a hard limit, so the ReplicaSet controller cannot create the missing replicas. The rollout waits forever.",
					Evidence: append(ev, rolloutCounts(d)),
					Fix: []string{"Raise the quota (kubectl edit resourcequota " + q.Name + nsFlag(d.Namespace) + "), lower the template's requests/limits, or free quota by scaling down other workloads.",
						"During a RollingUpdate, maxSurge pods need quota on top of the running ones: set maxSurge: 0 if the quota is tight."},
					Verify: []string{"kubectl describe resourcequota " + q.Name + nsFlag(d.Namespace)}})
			}
			return out
		}),
		deployRule("rollout-pdb-blocks-eviction", "rollouts", "A PodDisruptionBudget allows zero disruptions, so drains and evictions hang", func(c *Ctx, d *appsv1.Deployment) []Finding {
			var out []Finding
			for i := range c.S.PDBs {
				pdb := &c.S.PDBs[i]
				if pdb.Namespace != d.Namespace || pdb.Spec.Selector == nil {
					continue
				}
				sel, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector)
				if err != nil || sel.Empty() || !sel.Matches(labels.Set(d.Spec.Template.Labels)) {
					continue
				}
				var ev []string
				spec := pdbSpec(pdb)
				ev = append(ev, fmt.Sprintf("pdb/%s: %s, selects this deployment's pods", pdb.Name, spec))
				blocking := false
				why := ""
				if r := replicas(d); pdb.Spec.MinAvailable != nil {
					if v, err := intstr.GetScaledValueFromIntOrPercent(pdb.Spec.MinAvailable, int(r), true); err == nil && int32(v) >= r {
						blocking, why = true, fmt.Sprintf("minAvailable %s >= replicas %d: it can never allow an eviction", pdb.Spec.MinAvailable.String(), r)
					}
				} else if pdb.Spec.MaxUnavailable != nil {
					if v, err := intstr.GetScaledValueFromIntOrPercent(pdb.Spec.MaxUnavailable, int(r), false); err == nil && v == 0 {
						blocking, why = true, fmt.Sprintf("maxUnavailable %s: it never allows an eviction", pdb.Spec.MaxUnavailable.String())
					}
				}
				if !blocking && pdb.Status.ObservedGeneration > 0 && pdb.Status.DisruptionsAllowed == 0 && pdb.Status.ExpectedPods > 0 {
					blocking, why = true, fmt.Sprintf("status: disruptionsAllowed=0 (currentHealthy=%d, desiredHealthy=%d, expectedPods=%d): unhealthy pods use up the budget", pdb.Status.CurrentHealthy, pdb.Status.DesiredHealthy, pdb.Status.ExpectedPods)
				}
				if !blocking {
					continue
				}
				out = append(out, Finding{Severity: Warning,
					Summary:  fmt.Sprintf("PodDisruptionBudget %s allows 0 disruptions: node drains will hang", pdb.Name),
					Cause:    "Evictions (kubectl drain, node upgrades, the cluster autoscaler scaling down) go through the PodDisruptionBudget, and this one allows none, so they retry forever. Note that a Deployment rollout itself does not go through the PDB; maxUnavailable/maxSurge govern it.",
					Evidence: append(ev, why),
					Fix: []string{"Allow at least one disruption: with N replicas use minAvailable N-1 or maxUnavailable 1 (or run more replicas).",
						"If pods are unhealthy, fix them first: unhealthy pods count against the budget (or set unhealthyPodEvictionPolicy: AlwaysAllow)."},
					Verify: []string{fmt.Sprintf("kubectl get pdb %s%s", pdb.Name, nsFlag(d.Namespace))}})
			}
			return out
		}),
		deployRule("rollout-paused", "rollouts", "The rollout is paused", func(c *Ctx, d *appsv1.Deployment) []Finding {
			if !d.Spec.Paused {
				return nil
			}
			return []Finding{{Severity: Warning,
				Summary:  "Rollout paused: template changes are not being rolled out",
				Cause:    "spec.paused is true (kubectl rollout pause), so the controller ignores changes to the pod template until it is resumed.",
				Evidence: []string{"spec.paused: true", rolloutCounts(d)},
				Fix:      []string{"kubectl rollout resume deploy/" + d.Name + nsFlag(d.Namespace)},
				Verify:   []string{fmt.Sprintf("kubectl get deploy %s%s -o jsonpath='{.spec.paused}'", d.Name, nsFlag(d.Namespace))}}}
		}),
		deployRule("rollout-unavailable", "rollouts", "Fewer replicas are available than desired", func(c *Ctx, d *appsv1.Deployment) []Finding {
			want := replicas(d)
			if want == 0 || d.Status.AvailableReplicas >= want {
				return nil
			}
			if cond := deployCondition(d, appsv1.DeploymentProgressing); cond != nil && cond.Reason == "ProgressDeadlineExceeded" && cond.Status == corev1.ConditionFalse {
				return nil // rollout-progress-deadline says it with more detail
			}
			sev := Warning
			if d.Status.AvailableReplicas == 0 {
				sev = Error
			}
			ev := []string{rolloutCounts(d)}
			pods := podSummary(c, d)
			ev = append(ev, pods...)
			cause := "Some replicas are not available yet. If the rollout is recent this may just be in progress; the pod findings below say what the new pods are waiting for."
			if len(pods) == 0 && d.Status.Replicas < want {
				cause = "The controller has not created all the replicas. Look for quota or admission problems (FailedCreate events on the ReplicaSet)."
			}
			return []Finding{{Severity: sev,
				Summary:  fmt.Sprintf("%d of %d replicas available", d.Status.AvailableReplicas, want),
				Cause:    cause,
				Evidence: ev,
				Fix:      []string{"See the pod findings: kubectl why deploy/" + d.Name + nsFlag(d.Namespace) + " lists them under this Deployment."},
				Verify:   deployVerify(d)}}
		}),
	}
}

func pdbSpec(pdb *policyv1.PodDisruptionBudget) string {
	if pdb.Spec.MinAvailable != nil {
		return "minAvailable=" + pdb.Spec.MinAvailable.String()
	}
	if pdb.Spec.MaxUnavailable != nil {
		return "maxUnavailable=" + pdb.Spec.MaxUnavailable.String()
	}
	return "no minAvailable/maxUnavailable"
}

// templateUsage is what one pod of the template counts against a quota.
func templateUsage(t *corev1.PodTemplateSpec) corev1.ResourceList {
	p := &corev1.Pod{Spec: t.Spec}
	req := podRequests(p)
	lim := corev1.ResourceList{}
	for _, c := range t.Spec.Containers {
		for k, v := range c.Resources.Limits {
			q := lim[k]
			q.Add(v)
			lim[k] = q
		}
	}
	out := corev1.ResourceList{
		corev1.ResourcePods:               *resource.NewQuantity(1, resource.DecimalSI),
		corev1.ResourceName("count/pods"): *resource.NewQuantity(1, resource.DecimalSI),
	}
	for k, v := range req {
		if k == corev1.ResourceCPU || k == corev1.ResourceMemory || k == corev1.ResourceEphemeralStorage {
			out[k] = v
			out[corev1.ResourceName("requests."+string(k))] = v
		}
	}
	for k, v := range lim {
		if k == corev1.ResourceCPU || k == corev1.ResourceMemory || k == corev1.ResourceEphemeralStorage {
			out[corev1.ResourceName("limits."+string(k))] = v
		}
	}
	return out
}

func baseName(rn corev1.ResourceName) corev1.ResourceName {
	s := string(rn)
	s = strings.TrimPrefix(s, "requests.")
	s = strings.TrimPrefix(s, "limits.")
	return corev1.ResourceName(s)
}

func needsExplicit(rn corev1.ResourceName) bool {
	switch rn {
	case "requests.cpu", "requests.memory", "limits.cpu", "limits.memory", "cpu", "memory":
		return true
	}
	return false
}

func missingResource(t *corev1.PodTemplateSpec, rn corev1.ResourceName) bool {
	base := baseName(rn)
	useLimits := strings.HasPrefix(string(rn), "limits.")
	for _, c := range t.Spec.Containers {
		_, hasReq := c.Resources.Requests[base]
		_, hasLim := c.Resources.Limits[base]
		if useLimits && !hasLim {
			return true
		}
		if !useLimits && !hasReq && !hasLim {
			return true
		}
	}
	return false
}

func hasLimitRangeDefault(c *Ctx, ns string, rn corev1.ResourceName) bool {
	if c.S.Unavailable["limitranges"] {
		return true // unknown: assume a default exists rather than raise a false alarm
	}
	base := baseName(rn)
	for _, lr := range c.S.LimitRanges {
		if lr.Namespace != ns {
			continue
		}
		for _, item := range lr.Spec.Limits {
			if item.Type != corev1.LimitTypeContainer {
				continue
			}
			if _, ok := item.Default[base]; ok {
				return true
			}
			if _, ok := item.DefaultRequest[base]; ok && !strings.HasPrefix(string(rn), "limits.") {
				return true
			}
		}
	}
	return false
}
