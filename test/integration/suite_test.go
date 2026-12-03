// Package integration runs the real kubectl-why binary against a real kube-apiserver and
// etcd (controller-runtime's envtest), as a user bound to the read-only ClusterRole in
// docs/rbac-readonly.yaml, and checks the API server's audit log for any write.
//
// What envtest is and is not: it is a real API server (validation, defaulting, admission
// including ResourceQuota, RBAC, status subresources, audit). It has no scheduler, no
// kube-controller-manager and no kubelet. So:
//   - Scheduling problems are real: pods are created and stay unscheduled, and kubectl-why
//     works out why from the nodes, exactly as it would on a cluster (it does not need the
//     scheduler's message, though it quotes it when present).
//   - Kubelet-side states (CrashLoopBackOff, OOMKilled, ImagePullBackOff, probe failures,
//     node conditions) and controller-written status (Deployment conditions) are written by
//     the test through the status subresource, in the shape a kubelet or controller writes
//     them. The API server validates and stores them; it did not produce them.
package integration

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const readerUser = "kubectl-why-reader"

var (
	testEnv    *envtest.Environment
	admin      *kubernetes.Clientset
	readerKC   string // kubeconfig file for the read-only user
	binary     string // the built kubectl-why
	auditLog   string
	skipReason string
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		assets = findLocalAssets(filepath.Join("..", "..", "bin", "k8s"))
	}
	if assets == "" {
		skipReason = "no envtest binaries: run `go tool setup-envtest use 1.35.0 --bin-dir ./bin` from the repo root, or set KUBEBUILDER_ASSETS"
		fmt.Println("envtest:", skipReason)
		return m.Run()
	}

	tmp, err := os.MkdirTemp("", "kubectl-why-e2e-")
	if err != nil {
		fmt.Println(err)
		return 1
	}
	defer os.RemoveAll(tmp)

	// Build the real binary: the tests exercise exactly what users run.
	binary = filepath.Join(tmp, "kubectl-why")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.Command("go", "build", "-o", binary, "./cmd/kubectl-why")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Printf("build kubectl-why: %v\n%s", err, out)
		return 1
	}

	// Audit every request at Metadata level, so the tests can prove kubectl-why only reads.
	auditLog = filepath.Join(tmp, "audit.log")
	policy := filepath.Join(tmp, "audit-policy.yaml")
	if err := os.WriteFile(policy, []byte("apiVersion: audit.k8s.io/v1\nkind: Policy\nrules:\n- level: Metadata\n"), 0o600); err != nil {
		fmt.Println(err)
		return 1
	}
	testEnv = &envtest.Environment{BinaryAssetsDirectory: assets}
	api := testEnv.ControlPlane.GetAPIServer()
	api.Configure().Set("audit-log-path", auditLog).Set("audit-policy-file", policy).Set("audit-log-mode", "blocking")

	started := time.Now()
	cfg, err := testEnv.Start()
	if err != nil {
		fmt.Println("envtest: failed to start:", err)
		stopLeftoverProcesses(assets)
		return 1
	}
	fmt.Printf("envtest: kube-apiserver + etcd started in %s\n", time.Since(started).Round(time.Millisecond))
	defer func() {
		_ = testEnv.Stop()
		stopLeftoverProcesses(assets)
	}()

	admin = kubernetes.NewForConfigOrDie(cfg)
	if err := setupReader(cfg, tmp); err != nil {
		fmt.Println("reader setup:", err)
		return 1
	}
	if err := createScenarios(context.Background()); err != nil {
		fmt.Println("scenarios:", err)
		return 1
	}
	return m.Run()
}

func requireEnvtest(t *testing.T) {
	t.Helper()
	if skipReason != "" {
		t.Skip(skipReason)
	}
}

// setupReader creates the read-only ClusterRole from docs/rbac-readonly.yaml, a user bound
// to it, and a kubeconfig for that user.
func setupReader(cfg *rest.Config, dir string) error {
	ctx := context.Background()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "rbac-readonly.yaml"))
	if err != nil {
		return err
	}
	docs := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(b)))
	for {
		doc, err := docs.Read()
		if err != nil {
			break
		}
		obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(doc, nil, nil)
		if err != nil {
			return err
		}
		if cr, ok := obj.(*rbacv1.ClusterRole); ok {
			if _, err := admin.RbacV1().ClusterRoles().Create(ctx, cr, metav1.CreateOptions{}); err != nil {
				return err
			}
		}
	}
	_, err = admin.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "kubectl-why-reader-test"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "kubectl-why-reader"},
		Subjects:   []rbacv1.Subject{{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: readerUser}},
	}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	u, err := testEnv.AddUser(envtest.User{Name: readerUser}, cfg)
	if err != nil {
		return err
	}
	readerKC = filepath.Join(dir, "reader.kubeconfig")
	return writeKubeconfig(u.Config(), readerKC, "why-e2e")
}

func writeKubeconfig(c *rest.Config, path, ns string) error {
	kc := clientcmdapi.NewConfig()
	kc.Clusters["envtest"] = &clientcmdapi.Cluster{Server: c.Host, CertificateAuthorityData: c.CAData}
	kc.AuthInfos["reader"] = &clientcmdapi.AuthInfo{ClientCertificateData: c.CertData, ClientKeyData: c.KeyData, Token: c.BearerToken}
	kc.Contexts["envtest"] = &clientcmdapi.Context{Cluster: "envtest", AuthInfo: "reader", Namespace: ns}
	kc.CurrentContext = "envtest"
	return clientcmd.WriteToFile(*kc, path)
}

// why runs the kubectl-why binary as the read-only user.
func why(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, append(args, "--kubeconfig", readerKC, "--no-color")...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

// findLocalAssets returns the newest bin/k8s/<version> directory, if any.
func findLocalAssets(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	p, _ := filepath.Abs(filepath.Join(dir, names[len(names)-1]))
	return p
}
