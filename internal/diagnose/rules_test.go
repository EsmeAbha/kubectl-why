package diagnose_test

import (
	"strings"
	"testing"

	"github.com/EsmeAbha/kubectl-why/internal/diagnose"
)

func TestSchedulingInsufficientResources(t *testing.T) {
	f := load(t, "scheduling.yaml", "shop")
	fs := f.pod(t, "api-7d9f8b6c5-x2kqp")
	got := must(t, fs, "sched-insufficient-resources")
	if got.Severity != diagnose.Error {
		t.Errorf("severity = %s", got.Severity)
	}
	// Requests are summed over both containers (6 + 0.1 CPU); worker-1 also hosts a 3-CPU pod.
	has(t, got, "cpu=6100m", "insufficient cpu on 3/3 nodes",
		"node worker-1: cpu: needs 6100m, 920m free of 3920m allocatable (short by 5180m)",
		"node worker-2: cpu: needs 6100m, 3920m free of 3920m allocatable (short by 2180m)",
		"larger than any single node's total allocatable",
		"3 Insufficient cpu", // the scheduler's own message is quoted
		"event Warning FailedScheduling")
	mustNot(t, fs, "sched-unschedulable")
}

func TestSchedulingSelectorAndAffinity(t *testing.T) {
	f := load(t, "scheduling.yaml", "shop")
	sel := must(t, f.pod(t, "ssd-cache-0"), "sched-node-selector-mismatch")
	has(t, sel, "disktype=ssd matches 0 of 3 nodes", "node worker-1: disktype=ssd (node has hdd)", "kubectl get nodes -L disktype")

	aff := must(t, f.pod(t, "zonal-db-0"), "sched-node-affinity-mismatch")
	has(t, aff, "topology.kubernetes.io/zone In [eu-west-1d]", "kubectl get nodes -L topology.kubernetes.io/zone")
}

func TestSchedulingFittingPodHasNoFindings(t *testing.T) {
	f := load(t, "scheduling.yaml", "shop")
	if fs := f.pod(t, "small-job-abc12"); len(fs) != 0 {
		t.Fatalf("a pod that fits must have no findings (it is just not scheduled yet):\n%s", dump(fs))
	}
}

func TestSchedulingTaints(t *testing.T) {
	f := load(t, "taints-topology.yaml", "default")
	got := must(t, f.pod(t, "web-5c8d7-abcde"), "sched-taint-untolerated")
	has(t, got, "nvidia.com/gpu=true:NoSchedule", "2/2 nodes", `key: "nvidia.com/gpu"`, "kubectl taint nodes <node> nvidia.com/gpu:NoSchedule-")
	// PreferNoSchedule is a preference, not a filter.
	if strings.Contains(strings.Join(got.Evidence, "\n"), "team=ml") {
		t.Errorf("PreferNoSchedule taints must not be reported as blocking: %v", got.Evidence)
	}
	if fs := f.pod(t, "trainer-0"); len(fs) != 0 {
		t.Fatalf("pod with an Exists toleration fits:\n%s", dump(fs))
	}
}

func TestSchedulingTopologySpread(t *testing.T) {
	f := load(t, "topology.yaml", "prod")
	fs := f.pod(t, "web-5")
	topo := must(t, fs, "sched-topology-spread")
	has(t, topo, "zone-a=2, zone-b=2, zone-c=0", "domains allowed by skew: zone-c",
		"node node-a: topology.kubernetes.io/zone=zone-a already has 2 matching pods (min 0, maxSkew 1)")
	cord := must(t, fs, "sched-node-cordoned")
	has(t, cord, "node-c")
}

func TestImagePullClassification(t *testing.T) {
	f := load(t, "images.yaml", "shop")
	cases := []struct {
		pod  string
		want []string
	}{
		{"web-bad-tag", []string{"ImagePullBackOff: image tag or repository not found", "nginx:1.99.0: not found", "x4"}},
		{"api-private", []string{"registry authentication failed", "401 Unauthorized", "spec.imagePullSecrets[ghcr-pull]: Secret does not exist", "kubectl create secret docker-registry ghcr-pull"}},
		{"worker-internal", []string{"registry unreachable", "no such host"}},
		{"typo-image", []string{"InvalidImageName: invalid image reference", "invalid reference format"}},
		{"hub-private", []string{"access denied, or the repository does not exist", "spec.imagePullSecrets: none"}},
	}
	for _, c := range cases {
		t.Run(c.pod, func(t *testing.T) {
			got := must(t, f.pod(t, c.pod), "image-pull")
			has(t, got, c.want...)
		})
	}
	// The event about the earlier pod with the same name (other UID) must be ignored.
	got := must(t, f.pod(t, "web-bad-tag"), "image-pull")
	if strings.Contains(strings.Join(got.Evidence, "\n"), "401") {
		t.Errorf("an event for a previous pod with the same name leaked in: %v", got.Evidence)
	}
	readOnlyActions(t, f.cs)
}

func TestCrashLoopWithLogs(t *testing.T) {
	f := load(t, "crashes.yaml", "shop")
	got := must(t, f.pod(t, "checkout-6b7d9c-4tq8z"), "crash-loop")
	has(t, got, `CrashLoopBackOff: container "checkout" application error (code 1)`, "restartCount=9", "exitCode=1 reason=Error, ran for 5s",
		"kubectl logs checkout-6b7d9c-4tq8z -n shop -c checkout --previous --tail=50")
	if got.Logs == nil || len(got.Logs.Lines) != 4 || !got.Logs.Previous {
		t.Fatalf("expected 4 previous log lines, got %+v", got.Logs)
	}
	var hl []string
	for _, l := range got.Logs.Lines {
		if l.Highlight {
			hl = append(hl, l.Text)
		}
	}
	if len(hl) != 2 || !strings.Contains(hl[0], "connection refused") || !strings.Contains(hl[1], "fatal") {
		t.Errorf("highlighted lines = %q", hl)
	}
}

func TestOOMKilled(t *testing.T) {
	f := load(t, "crashes.yaml", "shop")
	fs := f.pod(t, "search-indexer-0")
	got := must(t, fs, "crash-oomkilled")
	has(t, got, "OOMKilled: container \"indexer\" exceeded its memory limit 512Mi (6 restarts)", "memory limit=512Mi request=256Mi", "reached its limit of 512Mi")
	mustNot(t, fs, "crash-loop") // one cause, reported once
}

func TestBadCommand(t *testing.T) {
	f := load(t, "crashes.yaml", "shop")
	fs := f.pod(t, "web-py-5f6d-k2m9x")
	got := must(t, fs, "crash-bad-command")
	has(t, got, `exec: "gunicorn": executable file not found in $PATH`, `command: ["gunicorn"]`, "not on the image's PATH")
	mustNot(t, fs, "crash-loop")
}

func TestExitZeroLoop(t *testing.T) {
	f := load(t, "crashes.yaml", "shop")
	got := must(t, f.pod(t, "migrate-7c4b-zz9qq"), "crash-loop")
	has(t, got, "exited successfully (code 0)", "restartPolicy is Always", "Job/CronJob")
}

func TestRecoveredPodIsHealthy(t *testing.T) {
	f := load(t, "crashes.yaml", "shop")
	if fs := f.pod(t, "cart-5d6f-healthy"); len(fs) != 0 {
		t.Fatalf("a ready pod with an old restart must be clean:\n%s", dump(fs))
	}
}

func TestProbes(t *testing.T) {
	f := load(t, "probes.yaml", "shop")
	r := must(t, f.pod(t, "api-readiness"), "probe-readiness-failing")
	has(t, r, "http-get http://<pod-ip>:http/ready", "period=5s", "statuscode: 503", "x340", "non-2xx/3xx")

	fs := f.pod(t, "ledger-liveness")
	l := must(t, fs, "probe-liveness-failing")
	has(t, l, "connection refused", "failed liveness probe, will be restarted", "hint: the probe uses port 8080 but the container declares 9000")
	mustNot(t, fs, "crash-loop") // the liveness kill is the cause, not an app crash

	p := must(t, f.pod(t, "grpc-gw"), "probe-port-undeclared")
	has(t, p, `port name "metrics"`, "declared ports: grpc=9090")
}

func TestConfigReferences(t *testing.T) {
	f := load(t, "config.yaml", "shop")
	fs := f.pod(t, "payments-84d5f-7xk2p")
	has(t, must(t, fs, "config-secret-key-missing"), `Secret "payments-db" has no key "url"`, "has keys: password, username", "env DB_URL")
	has(t, must(t, fs, "config-secret-missing"), `Secret "stripe-api-key" does not exist`)
	has(t, must(t, fs, "config-configmap-key-missing"), `ConfigMap "payments-config" has no key "TIMEOUT_MS"`, "STRIPE_API_BASE")
	cm := must(t, fs, "config-configmap-missing")
	has(t, cm, `ConfigMap "feature-flags" does not exist`, "not in namespace shop", "FailedMount")
	for _, x := range fs {
		if x.Severity != diagnose.Error {
			t.Errorf("%s: a pod blocked on config must be an error, got %s", x.Rule, x.Severity)
		}
		if strings.Contains(x.Summary, "SENTRY_DSN") {
			t.Errorf("optional references must not be reported: %s", x.Summary)
		}
		// Secret values must never appear in output, only key names.
		for _, e := range x.Evidence {
			if strings.Contains(e, "czNjcjN0") || strings.Contains(e, "s3cr3t") {
				t.Errorf("secret value leaked: %s", e)
			}
		}
	}
	running := must(t, f.pod(t, "notifier-0"), "config-configmap-missing")
	if running.Severity != diagnose.Warning || !strings.Contains(running.Cause, "next time it restarts") {
		t.Errorf("running pod with a deleted ConfigMap should be a warning: %+v", running)
	}
	has(t, must(t, f.pod(t, "hardened-1"), "config-create-container-error"), "runAsNonRoot", "runAsUser")
	readOnlyActions(t, f.cs)
}

func TestDeploymentRollout(t *testing.T) {
	f := load(t, "deploy.yaml", "shop")
	fs := f.deploy(t, "api")
	pd := must(t, fs, "rollout-progress-deadline")
	has(t, pd, "ProgressDeadlineExceeded", `ReplicaSet "api-6f9c8d7b5" has timed out progressing`, "desired=3 updated=3",
		"pod/api-6f9c8d7b5-aaaaa: ErrImagePull: image tag or repository not found", "kubectl rollout undo deploy/api -n shop")
	img := must(t, fs, "image-pull")
	if len(img.AlsoAffects) != 1 || img.AlsoAffects[0] != "pod/api-6f9c8d7b5-bbbbb" {
		t.Errorf("identical pod findings should be grouped: alsoAffects=%v", img.AlsoAffects)
	}
	if img.Object.Name == "api-5b8d6c4f9-zzzzz" {
		t.Errorf("old-revision pod must not be blamed")
	}
	pdb := must(t, fs, "rollout-pdb-blocks-eviction")
	has(t, pdb, "minAvailable 3 >= replicas 3", "drains will hang")
	mustNot(t, fs, "rollout-unavailable") // covered by the progress deadline finding

	rep := f.deploy(t, "reports")
	has(t, must(t, rep, "rollout-replica-failure"), "exceeded quota: compute", "Raise the quota")
	has(t, must(t, rep, "rollout-quota-exceeded"), "requests.cpu used 8 of 8 hard; one more pod needs 500m", "2 replica(s) missing")
	has(t, must(t, rep, "rollout-unavailable"), "0 of 2 replicas available")

	has(t, must(t, f.deploy(t, "frozen"), "rollout-paused"), "kubectl rollout resume deploy/frozen -n shop")
}

func TestServices(t *testing.T) {
	f := load(t, "services.yaml", "shop")
	has(t, must(t, f.svc(t, "frontend"), "svc-selector-no-match"), "app=webapp,tier=frontend",
		"closest: pod/web-7d9f-abcde has app=web (selector wants webapp)")
	has(t, must(t, f.svc(t, "web"), "svc-target-port-mismatch"), `named targetPort "http"`, "pod/web-7d9f-abcde declares ports web=80")
	alt := must(t, f.svc(t, "web-alt"), "svc-target-port-mismatch")
	if alt.Severity != diagnose.Warning {
		t.Errorf("numeric targetPort mismatch is a hint (warning), got %s", alt.Severity)
	}
	if fs := f.svc(t, "web-ok"); len(fs) != 0 {
		t.Fatalf("correct service must be clean:\n%s", dump(fs))
	}
	has(t, must(t, f.svc(t, "orders"), "svc-no-ready-pods"), "1 pod(s) match the selector, 0 ready", "1 endpoint(s), 0 ready",
		"pod/orders-0: Not ready: readiness probe failing")
	must(t, f.svc(t, "legacy-db"), "svc-no-selector-no-endpoints")
}

func TestStorage(t *testing.T) {
	f := load(t, "storage.yaml", "db")
	has(t, must(t, f.pvc(t, "data-postgres-0"), "pvc-storageclass-missing"), `StorageClass "fast-ssd" does not exist`, "premium-immediate, standard-rwo")
	must(t, f.pvc(t, "uploads"), "pvc-no-default-storageclass")
	has(t, must(t, f.pvc(t, "archive"), "pvc-provisioning-failed"), "maximum is 16384 GiB")
	w := must(t, f.pvc(t, "cache"), "pvc-waiting-for-consumer")
	if w.Severity != diagnose.Info {
		t.Errorf("WaitForFirstConsumer without a consumer is informational, got %s", w.Severity)
	}
	has(t, must(t, f.pod(t, "postgres-0"), "pod-pvc-unbound"), "pvc/data-postgres-0: Pending: StorageClass \"fast-ssd\" does not exist", "unbound immediate PersistentVolumeClaims")
	has(t, must(t, f.pod(t, "redis-0"), "pod-pvc-missing"), `"redis-data-redis-0" does not exist`)
}

func TestNodes(t *testing.T) {
	f := load(t, "nodes.yaml", "")
	gone := must(t, f.node(t, "ip-10-0-3-17.eu-west-1.compute.internal"), "node-not-ready")
	has(t, gone, "NotReady (Unknown): NodeStatusUnknown", "lastHeartbeat 19m ago", "node.kubernetes.io/unreachable:NoExecute", "1 non-terminal pod(s)")
	has(t, must(t, f.node(t, "worker-cni"), "node-not-ready"), "cni plugin not initialized", "CNI")
	mem := must(t, f.node(t, "worker-mem"), "node-pressure")
	has(t, mem, "MemoryPressure: kubelet has insufficient memory available")
	must(t, f.node(t, "worker-drain"), "node-cordoned")
	has(t, must(t, f.pod(t, "evicted-abc"), "pod-evicted"), "low on resource: memory")
	has(t, must(t, f.pod(t, "stuck-0"), "pod-stuck-terminating"), "is NotReady", "--grace-period=0 --force")
}

func TestHealthyClusterHasNoFindings(t *testing.T) {
	f := load(t, "healthy.yaml", "app")
	if r := f.e.Scan(); len(r) != 0 {
		var b strings.Builder
		for _, x := range r {
			b.WriteString(x.Object.Short() + ":\n" + dump(x.Findings))
		}
		t.Fatalf("healthy fixture produced findings:\n%s", b.String())
	}
	readOnlyActions(t, f.cs)
}

func TestEdgeCases(t *testing.T) {
	f := load(t, "edge-cases.yaml", "data")
	has(t, must(t, f.pod(t, "zk-1"), "sched-unschedulable"), "didn't match pod anti-affinity rules", "does not recompute")
	has(t, must(t, f.pvc(t, "shared"), "pvc-no-matching-pv"), "PV nfs-small: capacity 5Gi")
	has(t, must(t, f.pvc(t, "old-data"), "pvc-lost"), "pvc-0d1e2f")
	fs := f.pod(t, "jvm-app-0")
	has(t, must(t, fs, "probe-startup-failing"), "about 30s", "context deadline exceeded", "timeoutSeconds")
	mustNot(t, fs, "crash-loop")
	has(t, must(t, f.pod(t, "net-broken"), "pod-sandbox-or-mount-stuck"), "failed to assign an IP address")
}

func TestNoNodes(t *testing.T) {
	f := load(t, "edge-cases.yaml", "data")
	f.s.Nodes = nil
	e := diagnose.New(f.s, diagnose.Options{})
	for i := range f.s.Pods {
		if f.s.Pods[i].Name == "zk-1" {
			has(t, must(t, e.Pod(&f.s.Pods[i]), "sched-unschedulable"), "the cluster has no nodes")
		}
	}
}

// Every rule must be covered by at least one test above, and have a unique id.
func TestEveryRuleIsExercised(t *testing.T) {
	seen := map[string]bool{}
	for _, file := range []struct{ name, ns string }{
		{"scheduling.yaml", "shop"}, {"taints-topology.yaml", "default"}, {"topology.yaml", "prod"},
		{"images.yaml", "shop"}, {"crashes.yaml", "shop"}, {"probes.yaml", "shop"}, {"config.yaml", "shop"},
		{"deploy.yaml", "shop"}, {"services.yaml", "shop"}, {"storage.yaml", "db"}, {"nodes.yaml", ""},
		{"edge-cases.yaml", ""},
	} {
		f := load(t, file.name, file.ns)
		all := diagnose.New(f.s, diagnose.Options{})
		for _, r := range all.Scan() {
			for _, x := range r.Findings {
				seen[x.Rule] = true
			}
		}
		for i := range f.s.PVCs {
			for _, x := range all.PVC(&f.s.PVCs[i]) {
				seen[x.Rule] = true // info findings are not in scans
			}
		}
	}
	ids := map[string]bool{}
	for _, r := range diagnose.Rules() {
		if ids[r.ID] {
			t.Errorf("duplicate rule id %s", r.ID)
		}
		ids[r.ID] = true
		if !seen[r.ID] {
			t.Errorf("rule %s is not triggered by any fixture", r.ID)
		}
	}
}
