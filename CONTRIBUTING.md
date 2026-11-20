# Contributing to kubectl why

Thanks for helping. The most useful contributions are **new rules** for failures you have
debugged by hand, and **real-world messages** (a kubelet, containerd or scheduler message that
kubectl-why misclassifies). Please open an issue with the anonymised `kubectl get -o yaml` of
the object and its events.

## Ground rules

- **Deterministic and evidence-first.** A rule fires only on something it can point to: a
  field, a condition, an event. Every finding has a `Summary`, a `Cause`, `Evidence` (the
  exact fields and events), a `Fix`, and `Verify` (kubectl commands someone can paste). The
  tests reject findings that miss any of them.
- **Read-only.** Rules never call the API server. They read the `cluster.Snapshot`. If a
  rule needs a kind that is not collected yet, add one list call to `internal/cluster/collect.go`
  (and the permission to `docs/rbac-readonly.yaml`). Never a write.
- **No false alarms over coverage.** If you are not sure, say less: a warning instead of an
  error, or quote the component's own message. A healthy fixture must stay clean
  (`TestHealthyClusterHasNoFindings`).
- **Plain English.** Write the cause for someone at 3 a.m. who knows Kubernetes but not this
  failure. Name the field, say what Kubernetes does, say why that breaks the workload.

## Layout

| Path | |
|---|---|
| `internal/cluster/` | `Snapshot` (everything rules see) and `Collect` (one list per kind) |
| `internal/diagnose/` | The rules, one file per area (`sched.go`, `containers.go`, `probes.go`, `config.go`, `deploy.go`, `service.go`, `storage.go`, `node.go`) and the engine |
| `internal/diagnose/testdata/` | YAML fixtures, in `kubectl get -o yaml` shape |
| `internal/render/` | Text and JSON output |
| `internal/app/` | Shared by the CLI and the MCP server |
| `internal/cli/`, `internal/mcp/` | The command line and the MCP server |
| `test/integration/` | The real binary against envtest (kube-apiserver + etcd) |

## How to add a rule

Say you want to flag a pod whose container image uses the `:latest` tag with
`imagePullPolicy: IfNotPresent`, so nodes run different versions.

**1. Write the fixture first.** Add the objects to a file in `internal/diagnose/testdata/`
(or a new one), in the shape `kubectl get -o yaml` prints. Include a healthy object that must
*not* trigger the rule.

```yaml
apiVersion: v1
kind: Pod
metadata: {name: web-latest, namespace: shop}
spec:
  nodeName: worker-1
  containers:
  - {name: web, image: "nginx:latest", imagePullPolicy: IfNotPresent}
status: {phase: Running}
```

**2. Write the rule** in the file for its area, using the helpers for the kind
(`podRule`, `deployRule`, `svcRule`, `pvcRule`, `nodeRule`):

```go
podRule("image-latest-ifnotpresent", "images", "A :latest image is not re-pulled, so nodes can run different versions",
	func(c *Ctx, p *corev1.Pod) []Finding {
		var out []Finding
		for _, ct := range containers(p) {
			if !strings.HasSuffix(ct.Spec.Image, ":latest") || ct.Spec.ImagePullPolicy != corev1.PullIfNotPresent {
				continue
			}
			out = append(out, Finding{
				Severity: Warning,
				Summary:  fmt.Sprintf("%s uses %s with imagePullPolicy IfNotPresent", ct.label(), ct.Spec.Image),
				Cause:    "Each node keeps the :latest it pulled first, so pods on different nodes can run different builds.",
				Evidence: []string{"image: " + ct.Spec.Image, "imagePullPolicy: IfNotPresent"},
				Fix:      []string{"Pin the image by tag or digest (image@sha256:...), or set imagePullPolicy: Always."},
				Verify:   []string{fmt.Sprintf("kubectl get pod %s%s -o jsonpath='{.status.containerStatuses[*].imageID}'", p.Name, nsFlag(p.Namespace))},
			})
		}
		return out
	}),
```

Then add it to that area's list (for example `imageRules()`). The engine fills in `Rule`
(the ID) and `Object`. Helpers you will want:

- `containers(p)` pairs each container spec with its status (init containers too).
- `podEvents(c, p)` and `matchingEvents(evs, substr, reasons...)` give a pod's events, matched by UID.
- `describeEvent(c.S.Now, e)` formats an event as evidence.
- `c.S.ConfigMap(ns, name)`, `c.S.PVC(...)`, `c.S.Node(...)`, `c.S.StorageClass(...)` and `c.S.GetSecret(...)` look up objects.
- `formatQty` and `oneLine` format quantities and messages. `oneLine` keeps the end of a long message, where runtimes put the root cause.

**3. Test it** in `internal/diagnose/rules_test.go`:

```go
func TestImageLatest(t *testing.T) {
	f := load(t, "images.yaml", "shop")
	got := must(t, f.pod(t, "web-latest"), "image-latest-ifnotpresent") // also checks the finding is complete
	has(t, got, "nginx:latest", "imagePullPolicy: IfNotPresent")
	mustNot(t, f.pod(t, "web-bad-tag"), "image-latest-ifnotpresent")
}
```

`TestEveryRuleIsExercised` fails until some fixture triggers the new rule, and also catches
duplicate IDs.

**4. If the API server can produce the condition, add it to the integration suite.**
`test/integration/scenarios_test.go` creates objects in a real kube-apiserver (no scheduler,
controllers or kubelet). Add your object there and a case to `TestRealAPIServerProblems`. If
it needs kubelet or controller status, write that through the status subresource and add the
case to `TestStatusSubresourceProblems`.

**5. Update the docs.** Add the rule to the table in `README.md`, and update the rule count
in the README tagline and in `docs/github-description.txt`. `hack/` fails if they do not match
`kubectl why rules`.

## Running the checks

```bash
go test ./internal/... ./hack/...           # fast: no binaries needed
make test                                   # + integration (downloads envtest binaries to ./bin)
gofmt -l . && go vet ./... && golangci-lint run
go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 ./...
```

On Windows, run the commands inside the Makefile targets by hand. The integration suite stops
leftover etcd and kube-apiserver processes itself, because envtest's `Stop()` sends SIGTERM,
which Windows does not support.

## Commits and pull requests

Small pull requests, one rule or fix each, with the fixture in the same commit. CI must be
green: gofmt, vet, golangci-lint, the tests (with `-race`), govulncheck and `goreleaser check`.
