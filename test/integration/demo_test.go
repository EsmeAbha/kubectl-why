package integration

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestWriteDemo regenerates docs/demo/*.txt, the before/after shown in the README, from
// the envtest scenarios: real `kubectl describe` output next to real `kubectl why` output.
// It only runs when asked:
//
//	KUBECTL_WHY_DEMO=1 KUBECTL=/path/to/kubectl go test ./test/integration -run TestWriteDemo
func TestWriteDemo(t *testing.T) {
	requireEnvtest(t)
	kubectl := os.Getenv("KUBECTL")
	if os.Getenv("KUBECTL_WHY_DEMO") == "" || kubectl == "" {
		t.Skip("set KUBECTL_WHY_DEMO=1 and KUBECTL to regenerate docs/demo")
	}
	dir := filepath.Join("..", "..", "docs", "demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var before bytes.Buffer
	for _, args := range [][]string{
		{"describe", "deploy", "api"},
		{"get", "rs", "-l", "app=api"},
		{"describe", "pod", "api-7c5d9f8b6-aaaaa"},
	} {
		before.WriteString("$ kubectl " + joinArgs(args) + "\n")
		cmd := exec.Command(kubectl, append(args, "--kubeconfig", readerKC)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("kubectl %v: %v\n%s", args, err, out)
		}
		before.Write(out)
		before.WriteString("\n")
	}
	write(t, filepath.Join(dir, "before-describe.txt"), before.Bytes())

	for name, args := range map[string][]string{
		"after-deploy.txt": {"deploy/api"},
		"after-pod.txt":    {"pod/too-big"},
		"after-svc.txt":    {"svc/frontend"},
		"after-scan.txt":   {"-A"},
	} {
		out, _, _ := why(t, args...)
		write(t, filepath.Join(dir, name), []byte("$ kubectl why "+joinArgs(args)+"\n"+out))
	}
}

func write(t *testing.T, path string, b []byte) {
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %s", path)
}

func joinArgs(a []string) string {
	s := ""
	for i, x := range a {
		if i > 0 {
			s += " "
		}
		s += x
	}
	return s
}
