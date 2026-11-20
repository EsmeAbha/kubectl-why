package diagnose

import (
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
)

// ---- image pulls --------------------------------------------------------------------

type pullClass struct {
	id, summary, cause string
	fix                []string
}

var pullClasses = []struct {
	re *regexp.Regexp
	c  pullClass
}{
	{regexp.MustCompile(`(?i)toomanyrequests|429 too many requests|rate limit`), pullClass{"rate-limited", "registry rate limit",
		"The registry refused the pull because of a rate limit (Docker Hub limits anonymous pulls per IP).",
		[]string{"Authenticate pulls with an imagePullSecret, use a pull-through cache or mirror, or copy the image to your own registry."}}},
	{regexp.MustCompile(`(?i)x509|certificate signed by unknown authority|tls: failed to verify`), pullClass{"tls", "registry TLS certificate not trusted",
		"The node does not trust the registry's TLS certificate.",
		[]string{"Install the registry's CA on the nodes (containerd: /etc/containerd/certs.d/<registry>/ca.crt), or use a certificate from a public CA."}}},
	{regexp.MustCompile(`(?i)no such host|i/o timeout|connection refused|network is unreachable|dial tcp|tls handshake timeout|context deadline exceeded|server misbehaving`), pullClass{"unreachable", "registry unreachable",
		"The node could not reach the registry: DNS failed, the connection was refused, or it timed out.",
		[]string{"Check the registry hostname for typos.", "From a node (or a debug pod with hostNetwork) test DNS and HTTPS to the registry; check egress firewall rules, proxies and private endpoints."}}},
	{regexp.MustCompile(`(?i)pull access denied|requested access to the resource is denied|may require .?authorization`), pullClass{"denied-or-missing", "access denied, or the repository does not exist",
		"The registry said 'pull access denied'. Docker Hub and several other registries answer this way both when credentials are missing and when the repository does not exist at all, so it is one of the two.",
		[]string{"Check the repository name for typos first (`docker.io/library/<name>` vs `docker.io/<org>/<name>`).", "If it is private, add an imagePullSecret for that registry."}}},
	{regexp.MustCompile(`(?i)401 unauthorized|403 forbidden|unauthorized|authentication required|authorization failed|failed to authorize|no basic auth credentials|denied:`), pullClass{"auth", "registry authentication failed",
		"The registry requires credentials and the node had none, or they were wrong or expired.",
		[]string{"Create a docker-registry Secret and reference it in spec.imagePullSecrets (or on the ServiceAccount).", "If it is already there, check it is for this registry host and not expired (ECR tokens last 12 hours)."}}},
	{regexp.MustCompile(`(?i)no match for platform|exec format error`), pullClass{"platform", "image has no build for this node's CPU architecture",
		"The image manifest has no variant for this node's OS/architecture (for example an amd64-only image on arm64 nodes).",
		[]string{"Build a multi-arch image (docker buildx --platform linux/amd64,linux/arm64), or schedule onto matching nodes with a kubernetes.io/arch nodeSelector."}}},
	{regexp.MustCompile(`(?i)not found|manifest unknown|name unknown|no such image|does not exist`), pullClass{"not-found", "image tag or repository not found",
		"The registry answered, and has no image with this name and tag (or digest).",
		[]string{"Check the tag exists: list tags in the registry, or `crane ls <repo>` / `docker manifest inspect <image>`.", "A CI pipeline that has not pushed yet, or a typo in the tag, are the usual causes."}}},
}

func classifyPull(msg string) pullClass {
	for _, pc := range pullClasses {
		if pc.re.MatchString(msg) {
			return pc.c
		}
	}
	return pullClass{"unknown", "image pull failed", "The image could not be pulled; the runtime's message is quoted below.",
		[]string{"Read the 'Failed to pull image' event message for the runtime's error."}}
}

func imageRules() []Rule {
	return []Rule{podRule("image-pull", "images", "The image cannot be pulled (bad tag, auth, unreachable registry...)", func(c *Ctx, p *corev1.Pod) []Finding {
		var out []Finding
		evs := podEvents(c, p)
		for _, ct := range containers(p) {
			reason := waitingReason(ct.Status)
			if reason != "ErrImagePull" && reason != "ImagePullBackOff" && reason != "InvalidImageName" && reason != "ErrImageNeverPull" {
				continue
			}
			image := ct.Spec.Image
			ev := []string{fmt.Sprintf("%s.state.waiting: reason=%s message=%q", ct.field(), reason, oneLine(ct.Status.State.Waiting.Message, 300)),
				"image: " + image + ", imagePullPolicy: " + string(ct.Spec.ImagePullPolicy)}
			msg := ct.Status.State.Waiting.Message
			// The real error is in the kubelet's "Failed to pull image" event; ImagePullBackOff
			// only says "Back-off pulling image".
			pulls := matchingEvents(evs, image, "Failed")
			if e := lastEvent(pulls); e != nil {
				ev = append(ev, describeEvent(c.S.Now, e))
				msg += " " + e.Message
			}
			var pc pullClass
			switch reason {
			case "InvalidImageName":
				pc = pullClass{"invalid-name", "invalid image reference",
					"The image string is not a valid reference, so the kubelet never contacted a registry.",
					[]string{"Fix the image field: it must look like registry/repo:tag or repo@sha256:digest (no spaces, uppercase letters, or empty tag after ':')."}}
			case "ErrImageNeverPull":
				pc = pullClass{"never-pull", "imagePullPolicy is Never and the image is not on the node",
					"With imagePullPolicy: Never the kubelet only uses images already on the node, and this one is not there.",
					[]string{"Set imagePullPolicy: IfNotPresent, or load the image onto every node (kind load / minikube image load)."}}
			default:
				pc = classifyPull(msg)
			}
			fix := pc.fix
			if pc.id == "auth" || pc.id == "denied-or-missing" {
				ev, fix = pullSecretEvidence(c, p, ev, fix)
			}
			out = append(out, Finding{Severity: Error,
				Summary:  fmt.Sprintf("%s: %s for %s (%s)", reason, pc.summary, ct.label(), image),
				Cause:    pc.cause,
				Evidence: ev,
				Fix:      fix,
				Verify: []string{
					fmt.Sprintf("kubectl get events%s --field-selector involvedObject.name=%s,reason=Failed", nsFlag(p.Namespace), p.Name),
					fmt.Sprintf("kubectl get pod %s%s -o jsonpath='{.spec.imagePullSecrets}'", p.Name, nsFlag(p.Namespace)),
				}})
		}
		return out
	})}
}

func pullSecretEvidence(c *Ctx, p *corev1.Pod, ev, fix []string) ([]string, []string) {
	if len(p.Spec.ImagePullSecrets) == 0 {
		return append(ev, "spec.imagePullSecrets: none (the ServiceAccount "+saName(p)+" may still add some)"), fix
	}
	for _, ref := range p.Spec.ImagePullSecrets {
		s, err := c.S.GetSecret(p.Namespace, ref.Name)
		switch {
		case apierrors.IsNotFound(err):
			ev = append(ev, fmt.Sprintf("spec.imagePullSecrets[%s]: Secret does not exist", ref.Name))
			fix = append([]string{fmt.Sprintf("The pull Secret %q is referenced but missing: kubectl create secret docker-registry %s%s --docker-server=<registry> --docker-username=... --docker-password=...", ref.Name, ref.Name, nsFlag(p.Namespace))}, fix...)
		case err != nil:
			ev = append(ev, fmt.Sprintf("spec.imagePullSecrets[%s]: could not read (%v)", ref.Name, apierrors.ReasonForError(err)))
		case s.Type != corev1.SecretTypeDockerConfigJson && s.Type != corev1.SecretTypeDockercfg:
			ev = append(ev, fmt.Sprintf("spec.imagePullSecrets[%s]: type is %s, not kubernetes.io/dockerconfigjson", ref.Name, s.Type))
			fix = append([]string{"The pull Secret has the wrong type; recreate it with `kubectl create secret docker-registry`."}, fix...)
		default:
			ev = append(ev, fmt.Sprintf("spec.imagePullSecrets[%s]: exists, type %s (check it covers this registry host)", ref.Name, s.Type))
		}
	}
	return ev, fix
}

func saName(p *corev1.Pod) string {
	if p.Spec.ServiceAccountName == "" {
		return "default"
	}
	return p.Spec.ServiceAccountName
}

// ---- crashes ------------------------------------------------------------------------

func exitMeaning(code int32) string {
	switch code {
	case 0:
		return "exited successfully (code 0)"
	case 1:
		return "application error (code 1)"
	case 2:
		return "misuse of a shell builtin or bad command-line arguments (code 2)"
	case 126:
		return "command found but not executable (code 126)"
	case 127:
		return "command not found (code 127)"
	case 128:
		return "invalid exit argument (code 128)"
	case 130:
		return "interrupted, SIGINT (code 130)"
	case 134:
		return "aborted, SIGABRT (code 134): an assertion or uncaught native exception"
	case 137:
		return "killed, SIGKILL (code 137)"
	case 139:
		return "segmentation fault, SIGSEGV (code 139)"
	case 143:
		return "terminated, SIGTERM (code 143)"
	case 255:
		return "exit status out of range (code 255)"
	}
	if code > 128 && code < 160 {
		return fmt.Sprintf("killed by signal %d (code %d)", code-128, code)
	}
	return fmt.Sprintf("exited with code %d", code)
}

func exitAdvice(code int32) string {
	switch code {
	case 0:
		return "The main process finishes and exits 0, but the pod's restartPolicy is Always, so the kubelet restarts it in a loop. Either the command does not run a long-lived server (a script that ends, a server that daemonizes into the background), or this should be a Job."
	case 1:
		return "The application itself exited with an error. The reason is almost always in its last log lines: a missing environment variable, a database it cannot reach, a bad config file."
	case 2:
		return "Often a wrong flag or argument in command/args, or a shell script syntax error."
	case 134:
		return "The process aborted: look for an assertion or a native crash in the logs."
	case 137:
		return "SIGKILL without OOMKilled: the kubelet killed it after the termination grace period, after failed liveness probes, or something else sent kill -9."
	case 139:
		return "The process crashed with a segmentation fault: a native bug, or a binary built for another libc (alpine/musl vs glibc)."
	case 143:
		return "The process was asked to stop (SIGTERM) and exited: usually the kubelet restarting it after failed liveness probes, or it exits on SIGTERM from its own supervisor."
	}
	return "Check the last log lines for why the process exited."
}

var errLine = regexp.MustCompile(`(?i)\b(error|err|fatal|panic|exception|traceback|failed|failure|refused|denied|cannot|can't|unable|not found|no such|invalid|timeout|timed out|killed|segfault|oom)\b`)

func (c *Ctx) logExcerpt(p *corev1.Pod, container string, previous bool) *LogExcerpt {
	if !c.Opts.Logs || c.S.Logs == nil {
		return nil
	}
	ex := &LogExcerpt{Container: container, Previous: previous}
	text, err := c.S.Logs(p.Namespace, p.Name, container, previous, c.Opts.LogLines)
	if err != nil {
		ex.Error = oneLine(err.Error(), 200)
		return ex
	}
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		l = strings.TrimRight(l, "\r")
		if l == "" {
			continue
		}
		ex.Lines = append(ex.Lines, LogLine{Text: l, Highlight: errLine.MatchString(l)})
	}
	return ex
}

// killedByProbe reports whether the kubelet restarted the container because a liveness or
// startup probe failed; then the probe rule is the explanation, not the exit code.
func killedByProbe(c *Ctx, p *corev1.Pod, ct container) bool {
	evs := podEvents(c, p)
	if ct.Spec.LivenessProbe != nil && len(containerEvents(evs, ct.Spec.Name, "Liveness probe failed", "Unhealthy")) > 0 {
		return true
	}
	return ct.Spec.StartupProbe != nil && len(containerEvents(evs, ct.Spec.Name, "Startup probe failed", "Unhealthy")) > 0
}

func isBadCommand(ct container) bool {
	reason := waitingReason(ct.Status)
	if reason == "CreateContainerError" || reason == "RunContainerError" || reason == "StartError" {
		return true
	}
	t := lastTermination(ct.Status)
	return t != nil && (t.ExitCode == 126 || t.ExitCode == 127 || t.Reason == "StartError" || t.Reason == "ContainerCannotRun")
}

func crashed(ct container) (*corev1.ContainerStateTerminated, bool) {
	st := ct.Status
	if st == nil {
		return nil, false
	}
	t := lastTermination(st)
	if t == nil {
		return nil, false
	}
	if waitingReason(st) == "CrashLoopBackOff" {
		return t, true
	}
	if st.State.Terminated != nil && st.State.Terminated.ExitCode != 0 {
		return t, true // restartPolicy Never/OnFailure: it failed and stays failed
	}
	if st.RestartCount > 0 && st.LastTerminationState.Terminated != nil && st.LastTerminationState.Terminated.ExitCode != 0 && !st.Ready {
		return t, true
	}
	return nil, false
}

func crashRules() []Rule {
	return []Rule{
		podRule("crash-oomkilled", "crashes", "The container was OOMKilled: it used more memory than its limit", func(c *Ctx, p *corev1.Pod) []Finding {
			var out []Finding
			for _, ct := range containers(p) {
				t := lastTermination(ct.Status)
				if t == nil || t.Reason != "OOMKilled" {
					continue
				}
				lim, hasLim := ct.Spec.Resources.Limits[corev1.ResourceMemory]
				req, hasReq := ct.Spec.Resources.Requests[corev1.ResourceMemory]
				ev := []string{fmt.Sprintf("%s: lastState.terminated reason=OOMKilled exitCode=%d finishedAt=%s, restartCount=%d", ct.field(), t.ExitCode, t.FinishedAt.UTC().Format("2006-01-02T15:04:05Z"), ct.Status.RestartCount)}
				reqS := "<unset>"
				if hasReq {
					reqS = formatQty(corev1.ResourceMemory, req)
				}
				var cause string
				var fix []string
				if hasLim {
					ev = append(ev, fmt.Sprintf("resources: memory limit=%s request=%s", formatQty(corev1.ResourceMemory, lim), reqS))
					cause = fmt.Sprintf("The kernel killed the process because the container's memory reached its limit of %s. At the moment of the kill, usage was at the limit: it needed more than %s.", formatQty(corev1.ResourceMemory, lim), formatQty(corev1.ResourceMemory, lim))
					fix = []string{
						fmt.Sprintf("If the workload legitimately needs more, raise resources.limits.memory above %s (and set requests.memory close to real usage so the scheduler reserves it).", formatQty(corev1.ResourceMemory, lim)),
						"If usage should be lower, look for a leak or an unbounded cache. For a JVM, size the heap from the limit (-XX:MaxRAMPercentage=75); for Node.js set --max-old-space-size below the limit.",
					}
				} else {
					ev = append(ev, "resources: no memory limit, request="+reqS)
					cause = "The container has no memory limit, so this was the node running out of memory: the kernel OOM killer picked this process. Pods without requests are the first candidates."
					fix = []string{"Set requests.memory to the real usage (and a limit), so the scheduler stops overcommitting the node.", "Check the node: kubectl why node/" + p.Spec.NodeName}
				}
				out = append(out, Finding{Severity: Error,
					Summary:  fmt.Sprintf("OOMKilled: %s exceeded its memory limit %s (%d restarts)", ct.label(), qtyOr(lim, hasLim), ct.Status.RestartCount),
					Cause:    cause,
					Evidence: ev,
					Fix:      fix,
					Verify: []string{
						fmt.Sprintf("kubectl get pod %s%s -o jsonpath='{.status.containerStatuses[?(@.name==\"%s\")].lastState}'", p.Name, nsFlag(p.Namespace), ct.Spec.Name),
						fmt.Sprintf("kubectl top pod %s%s --containers   # needs metrics-server; shows current, not peak, usage", p.Name, nsFlag(p.Namespace)),
					},
					Explain: "Memory usage just before the kill is not recorded in the pod status; the kill itself proves usage reached the limit. kubectl-why does not read metrics-server, so it does not show the current usage.",
					Logs:    c.logExcerpt(p, ct.Spec.Name, ct.Status.State.Terminated == nil),
				})
			}
			return out
		}),
		podRule("crash-bad-command", "crashes", "The container's command or entrypoint cannot be executed", func(c *Ctx, p *corev1.Pod) []Finding {
			var out []Finding
			for _, ct := range containers(p) {
				if ct.Status == nil || !isBadCommand(ct) {
					continue
				}
				var ev []string
				msg := ""
				if w := ct.Status.State.Waiting; w != nil && w.Reason != "CrashLoopBackOff" {
					ev = append(ev, fmt.Sprintf("%s.state.waiting: reason=%s message=%q", ct.field(), w.Reason, oneLine(w.Message, 300)))
					msg = w.Message
				}
				if t := lastTermination(ct.Status); t != nil {
					ev = append(ev, fmt.Sprintf("%s: last terminated reason=%s exitCode=%d message=%q", ct.field(), t.Reason, t.ExitCode, oneLine(t.Message, 300)))
					msg += " " + t.Message
					if t.ExitCode == 127 || t.ExitCode == 126 {
						ev = append(ev, "exit code: "+exitMeaning(t.ExitCode))
					}
				}
				ev = append(ev, fmt.Sprintf("image: %s, command: %s, args: %s", ct.Spec.Image, quoteList(ct.Spec.Command), quoteList(ct.Spec.Args)))
				cause := "The runtime could not start the process the container is told to run."
				switch {
				case strings.Contains(msg, "executable file not found") || strings.Contains(msg, "not found in $PATH"):
					cause = "The command in spec.containers[].command (or the image's ENTRYPOINT) is not on the image's PATH."
				case strings.Contains(msg, "no such file or directory"):
					cause = "A file the container needs to start does not exist in the image: the command path, a script, or the interpreter in its #! line (for example /bin/bash on an Alpine or distroless image)."
				case strings.Contains(msg, "permission denied"):
					cause = "The command exists but is not executable (missing +x), or the user the container runs as may not run it."
				case strings.Contains(msg, "exec format error"):
					cause = "The binary was built for another CPU architecture, or a script has no #! line."
				}
				out = append(out, Finding{Severity: Error,
					Summary:  fmt.Sprintf("%s cannot start: bad command or entrypoint (%s)", ct.label(), firstNonEmpty(oneLine(msgCore(msg), 80), "see evidence")),
					Cause:    cause,
					Evidence: ev,
					Fix: []string{
						"Check the command against the image: kubectl debug -it " + p.Name + nsFlag(p.Namespace) + " --copy-to=" + p.Name + "-debug --container=" + ct.Spec.Name + " -- sh  (then `which <cmd>` / `ls -l <path>`)",
						"Remember command replaces the image ENTRYPOINT and args replaces CMD; set only args to keep the image's entrypoint.",
					},
					Verify: []string{fmt.Sprintf("kubectl get pod %s%s -o jsonpath='{.spec.containers[?(@.name==\"%s\")].command} {.spec.containers[?(@.name==\"%s\")].args}'", p.Name, nsFlag(p.Namespace), ct.Spec.Name, ct.Spec.Name)},
				})
			}
			return out
		}),
		podRule("crash-loop", "crashes", "The container keeps exiting (CrashLoopBackOff), with the exit code explained", func(c *Ctx, p *corev1.Pod) []Finding {
			var out []Finding
			for _, ct := range containers(p) {
				t, ok := crashed(ct)
				if !ok || t.Reason == "OOMKilled" || isBadCommand(ct) {
					continue
				}
				if (t.ExitCode == 137 || t.ExitCode == 143) && killedByProbe(c, p, ct) {
					continue // probe-liveness-failing / probe-startup-failing explain it
				}
				ev := []string{}
				if w := ct.Status.State.Waiting; w != nil {
					ev = append(ev, fmt.Sprintf("%s.state.waiting.reason=%s, restartCount=%d", ct.field(), w.Reason, ct.Status.RestartCount))
				} else {
					ev = append(ev, fmt.Sprintf("%s: restartCount=%d", ct.field(), ct.Status.RestartCount))
				}
				run := ""
				if !t.StartedAt.IsZero() && !t.FinishedAt.IsZero() {
					run = fmt.Sprintf(", ran for %s", t.FinishedAt.Sub(t.StartedAt.Time).Round(1e9))
				}
				ev = append(ev, fmt.Sprintf("last terminated: exitCode=%d reason=%s%s", t.ExitCode, t.Reason, run))
				if t.Message != "" {
					ev = append(ev, "termination message: "+oneLine(t.Message, 300))
				}
				if t.Signal != 0 {
					ev = append(ev, fmt.Sprintf("signal: %d", t.Signal))
				}
				label := "CrashLoopBackOff"
				if waitingReason(ct.Status) != "CrashLoopBackOff" {
					label = "Failed"
				}
				fix := []string{"Read the last log lines below (or kubectl logs --previous) for the actual error."}
				if t.ExitCode == 0 {
					fix = []string{"Make the command run in the foreground (no `&`, no daemon mode), or run it as a Job/CronJob if it is meant to finish."}
				}
				out = append(out, Finding{Severity: Error,
					Summary:  fmt.Sprintf("%s: %s %s", label, ct.label(), exitMeaning(t.ExitCode)),
					Cause:    exitAdvice(t.ExitCode),
					Evidence: ev,
					Fix:      fix,
					Verify:   []string{fmt.Sprintf("kubectl logs %s%s -c %s --previous --tail=50", p.Name, nsFlag(p.Namespace), ct.Spec.Name)},
					Explain:  "CrashLoopBackOff is not an error itself: it is the kubelet waiting (10s, 20s, 40s... up to 5 minutes) before restarting a container that keeps exiting. The exit code of the last run says how it exited.",
					Logs:     c.logExcerpt(p, ct.Spec.Name, ct.Status.State.Terminated == nil),
				})
			}
			return out
		}),
	}
}

func qtyOr(q resource.Quantity, ok bool) string {
	if !ok {
		return "(none set)"
	}
	return formatQty(corev1.ResourceMemory, q)
}

func quoteList(s []string) string {
	if len(s) == 0 {
		return "<image default>"
	}
	q := make([]string, len(s))
	for i, x := range s {
		q[i] = fmt.Sprintf("%q", x)
	}
	return "[" + strings.Join(q, " ") + "]"
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// msgCore strips the runtime's wrapping ("failed to create containerd task: failed to
// create shim task: OCI runtime create failed: runc create failed: ...") to the last part.
func msgCore(msg string) string {
	msg = strings.TrimSpace(msg)
	if i := strings.LastIndex(msg, "exec: "); i >= 0 {
		return strings.TrimSuffix(strings.TrimSpace(msg[i:]), ": unknown")
	}
	parts := strings.Split(msg, ": ")
	if len(parts) > 2 {
		return strings.Join(parts[len(parts)-2:], ": ")
	}
	return msg
}
