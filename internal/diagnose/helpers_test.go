package diagnose_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/EsmeAbha/kubectl-why/internal/cluster"
	"github.com/EsmeAbha/kubectl-why/internal/diagnose"
)

// now is the fixed clock every fixture is written against.
var now = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

// logAnnotation lets a fixture pod carry the log its previous container would return,
// because the fake clientset's GetLogs always answers "fake logs".
const logAnnotation = "test.kubectl-why/previous-log"

// loadObjects decodes a multi-document YAML file of Kubernetes objects.
func loadObjects(t *testing.T, name string) []runtime.Object {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(b)))
	var objs []runtime.Object
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}
		obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(doc, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, doc)
		}
		objs = append(objs, obj)
	}
	return objs
}

type fixture struct {
	cs *fake.Clientset
	s  *cluster.Snapshot
	e  *diagnose.Engine
}

// load puts a fixture into client-go's fake clientset and collects a snapshot through the
// same code path the CLI uses.
func load(t *testing.T, name, ns string) *fixture {
	t.Helper()
	cs := fake.NewClientset(loadObjects(t, name)...)
	s, err := cluster.Collect(context.Background(), cs, cluster.Options{Namespace: ns, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	pods := map[string]*corev1.Pod{}
	for i := range s.Pods {
		pods[s.Pods[i].Namespace+"/"+s.Pods[i].Name] = &s.Pods[i]
	}
	s.Logs = func(namespace, pod, container string, previous bool, tail int64) (string, error) {
		if p := pods[namespace+"/"+pod]; p != nil {
			return p.Annotations[logAnnotation], nil
		}
		return "", nil
	}
	return &fixture{cs: cs, s: s, e: diagnose.New(s, diagnose.Options{Logs: true, LogLines: 20})}
}

func (f *fixture) pod(t *testing.T, name string) []diagnose.Finding {
	t.Helper()
	for i := range f.s.Pods {
		if f.s.Pods[i].Name == name {
			return f.e.Pod(&f.s.Pods[i])
		}
	}
	t.Fatalf("no pod %s in fixture", name)
	return nil
}

func (f *fixture) deploy(t *testing.T, name string) []diagnose.Finding {
	t.Helper()
	for i := range f.s.Deployments {
		if f.s.Deployments[i].Name == name {
			return f.e.Deployment(&f.s.Deployments[i])
		}
	}
	t.Fatalf("no deployment %s in fixture", name)
	return nil
}

func (f *fixture) svc(t *testing.T, name string) []diagnose.Finding {
	t.Helper()
	for i := range f.s.Services {
		if f.s.Services[i].Name == name {
			return f.e.Service(&f.s.Services[i])
		}
	}
	t.Fatalf("no service %s in fixture", name)
	return nil
}

func (f *fixture) pvc(t *testing.T, name string) []diagnose.Finding {
	t.Helper()
	for i := range f.s.PVCs {
		if f.s.PVCs[i].Name == name {
			return f.e.PVC(&f.s.PVCs[i])
		}
	}
	t.Fatalf("no pvc %s in fixture", name)
	return nil
}

func (f *fixture) node(t *testing.T, name string) []diagnose.Finding {
	t.Helper()
	for i := range f.s.Nodes {
		if f.s.Nodes[i].Name == name {
			return f.e.Node(&f.s.Nodes[i])
		}
	}
	t.Fatalf("no node %s in fixture", name)
	return nil
}

// must returns the finding for rule, failing the test (and printing what was found) if
// it is missing.
func must(t *testing.T, fs []diagnose.Finding, rule string) diagnose.Finding {
	t.Helper()
	for _, f := range fs {
		if f.Rule == rule {
			if f.Summary == "" || f.Cause == "" || len(f.Evidence) == 0 || len(f.Fix) == 0 || len(f.Verify) == 0 {
				t.Errorf("%s: finding is incomplete (every finding needs summary, cause, evidence, fix and verify): %+v", rule, f)
			}
			return f
		}
	}
	t.Fatalf("expected rule %s, got:\n%s", rule, dump(fs))
	return diagnose.Finding{}
}

func mustNot(t *testing.T, fs []diagnose.Finding, rule string) {
	t.Helper()
	for _, f := range fs {
		if f.Rule == rule {
			t.Fatalf("did not expect rule %s:\n%s", rule, dump(fs))
		}
	}
}

func dump(fs []diagnose.Finding) string {
	var b strings.Builder
	for _, f := range fs {
		b.WriteString("  " + f.Rule + " [" + string(f.Severity) + "] " + f.Summary + "\n")
		for _, e := range f.Evidence {
			b.WriteString("      - " + e + "\n")
		}
	}
	if b.Len() == 0 {
		return "  (no findings)\n"
	}
	return b.String()
}

// has fails unless some evidence line (or the summary/cause) contains every substring.
func has(t *testing.T, f diagnose.Finding, subs ...string) {
	t.Helper()
	all := f.Summary + "\n" + f.Cause + "\n" + strings.Join(f.Evidence, "\n") + "\n" + strings.Join(f.Fix, "\n") + "\n" + strings.Join(f.Verify, "\n")
	for _, s := range subs {
		if !strings.Contains(all, s) {
			t.Errorf("%s: expected %q in finding:\n%s", f.Rule, s, all)
		}
	}
}

// readOnlyActions fails if the clientset saw any verb other than list or get.
func readOnlyActions(t *testing.T, cs *fake.Clientset) {
	t.Helper()
	for _, a := range cs.Actions() {
		switch a.GetVerb() {
		case "list", "get", "watch":
		default:
			t.Errorf("kubectl-why issued a %q on %s: it must never mutate the cluster", a.GetVerb(), a.GetResource().Resource)
		}
	}
}
