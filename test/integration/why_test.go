package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

type finding struct {
	Rule        string   `json:"rule"`
	Severity    string   `json:"severity"`
	Summary     string   `json:"summary"`
	Cause       string   `json:"cause"`
	Evidence    []string `json:"evidence"`
	Fix         []string `json:"fix"`
	Verify      []string `json:"verify"`
	AlsoAffects []string `json:"alsoAffects"`
	Object      struct {
		Kind, Namespace, Name string
	} `json:"object"`
}

type result struct {
	Healthy  bool      `json:"healthy"`
	Findings []finding `json:"findings"`
	Warnings []string  `json:"warnings"`
}

func diagnose(t *testing.T, target, namespace string) result {
	t.Helper()
	args := []string{target, "-o", "json"}
	if namespace != "" {
		args = append(args, "-n", namespace)
	}
	out, errs, code := why(t, args...)
	if code != 0 {
		t.Fatalf("kubectl why %s: exit %d: %s", target, code, errs)
	}
	var r result
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if len(r.Warnings) > 0 {
		t.Errorf("the read-only role should be enough for every check, got warnings: %v", r.Warnings)
	}
	return r
}

func find(t *testing.T, r result, rule string) finding {
	t.Helper()
	for _, f := range r.Findings {
		if f.Rule == rule {
			if f.Summary == "" || len(f.Evidence) == 0 || len(f.Fix) == 0 || len(f.Verify) == 0 {
				t.Errorf("%s: incomplete finding %+v", rule, f)
			}
			return f
		}
	}
	var got []string
	for _, f := range r.Findings {
		got = append(got, f.Rule+": "+f.Summary)
	}
	t.Fatalf("expected %s, got:\n  %s", rule, strings.Join(got, "\n  "))
	return finding{}
}

func contains(t *testing.T, f finding, subs ...string) {
	t.Helper()
	all := f.Summary + "\n" + f.Cause + "\n" + strings.Join(f.Evidence, "\n") + "\n" + strings.Join(f.Fix, "\n")
	for _, s := range subs {
		if !strings.Contains(all, s) {
			t.Errorf("%s: missing %q in:\n%s", f.Rule, s, all)
		}
	}
}

// Problems the API server really produced: unschedulable pods, missing ConfigMaps, a
// Secret without the key, a PVC with no StorageClass, a selector that matches nothing.
// Nothing here is written into status by the test.
func TestRealAPIServerProblems(t *testing.T) {
	requireEnvtest(t)
	cases := []struct {
		target, ns, rule string
		want             []string
	}{
		{"pod/too-big", "", "sched-insufficient-resources", []string{"node node-a: cpu: needs 8, 2 free of 2 allocatable (short by 6)", "larger than any single node's total allocatable"}},
		// node-c's not-ready taint was added by the API server's own admission plugin.
		{"pod/too-big", "", "sched-taint-untolerated", []string{"node node-c: untolerated taint node.kubernetes.io/not-ready:NoSchedule", "Fix the node"}},
		{"pod/needs-ssd", "", "sched-node-selector-mismatch", []string{"disktype=ssd (node has hdd)"}},
		{"pod/bad-affinity", "", "sched-node-affinity-mismatch", []string{"topology.kubernetes.io/zone In [mars-1a]"}},
		{"pod/db-0", "", "sched-taint-untolerated", []string{"node node-b: untolerated taint dedicated=db:NoSchedule"}},
		{"pod/payments", "", "config-configmap-missing", []string{`ConfigMap "payments-config" does not exist`}},
		{"pod/payments", "", "config-secret-key-missing", []string{`Secret "db-creds" has no key "url"`, "has keys: password"}},
		{"pod/postgres-0", "", "pod-pvc-unbound", []string{`StorageClass "fast-ssd" does not exist`}},
		{"pvc/data-postgres-0", "", "pvc-storageclass-missing", []string{"StorageClasses in the cluster: none"}},
		{"svc/frontend", "", "svc-selector-no-match", []string{"selector app=webapp matches no pods", "closest: pod/web-1 has app=web (selector wants webapp)"}},
		{"svc/web-metrics", "", "svc-target-port-mismatch", []string{`named targetPort "metrics"`, "pod/web-1 declares ports http=8080"}},
		{"deploy/api", "", "rollout-pdb-blocks-eviction", []string{"minAvailable 2 >= replicas 2"}},
		{"deploy/reports", quotaNS, "rollout-quota-exceeded", []string{"requests.cpu used 1 of 1 hard; one more pod needs 500m"}},
	}
	for _, c := range cases {
		t.Run(c.target+"/"+c.rule, func(t *testing.T) {
			contains(t, find(t, diagnose(t, c.target, c.ns), c.rule), c.want...)
		})
	}
	// The secret's value never appears, only its key names.
	out, _, _ := why(t, "pod/payments", "-o", "json")
	if strings.Contains(out, "not-a-real-password") {
		t.Errorf("secret value leaked into output")
	}
}

// Kubelet- and controller-side states, written through the status subresource in the
// shape kubelets and controllers write them (envtest has neither).
func TestStatusSubresourceProblems(t *testing.T) {
	requireEnvtest(t)
	cases := []struct {
		target, rule string
		want         []string
	}{
		{"pod/checkout", "crash-loop", []string{"application error (code 1)", "restartCount=6"}},
		{"pod/indexer", "crash-oomkilled", []string{"exceeded its memory limit 512Mi", "memory limit=512Mi request=256Mi"}},
		{"pod/puller", "image-pull", []string{"image tag or repository not found", "docker.io/library/nginx:1.99.0: not found"}},
		{"pod/api-ready", "probe-readiness-failing", []string{"statuscode: 503", "http-get http://<pod-ip>:http/ready"}},
		{"node/node-c", "node-not-ready", []string{"cni plugin not initialized"}},
		{"deploy/api", "rollout-progress-deadline", []string{"ProgressDeadlineExceeded", "pod/api-7c5d9f8b6-aaaaa: ErrImagePull"}},
	}
	for _, c := range cases {
		t.Run(c.target+"/"+c.rule, func(t *testing.T) {
			contains(t, find(t, diagnose(t, c.target, ""), c.rule), c.want...)
		})
	}
	api := diagnose(t, "deploy/api", "")
	pull := find(t, api, "image-pull")
	if len(pull.AlsoAffects) != 1 {
		t.Errorf("both rollout pods have the same pull error and should be grouped: %v", pull.AlsoAffects)
	}
	// The ReplicaFailure message is the real one the API server's quota admission returned.
	rf := find(t, diagnose(t, "deploy/reports", quotaNS), "rollout-replica-failure")
	if !strings.Contains(realQuotaError, "exceeded quota") || !strings.Contains(strings.Join(rf.Evidence, " "), "exceeded quota: compute") {
		t.Errorf("quota message: real=%q evidence=%v", realQuotaError, rf.Evidence)
	}
}

func TestHealthyObjectsAreClean(t *testing.T) {
	requireEnvtest(t)
	for _, target := range []string{"svc/web-ok", "pod/web-1", "node/node-a"} {
		if r := diagnose(t, target, ""); !r.Healthy || len(r.Findings) != 0 {
			t.Errorf("%s should be healthy, got %+v", target, r.Findings)
		}
	}
}

func TestScanAllNamespacesAndText(t *testing.T) {
	requireEnvtest(t)
	start := time.Now()
	out, errs, code := why(t, "-A", "-o", "json")
	elapsed := time.Since(start)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	var scan struct {
		Objects  int `json:"objectsChecked"`
		Problems []struct {
			Object struct{ Kind, Namespace, Name string } `json:"object"`
		} `json:"problems"`
	}
	if err := json.Unmarshal([]byte(out), &scan); err != nil {
		t.Fatal(err)
	}
	flagged := map[string]bool{}
	for _, p := range scan.Problems {
		flagged[p.Object.Kind+"/"+p.Object.Name] = true
	}
	for _, want := range []string{"Pod/too-big", "Pod/payments", "Pod/checkout", "Service/frontend", "PersistentVolumeClaim/data-postgres-0", "Node/node-c", "Deployment/api", "Deployment/reports"} {
		if !flagged[want] {
			t.Errorf("scan missed %s", want)
		}
	}
	for _, healthy := range []string{"Pod/web-1", "Service/web-ok", "Node/node-a"} {
		if flagged[healthy] {
			t.Errorf("scan flagged healthy %s", healthy)
		}
	}
	t.Logf("scan: %d objects, %d with problems, %s (one list call per kind)", scan.Objects, len(scan.Problems), elapsed.Round(time.Millisecond))

	text, _, _ := why(t, "pod/too-big")
	for _, want := range []string{"pod/too-big  namespace why-e2e", "✗ error", "Evidence", "Fix", "Verify", "$ kubectl get events -n why-e2e"} {
		if !strings.Contains(text, want) {
			t.Errorf("text output missing %q:\n%s", want, text)
		}
	}
	if _, errs, code := why(t, "pod/nope"); code != 1 || !strings.Contains(errs, `pod "nope" not found in namespace why-e2e`) {
		t.Errorf("missing pod: exit %d %q", code, errs)
	}
	if _, _, code := why(t, "svc/frontend", "--exit-code"); code != 3 {
		t.Errorf("--exit-code on an error finding: exit %d, want 3", code)
	}
}

// The MCP server, spoken to over the real binary's stdin/stdout like an agent does.
func TestMCPOverStdio(t *testing.T) {
	requireEnvtest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "mcp", "--kubeconfig", readerKC)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()
	r := bufio.NewReader(stdout)
	id := 0
	call := func(method string, params any) map[string]any {
		t.Helper()
		id++
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if _, err := stdin.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
		line, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			t.Fatal(err)
		}
		var resp map[string]any
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("stdout must carry only JSON-RPC, got %q", line)
		}
		return resp
	}

	init := call("initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "envtest", "version": "1"}})
	if init["result"].(map[string]any)["protocolVersion"] != "2025-11-25" {
		t.Errorf("initialize: %v", init)
	}
	_, _ = stdin.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"))

	res := call("tools/call", map[string]any{"name": "diagnose", "arguments": map[string]any{"target": "pod/too-big"}})["result"].(map[string]any)
	sc := res["structuredContent"].(map[string]any)
	first := sc["findings"].([]any)[0].(map[string]any)
	if res["isError"] != false || first["rule"] != "sched-insufficient-resources" {
		t.Errorf("diagnose over MCP: %v", res)
	}
	res = call("tools/call", map[string]any{"name": "scan", "arguments": map[string]any{"allNamespaces": true}})["result"].(map[string]any)
	if n := len(res["structuredContent"].(map[string]any)["problems"].([]any)); n < 8 {
		t.Errorf("scan over MCP found %d problems, want >= 8", n)
	}
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28"}
	d := call("server/discover", map[string]any{"_meta": meta})["result"].(map[string]any)
	if d["resultType"] != "complete" {
		t.Errorf("discover: %v", d)
	}
}

// The read-only role really is read-only: the reader cannot write, which proves the
// API server enforces RBAC in this suite.
func TestReaderCannotWrite(t *testing.T) {
	requireEnvtest(t)
	cfg, err := clientcmd.BuildConfigFromFlags("", readerKC)
	if err != nil {
		t.Fatal(err)
	}
	reader := kubernetes.NewForConfigOrDie(cfg)
	_, err = reader.CoreV1().ConfigMaps(ns).Create(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, metav1.CreateOptions{})
	if !apierrors.IsForbidden(err) {
		t.Fatalf("the read-only user could write (err=%v): RBAC is not being enforced", err)
	}
}
