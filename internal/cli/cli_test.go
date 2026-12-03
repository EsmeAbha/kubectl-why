package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/EsmeAbha/kubectl-why/internal/render"
)

func fixture(t *testing.T, files ...string) *fake.Clientset {
	t.Helper()
	var objs []runtime.Object
	for _, name := range files {
		b, err := os.ReadFile(filepath.Join("..", "diagnose", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(b)))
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
				t.Fatal(err)
			}
			objs = append(objs, obj)
		}
	}
	return fake.NewClientset(objs...)
}

func run(t *testing.T, cs kubernetes.Interface, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	off := false
	code := Run(context.Background(), args, Env{Stdout: &out, Stderr: &errb, Color: &off,
		NewClient: func(string, string) (kubernetes.Interface, string, error) { return cs, "shop", nil }})
	return code, out.String(), errb.String()
}

func TestPodText(t *testing.T) {
	cs := fixture(t, "crashes.yaml")
	code, out, errs := run(t, cs, "pod/search-indexer-0")
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, errs)
	}
	for _, want := range []string{"pod/search-indexer-0  namespace shop", "✗ error", "OOMKilled", "[crash-oomkilled]", "Evidence", "Fix", "Verify", "$ kubectl get pod search-indexer-0 -n shop"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("colour codes with colour off")
	}
}

func TestJSONAndExitCode(t *testing.T) {
	cs := fixture(t, "services.yaml")
	code, out, _ := run(t, cs, "svc", "frontend", "-o", "json", "--exit-code")
	if code != ExitProblems {
		t.Errorf("--exit-code with an error finding: exit %d, want %d", code, ExitProblems)
	}
	var res render.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if res.Healthy || len(res.Findings) == 0 || res.Findings[0].Rule != "svc-selector-no-match" {
		t.Errorf("unexpected result: %+v", res)
	}
	if code, _, _ := run(t, cs, "svc/web-ok", "--exit-code"); code != ExitOK {
		t.Errorf("healthy service with --exit-code: exit %d", code)
	}
}

func TestScanAndErrors(t *testing.T) {
	cs := fixture(t, "services.yaml", "crashes.yaml")
	code, out, _ := run(t, cs, "-A")
	if code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"NAMESPACE", "svc/frontend", "pod/checkout-6b7d9c-4tq8z", "CrashLoopBackOff", "objects in all namespaces have problems"} {
		if !strings.Contains(out, want) {
			t.Errorf("scan missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "web-ok") || strings.Contains(out, "cart-5d6f-healthy") {
		t.Errorf("healthy objects listed in scan:\n%s", out)
	}
	if code, _, e := run(t, cs, "pod/nope"); code != ExitFailure || !strings.Contains(e, `pod "nope" not found in namespace shop`) {
		t.Errorf("missing pod: exit %d, %q", code, e)
	}
	if code, _, e := run(t, cs, "configmap/x"); code != ExitFailure || !strings.Contains(e, "unsupported kind") {
		t.Errorf("bad kind: exit %d, %q", code, e)
	}
	if code, out, _ := run(t, cs, "rules"); code != ExitOK || !strings.Contains(out, "44 rules.") {
		t.Errorf("rules: exit %d\n%s", code, out)
	}
	for _, a := range cs.Actions() {
		if v := a.GetVerb(); v != "list" && v != "get" {
			t.Errorf("CLI issued %s on %s", v, a.GetResource().Resource)
		}
	}
}
