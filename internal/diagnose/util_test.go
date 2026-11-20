package diagnose

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTolerates(t *testing.T) {
	taint := corev1.Taint{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}
	cases := []struct {
		name string
		tol  corev1.Toleration
		want bool
	}{
		{"equal match", corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "gpu", Effect: corev1.TaintEffectNoSchedule}, true},
		{"default operator is Equal", corev1.Toleration{Key: "dedicated", Value: "gpu"}, true},
		{"wrong value", corev1.Toleration{Key: "dedicated", Value: "cpu"}, false},
		{"exists any value", corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpExists}, true},
		{"wrong effect", corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute}, false},
		{"empty key + Exists tolerates everything", corev1.Toleration{Operator: corev1.TolerationOpExists}, true},
		{"empty key + Equal tolerates nothing", corev1.Toleration{Value: "gpu"}, false},
	}
	for _, c := range cases {
		if got := tolerates([]corev1.Toleration{c.tol}, taint); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestMatchNodeSelectorTerms(t *testing.T) {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{"zone": "a", "gen": "5"}}}
	term := func(rs ...corev1.NodeSelectorRequirement) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: rs}
	}
	req := func(k string, op corev1.NodeSelectorOperator, v ...string) corev1.NodeSelectorRequirement {
		return corev1.NodeSelectorRequirement{Key: k, Operator: op, Values: v}
	}
	cases := []struct {
		name  string
		terms []corev1.NodeSelectorTerm
		want  bool
	}{
		{"In", []corev1.NodeSelectorTerm{term(req("zone", corev1.NodeSelectorOpIn, "a", "b"))}, true},
		{"NotIn", []corev1.NodeSelectorTerm{term(req("zone", corev1.NodeSelectorOpNotIn, "a"))}, false},
		{"NotIn on missing label matches", []corev1.NodeSelectorTerm{term(req("disk", corev1.NodeSelectorOpNotIn, "ssd"))}, true},
		{"Gt", []corev1.NodeSelectorTerm{term(req("gen", corev1.NodeSelectorOpGt, "4"))}, true},
		{"Lt", []corev1.NodeSelectorTerm{term(req("gen", corev1.NodeSelectorOpLt, "4"))}, false},
		{"AND inside a term", []corev1.NodeSelectorTerm{term(req("zone", corev1.NodeSelectorOpIn, "a"), req("disk", corev1.NodeSelectorOpExists))}, false},
		{"OR across terms", []corev1.NodeSelectorTerm{term(req("zone", corev1.NodeSelectorOpIn, "z")), term(req("gen", corev1.NodeSelectorOpExists))}, true},
		{"empty term matches nothing", []corev1.NodeSelectorTerm{{}}, false},
		{"matchFields name", []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{req("metadata.name", corev1.NodeSelectorOpIn, "n1")}}}, true},
	}
	for _, c := range cases {
		if got := matchNodeSelectorTerms(c.terms, n); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestPodRequests(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	res := func(cpu, mem string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)}}
	}
	p := &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{
			{Name: "migrate", Resources: res("2", "1Gi")},                           // big init: max(2, sum) wins for cpu
			{Name: "proxy", Resources: res("100m", "64Mi"), RestartPolicy: &always}, // sidecar: added to the sum
		},
		Containers: []corev1.Container{
			{Name: "app", Resources: res("500m", "512Mi")},
			{Name: "limit-only", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")}}},
		},
		Overhead: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m")},
	}}
	got := podRequests(p)
	cpu, mem := got[corev1.ResourceCPU], got[corev1.ResourceMemory]
	// cpu: max(sum=0.5+0.1=0.6, init 2) + 0.01 overhead = 2.01
	if cpu.MilliValue() != 2010 {
		t.Errorf("cpu = %s, want 2010m", cpu.String())
	}
	// memory: sum = 512+256+64 = 832Mi vs init 1Gi -> 1Gi
	if mem.Value() != 1<<30 {
		t.Errorf("memory = %s, want 1Gi", mem.String())
	}
}

func TestExitMeanings(t *testing.T) {
	for code, want := range map[int32]string{0: "successfully", 1: "application error", 127: "not found", 137: "SIGKILL", 139: "SIGSEGV", 143: "SIGTERM", 135: "signal 7"} {
		if got := exitMeaning(code); !strings.Contains(got, want) {
			t.Errorf("exit %d: %q does not mention %q", code, got, want)
		}
	}
}

func TestClassifyPull(t *testing.T) {
	for msg, want := range map[string]string{
		`docker.io/library/nginx:9.9: not found`:                                           "not-found",
		`failed to authorize: failed to fetch oauth token: 401 Unauthorized`:               "auth",
		`pull access denied, repository does not exist or may require authorization`:       "denied-or-missing",
		`dial tcp: lookup r.example on 10.96.0.10:53: no such host`:                        "unreachable",
		`toomanyrequests: You have reached your unauthenticated pull rate limit`:           "rate-limited",
		`tls: failed to verify certificate: x509: certificate signed by unknown authority`: "tls",
		`no match for platform in manifest: not found`:                                     "platform",
		`something nobody has seen before`:                                                 "unknown",
	} {
		// "no match for platform ... not found" must be platform, not a missing tag.
		if got := classifyPull(msg).id; got != want {
			t.Errorf("%q: got %s want %s", msg, got, want)
		}
	}
}

func TestOneLineKeepsTheEnd(t *testing.T) {
	long := "failed to pull and unpack image: " + strings.Repeat("x", 400) + ": no such host"
	got := oneLine(long, 120)
	if len(got) > 120 || !strings.Contains(got, "no such host") {
		t.Errorf("oneLine lost the root cause: %q", got)
	}
}
