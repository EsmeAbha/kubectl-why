package diagnose

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func containerEvents(evs []*corev1.Event, container, prefix string, reasons ...string) []*corev1.Event {
	var out []*corev1.Event
	for _, e := range matchingEvents(evs, prefix, reasons...) {
		fp := e.InvolvedObject.FieldPath
		if fp == "" || strings.Contains(fp, "{"+container+"}") {
			out = append(out, e)
		}
	}
	return out
}

// probeFailureCause reads the kubelet's probe failure message.
func probeFailureCause(msg string) (string, string) {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "connection refused"):
		return "Nothing is listening on the probed port: the app is still starting, crashed, listens on another port, or binds to 127.0.0.1 instead of 0.0.0.0.",
			"Check which port the app really listens on and that it binds to all interfaces; compare with the probe port."
	case strings.Contains(m, "statuscode") || strings.Contains(m, "status code"):
		return "The app answers on the probe path, but with a non-2xx/3xx status: it considers itself unhealthy, or the path is wrong (a 404).",
			"Call the endpoint yourself (kubectl port-forward, then curl the path) and check the status; a 404 means the path is wrong."
	case strings.Contains(m, "timeout") || strings.Contains(m, "deadline exceeded") || strings.Contains(m, "timed out"):
		return "The probe did not get an answer within timeoutSeconds: the app is overloaded, blocked (for example on a database), or the timeout is too tight.",
			"Raise timeoutSeconds (default 1s) or make the health endpoint cheap and independent of downstream services."
	case strings.Contains(m, "no route to host") || strings.Contains(m, "connect: network"):
		return "The kubelet could not reach the pod IP: a node networking (CNI) problem.",
			"Check the CNI pods on that node."
	case strings.Contains(m, "exit code") || strings.Contains(m, "command"):
		return "The exec probe command exited non-zero.",
			"Run the probe command yourself: kubectl exec into the container and run it."
	}
	return "The probe is failing; the kubelet's message is quoted in the evidence.", "Reproduce the probe by hand (kubectl exec or port-forward)."
}

func probeFinding(c *Ctx, p *corev1.Pod, ct container, kind string, probe *corev1.Probe, evs []*corev1.Event, sev Severity, summary, effect string) Finding {
	ev := []string{fmt.Sprintf("%sProbe: %s", strings.ToLower(kind), describeProbe(probe))}
	if ct.Status != nil {
		ev = append(ev, fmt.Sprintf("%s: ready=%v restartCount=%d", ct.field(), ct.Status.Ready, ct.Status.RestartCount))
	}
	cause, fix := "", ""
	if e := lastEvent(evs); e != nil {
		ev = append(ev, describeEvent(c.S.Now, e))
		cause, fix = probeFailureCause(e.Message)
	} else {
		cause = "The container is not ready and there are no recent probe failure events (events expire after an hour by default)."
		fix = "Watch for new events: kubectl get events --watch."
	}
	if m := portMismatch(ct.Spec, probe); m != "" {
		ev = append(ev, m)
	}
	return Finding{Severity: sev,
		Summary:  summary,
		Cause:    effect + " " + cause,
		Evidence: ev,
		Fix: []string{fix,
			"If the app is just slow to start, add a startupProbe (or raise initialDelaySeconds) instead of loosening the probe."},
		Verify: []string{fmt.Sprintf("kubectl get events%s --field-selector involvedObject.name=%s,reason=Unhealthy", nsFlag(p.Namespace), p.Name),
			fmt.Sprintf("kubectl get pod %s%s -o jsonpath='{.spec.containers[?(@.name==\"%s\")].%sProbe}'", p.Name, nsFlag(p.Namespace), ct.Spec.Name, strings.ToLower(kind))},
	}
}

func probeRules() []Rule {
	return []Rule{
		podRule("probe-readiness-failing", "probes", "Readiness probe failing: the pod is running but gets no traffic", func(c *Ctx, p *corev1.Pod) []Finding {
			var out []Finding
			evs := podEvents(c, p)
			for _, ct := range containers(p) {
				if ct.Init || ct.Spec.ReadinessProbe == nil || ct.Status == nil || ct.Status.State.Running == nil || ct.Status.Ready {
					continue
				}
				if ct.Status.Started != nil && !*ct.Status.Started {
					continue // the startup probe has not passed yet; readiness is not running
				}
				fails := containerEvents(evs, ct.Spec.Name, "Readiness probe failed", "Unhealthy")
				out = append(out, probeFinding(c, p, ct, "Readiness", ct.Spec.ReadinessProbe, fails, Error,
					fmt.Sprintf("Not ready: readiness probe failing for %s", ct.label()),
					"The container runs, but its readiness probe fails, so the pod is removed from Service endpoints and gets no traffic (and a rollout waiting on it stalls)."))
			}
			return out
		}),
		podRule("probe-liveness-failing", "probes", "Liveness probe failing: the kubelet keeps restarting the container", func(c *Ctx, p *corev1.Pod) []Finding {
			var out []Finding
			evs := podEvents(c, p)
			for _, ct := range containers(p) {
				if ct.Spec.LivenessProbe == nil {
					continue
				}
				fails := containerEvents(evs, ct.Spec.Name, "Liveness probe failed", "Unhealthy")
				kills := containerEvents(evs, ct.Spec.Name, "failed liveness probe", "Killing")
				if len(fails) == 0 && len(kills) == 0 {
					continue
				}
				f := probeFinding(c, p, ct, "Liveness", ct.Spec.LivenessProbe, fails, Error,
					fmt.Sprintf("Restarting: liveness probe failing for %s", ct.label()),
					"The liveness probe fails failureThreshold times in a row, so the kubelet kills and restarts the container (exit 137/143), which often ends in CrashLoopBackOff.")
				if e := lastEvent(kills); e != nil {
					f.Evidence = append(f.Evidence, describeEvent(c.S.Now, e))
				}
				f.Fix = append(f.Fix, "A liveness probe should only check that the process is alive, never downstream dependencies: a slow database must not restart every pod.")
				out = append(out, f)
			}
			return out
		}),
		podRule("probe-startup-failing", "probes", "Startup probe failing: the container never finishes starting", func(c *Ctx, p *corev1.Pod) []Finding {
			var out []Finding
			evs := podEvents(c, p)
			for _, ct := range containers(p) {
				if ct.Spec.StartupProbe == nil {
					continue
				}
				fails := containerEvents(evs, ct.Spec.Name, "Startup probe failed", "Unhealthy")
				if len(fails) == 0 {
					continue
				}
				pr := ct.Spec.StartupProbe
				budget := orDefault(pr.PeriodSeconds, 10) * orDefault(pr.FailureThreshold, 3)
				f := probeFinding(c, p, ct, "Startup", pr, fails, Error,
					fmt.Sprintf("Not started: startup probe failing for %s", ct.label()),
					fmt.Sprintf("The startup probe gives the app about %ds (periodSeconds x failureThreshold) to start; after that the kubelet restarts it.", budget+pr.InitialDelaySeconds))
				out = append(out, f)
			}
			return out
		}),
		podRule("probe-port-undeclared", "probes", "A probe targets a port the container does not declare", func(c *Ctx, p *corev1.Pod) []Finding {
			var out []Finding
			for _, ct := range containers(p) {
				for _, pr := range []struct {
					kind  string
					probe *corev1.Probe
				}{{"readiness", ct.Spec.ReadinessProbe}, {"liveness", ct.Spec.LivenessProbe}, {"startup", ct.Spec.StartupProbe}} {
					port, ok := probePort(pr.probe)
					if !ok || port.Type != intstr.String || hasNamedPort(ct.Spec, port.StrVal) {
						continue
					}
					out = append(out, Finding{Severity: Error,
						Summary:  fmt.Sprintf("%s probe of %s uses port name %q, which the container does not declare", pr.kind, ct.label(), port.StrVal),
						Cause:    "A named probe port must match a containerPorts[].name of the same container. The kubelet cannot resolve it, so the probe fails every time.",
						Evidence: []string{fmt.Sprintf("%sProbe: %s", pr.kind, describeProbe(pr.probe)), "declared ports: " + declaredPorts(ct.Spec)},
						Fix:      []string{fmt.Sprintf("Name the container port %q (ports: [{name: %s, containerPort: <n>}]) or use the port number in the probe.", port.StrVal, port.StrVal)},
						Verify:   []string{fmt.Sprintf("kubectl get pod %s%s -o jsonpath='{.spec.containers[?(@.name==\"%s\")].ports}'", p.Name, nsFlag(p.Namespace), ct.Spec.Name)},
					})
				}
			}
			return out
		}),
	}
}

func probePort(p *corev1.Probe) (intstr.IntOrString, bool) {
	switch {
	case p == nil:
		return intstr.IntOrString{}, false
	case p.HTTPGet != nil:
		return p.HTTPGet.Port, true
	case p.TCPSocket != nil:
		return p.TCPSocket.Port, true
	}
	return intstr.IntOrString{}, false
}

func hasNamedPort(c *corev1.Container, name string) bool {
	for _, p := range c.Ports {
		if p.Name == name {
			return true
		}
	}
	return false
}

func declaredPorts(c *corev1.Container) string {
	if len(c.Ports) == 0 {
		return "none"
	}
	var s []string
	for _, p := range c.Ports {
		if p.Name != "" {
			s = append(s, fmt.Sprintf("%s=%d", p.Name, p.ContainerPort))
		} else {
			s = append(s, fmt.Sprint(p.ContainerPort))
		}
	}
	return strings.Join(s, ", ")
}

// portMismatch notes when a numeric probe port is not among the declared ports. This is a
// hint, not an error: declaring ports is optional and the app may listen anyway.
func portMismatch(c *corev1.Container, probe *corev1.Probe) string {
	port, ok := probePort(probe)
	if !ok || port.Type != intstr.Int || len(c.Ports) == 0 {
		return ""
	}
	for _, p := range c.Ports {
		if p.ContainerPort == port.IntVal {
			return ""
		}
	}
	return fmt.Sprintf("hint: the probe uses port %d but the container declares %s", port.IntVal, declaredPorts(c))
}
