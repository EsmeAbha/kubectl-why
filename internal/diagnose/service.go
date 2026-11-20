package diagnose

import (
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func svcPods(c *Ctx, svc *corev1.Service) []*corev1.Pod {
	var out []*corev1.Pod
	for _, p := range c.S.PodsMatching(svc.Namespace, labels.SelectorFromSet(svc.Spec.Selector)) {
		if !terminal(p) && p.DeletionTimestamp == nil {
			out = append(out, p)
		}
	}
	return out
}

func sliceSummary(c *Ctx, svc *corev1.Service) (string, int) {
	slices, ready, total := 0, 0, 0
	for _, s := range c.S.EndpointSlices {
		if s.Namespace != svc.Namespace || s.Labels[discoveryv1.LabelServiceName] != svc.Name {
			continue
		}
		slices++
		for _, e := range s.Endpoints {
			total++
			if e.Conditions.Ready == nil || *e.Conditions.Ready {
				ready++
			}
		}
	}
	if c.S.Unavailable["endpointslices"] {
		return "EndpointSlices: not readable", -1
	}
	return fmt.Sprintf("EndpointSlices: %d slice(s), %d endpoint(s), %d ready", slices, total, ready), ready
}

func svcVerify(svc *corev1.Service) []string {
	return []string{
		fmt.Sprintf("kubectl get endpointslices%s -l kubernetes.io/service-name=%s", nsFlag(svc.Namespace), svc.Name),
		fmt.Sprintf("kubectl get pods%s -l %s --show-labels", nsFlag(svc.Namespace), labelString(svc.Spec.Selector)),
	}
}

func serviceRules() []Rule {
	return []Rule{
		svcRule("svc-selector-no-match", "services", "The Service's selector matches no pods", func(c *Ctx, svc *corev1.Service) []Finding {
			if svc.Spec.Type == corev1.ServiceTypeExternalName || len(svc.Spec.Selector) == 0 || c.S.Unavailable["pods"] {
				return nil
			}
			if len(c.S.PodsMatching(svc.Namespace, labels.SelectorFromSet(svc.Spec.Selector))) > 0 {
				return nil
			}
			slices, _ := sliceSummary(c, svc)
			ev := []string{"spec.selector: " + labelString(svc.Spec.Selector), "pods in " + svc.Namespace + " matching it: 0", slices}
			ev = append(ev, nearMisses(c, svc)...)
			return []Finding{{Severity: Error,
				Summary:  fmt.Sprintf("No endpoints: selector %s matches no pods", labelString(svc.Spec.Selector)),
				Cause:    "A Service sends traffic to the pods whose labels match all of spec.selector. None do, so it has no endpoints and connections fail (refused or time out).",
				Evidence: ev,
				Fix: []string{"Make the selector and the pod template labels agree; the closest pods are listed above with the labels that differ.",
					"Remember the selector must match the *pod* labels (spec.template.metadata.labels), not the Deployment's own labels."},
				Verify: svcVerify(svc)}}
		}),
		svcRule("svc-target-port-mismatch", "services", "The Service's targetPort is not a port the pods expose", func(c *Ctx, svc *corev1.Service) []Finding {
			if len(svc.Spec.Selector) == 0 {
				return nil
			}
			pods := svcPods(c, svc)
			if len(pods) == 0 {
				return nil
			}
			var out []Finding
			for _, sp := range svc.Spec.Ports {
				tp := sp.TargetPort
				if tp.Type == intstr.Int && tp.IntVal == 0 {
					tp = intstr.FromInt32(sp.Port)
				}
				matched, declaresAny := 0, false
				var seen []string
				for _, p := range pods {
					ok := false
					for _, ct := range p.Spec.Containers {
						for _, cp := range ct.Ports {
							declaresAny = true
							if (tp.Type == intstr.String && cp.Name == tp.StrVal) || (tp.Type == intstr.Int && cp.ContainerPort == tp.IntVal) {
								ok = true
							}
						}
					}
					if ok {
						matched++
					} else if len(seen) < 3 {
						seen = append(seen, fmt.Sprintf("pod/%s declares %s", p.Name, podPorts(p)))
					}
				}
				if matched > 0 {
					continue
				}
				ev := append([]string{fmt.Sprintf("spec.ports[%s]: port=%d targetPort=%s", portName(sp), sp.Port, portString(tp)),
					fmt.Sprintf("%d pod(s) match the selector, none expose that port", len(pods))}, seen...)
				if tp.Type == intstr.String {
					slices, _ := sliceSummary(c, svc)
					out = append(out, Finding{Severity: Error,
						Summary:  fmt.Sprintf("Port %d: named targetPort %q is not a container port name in the selected pods", sp.Port, tp.StrVal),
						Cause:    "A named targetPort is resolved per pod against containers[].ports[].name. No selected pod has a port with that name, so the endpoints for this port are empty.",
						Evidence: append(ev, slices),
						Fix:      []string{fmt.Sprintf("Name the container port %q in the pod template, or set targetPort to the container port number.", tp.StrVal)},
						Verify:   svcVerify(svc)})
				} else if declaresAny {
					out = append(out, Finding{Severity: Warning,
						Summary:  fmt.Sprintf("Port %d: targetPort %d is not among the pods' declared container ports", sp.Port, tp.IntVal),
						Cause:    "A numeric targetPort is used as-is, whether or not the container declares it, so endpoints exist but traffic goes to a port the app probably does not listen on (connection refused). Declared ports are only documentation, so this is a strong hint rather than proof.",
						Evidence: ev,
						Fix:      []string{"Set targetPort to the port the application listens on (see the pods' declared ports above)."},
						Verify:   []string{fmt.Sprintf("kubectl port-forward%s svc/%s %d:%d   # then curl localhost:%d", nsFlag(svc.Namespace), svc.Name, sp.Port, sp.Port, sp.Port)}})
				}
			}
			return out
		}),
		svcRule("svc-no-ready-pods", "services", "The selected pods exist but none is ready", func(c *Ctx, svc *corev1.Service) []Finding {
			if len(svc.Spec.Selector) == 0 || svc.Spec.PublishNotReadyAddresses {
				return nil
			}
			pods := svcPods(c, svc)
			if len(pods) == 0 {
				return nil
			}
			var notReady []string
			for _, p := range pods {
				if podReady(p) {
					return nil
				}
				notReady = append(notReady, "pod/"+p.Name)
			}
			slices, _ := sliceSummary(c, svc)
			ev := []string{fmt.Sprintf("%d pod(s) match the selector, 0 ready: %s", len(pods), joinLimit(notReady, 5)), slices}
			ev = append(ev, firstPodProblem(c, pods)...)
			return []Finding{{Severity: Error,
				Summary:  fmt.Sprintf("No ready endpoints: %d matching pod(s), none ready", len(pods)),
				Cause:    "Only ready pods receive traffic. The selector is right, but every selected pod is failing its readiness check or not running yet.",
				Evidence: ev,
				Fix:      []string{"Fix the pods: kubectl why " + notReady[0] + nsFlag(svc.Namespace)},
				Verify:   svcVerify(svc)}}
		}),
		svcRule("svc-no-selector-no-endpoints", "services", "A Service without a selector has no manual endpoints", func(c *Ctx, svc *corev1.Service) []Finding {
			if len(svc.Spec.Selector) != 0 || svc.Spec.Type == corev1.ServiceTypeExternalName {
				return nil
			}
			if svc.Namespace == "default" && svc.Name == "kubernetes" {
				return nil
			}
			slices, ready := sliceSummary(c, svc)
			if ready != 0 {
				return nil
			}
			return []Finding{{Severity: Warning,
				Summary:  "No selector and no endpoints",
				Cause:    "A Service without a selector does not pick pods; someone (an operator, or you) must create EndpointSlices for it. There are none with ready endpoints.",
				Evidence: []string{"spec.selector: <none>", slices},
				Fix:      []string{"Add a selector, or create an EndpointSlice labelled kubernetes.io/service-name=" + svc.Name + "."},
				Verify:   []string{fmt.Sprintf("kubectl get endpointslices%s -l kubernetes.io/service-name=%s -o yaml", nsFlag(svc.Namespace), svc.Name)}}}
		}),
	}
}

func portName(sp corev1.ServicePort) string {
	if sp.Name != "" {
		return sp.Name
	}
	return fmt.Sprint(sp.Port)
}

func podPorts(p *corev1.Pod) string {
	var s []string
	for _, c := range p.Spec.Containers {
		for _, cp := range c.Ports {
			if cp.Name != "" {
				s = append(s, fmt.Sprintf("%s=%d", cp.Name, cp.ContainerPort))
			} else {
				s = append(s, fmt.Sprint(cp.ContainerPort))
			}
		}
	}
	if len(s) == 0 {
		return "no ports"
	}
	return "ports " + strings.Join(s, ", ")
}

// nearMisses lists the pods that come closest to the selector, with what differs. This is
// usually the whole answer: app=web vs app=webapp, or a version label left in the selector.
func nearMisses(c *Ctx, svc *corev1.Service) []string {
	type cand struct {
		p     *corev1.Pod
		score int
		diff  []string
	}
	var cands []cand
	for i := range c.S.Pods {
		p := &c.S.Pods[i]
		if p.Namespace != svc.Namespace || terminal(p) {
			continue
		}
		score := 0
		var diff []string
		for _, k := range sortedKeys(svc.Spec.Selector) {
			want := svc.Spec.Selector[k]
			got, ok := p.Labels[k]
			switch {
			case ok && got == want:
				score += 2
			case ok:
				score++
				if got != "" && (strings.Contains(want, got) || strings.Contains(got, want)) {
					score++ // web vs webapp: the likely typo ranks first
				}
				diff = append(diff, fmt.Sprintf("%s=%s (selector wants %s)", k, got, want))
			default:
				diff = append(diff, fmt.Sprintf("no %s label (selector wants %s)", k, want))
			}
		}
		if score > 0 {
			cands = append(cands, cand{p, score, diff})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].score > cands[j].score })
	var out []string
	for i, cd := range cands {
		if i == 3 {
			break
		}
		out = append(out, fmt.Sprintf("closest: pod/%s has %s", cd.p.Name, strings.Join(cd.diff, ", ")))
	}
	if len(out) == 0 {
		out = append(out, "no pod in the namespace has any of the selector's labels")
	}
	return out
}

func firstPodProblem(c *Ctx, pods []*corev1.Pod) []string {
	for _, p := range pods {
		for _, r := range Rules() {
			if r.Kind != "Pod" {
				continue
			}
			for _, f := range r.check(c, p) {
				if f.Severity == Error {
					return []string{fmt.Sprintf("pod/%s: %s", p.Name, f.Summary)}
				}
			}
		}
	}
	return nil
}
