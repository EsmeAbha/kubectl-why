# kubectl why

**Website: [kubectl-why.vercel.app](https://kubectl-why.vercel.app)**

**`kubectl why pod/x`: plain-English answers for why pods, deployments, services, PVCs and nodes break, with the evidence, the fix and the command that verifies it.** 44 rules, deterministic, no LLM, read-only. Ships as a kubectl plugin, a read-only MCP server for AI agents, and a Claude Code plugin.

[![ci](https://github.com/EsmeAbha/kubectl-why/actions/workflows/ci.yml/badge.svg)](https://github.com/EsmeAbha/kubectl-why/actions/workflows/ci.yml) ![license MIT](https://img.shields.io/badge/license-MIT-blue)

## Before: three commands, then you work it out yourself

A rollout is stuck. You run `kubectl describe` on the Deployment, find its ReplicaSet, describe one of its pods, then scroll:

```text
$ kubectl describe deploy api
Name:                   api
Namespace:              why-e2e
Selector:               app=api
Replicas:               2 desired | 2 updated | 2 total | 0 available | 2 unavailable
StrategyType:           RollingUpdate
RollingUpdateStrategy:  25% max unavailable, 25% max surge
Pod Template:
  Labels:  app=api
  Containers:
   api:
    Image:         ghcr.io/acme/api:2.0.0-rc1
    Port:          <none>
    ...
Conditions:
  Type           Status  Reason
  ----           ------  ------
  Available      False   MinimumReplicasUnavailable
  Progressing    False   ProgressDeadlineExceeded
OldReplicaSets:  <none>
NewReplicaSet:   api-7c5d9f8b6 (0/2 replicas created)
Events:          <none>

$ kubectl get rs -l app=api
NAME            DESIRED   CURRENT   READY   AGE
api-7c5d9f8b6   2         0         0       0s

$ kubectl describe pod api-7c5d9f8b6-aaaaa
Name:           api-7c5d9f8b6-aaaaa
Status:         Pending
Controlled By:  ReplicaSet/api-7c5d9f8b6
Containers:
  api:
    Image:          ghcr.io/acme/api:2.0.0-rc1
    State:          Waiting
      Reason:       ErrImagePull
    Ready:          False
    Restart Count:  0
    ...
Tolerations:        node.kubernetes.io/not-ready:NoExecute op=Exists for 300s
                    node.kubernetes.io/unreachable:NoExecute op=Exists for 300s
Events:
  Type     Reason   Age              From     Message
  ----     ------   ----             ----     -------
  Warning  Failed   1s (x5 over 1s)  kubelet  spec.containers{api}: Failed to pull image "ghcr.io/acme/api:2.0.0-rc1": rpc error: code = NotFound desc = failed to pull and unpack image "ghcr.io/acme/api:2.0.0-rc1": failed to resolve reference "ghcr.io/acme/api:2.0.0-rc1": ghcr.io/acme/api:2.0.0-rc1: not found
  Warning  Failed   1s (x5 over 1s)  kubelet  spec.containers{api}: Error: ErrImagePull
  Normal   BackOff  1s (x5 over 1s)  kubelet  spec.containers{api}: Back-off pulling image "ghcr.io/acme/api:2.0.0-rc1"
```

Nothing in that output mentions that the PodDisruptionBudget on these pods will also make the next node drain hang.

## After: one command

```text
$ kubectl why deploy/api
deploy/api  namespace why-e2e

✗ error  Rollout stuck: no progress for 600s (ProgressDeadlineExceeded)  [rollout-progress-deadline]
   The new ReplicaSet's pods did not become available within progressDeadlineSeconds. Kubernetes
   does not roll back by itself; old pods keep serving if maxUnavailable allowed them to stay. The
   pod findings below say why the new pods are not available.
   Evidence
     • status.conditions[Progressing]: False ProgressDeadlineExceeded: ReplicaSet "api-7c5d9f8b6" has timed out progressing.
     • spec.progressDeadlineSeconds: 600
     • replicas: desired=2 updated=2 ready=0 available=0 unavailable=2 (observedGeneration 1 of 1)
     • pod/api-7c5d9f8b6-aaaaa: ErrImagePull: image tag or repository not found for container "api" (ghcr.io/acme/api:2.0.0-rc1)
   Fix
     → Fix the pod problem below and the rollout resumes on its own, or
     → roll back: kubectl rollout undo deploy/api -n why-e2e
   Verify
     $ kubectl rollout status deploy/api -n why-e2e --timeout=10s

✗ error  pod/api-7c5d9f8b6-aaaaa: ErrImagePull: image tag or repository not found for container "api" (ghcr.io/acme/api:2.0.0-rc1)  [image-pull]
   also affects: pod/api-7c5d9f8b6-bbbbb
   The registry answered, and has no image with this name and tag (or digest).
   Evidence
     • status.containerStatuses[api].state.waiting: reason=ErrImagePull message="rpc error: code = NotFound desc = ... ghcr.io/acme/api:2.0.0-rc1: not found"
     • image: ghcr.io/acme/api:2.0.0-rc1, imagePullPolicy: IfNotPresent
     • event Warning Failed: Failed to pull image "ghcr.io/acme/api:2.0.0-rc1": rpc error: code = NotFound ... (x5)
   Fix
     → Check the tag exists: list tags in the registry, or `crane ls <repo>` / `docker manifest inspect <image>`.
     → A CI pipeline that has not pushed yet, or a typo in the tag, are the usual causes.
   Verify
     $ kubectl get events -n why-e2e --field-selector involvedObject.name=api-7c5d9f8b6-aaaaa,reason=Failed

! warning  PodDisruptionBudget api allows 0 disruptions: node drains will hang  [rollout-pdb-blocks-eviction]
   Evidence
     • pdb/api: minAvailable=2, selects this deployment's pods
     • minAvailable 2 >= replicas 2: it can never allow an eviction
   Fix
     → Allow at least one disruption: with N replicas use minAvailable N-1 or maxUnavailable 1 (or run more replicas).
```

Both outputs come from the same objects in a real kube-apiserver, generated by the test suite (`make demo`, files in [`docs/demo/`](docs/demo/)). The kubectl-why output is lightly trimmed here; the files are complete. In the terminal it is coloured (`--no-color` or `NO_COLOR=1` turns colour off).

## Install

```bash
go install github.com/EsmeAbha/kubectl-why/cmd/kubectl-why@latest   # puts kubectl-why on your PATH
kubectl why --version
```

kubectl finds any `kubectl-<name>` binary on your PATH, so `kubectl why` works straight away. A [krew](https://krew.sigs.k8s.io/) manifest ([`.krew.yaml`](.krew.yaml)) and a GoReleaser config for Linux, macOS and Windows binaries are in the repo. **Neither has been published yet**: no release exists and the plugin is not in krew-index, so `go install` is the only install path today.

## Use

```bash
kubectl why pod/checkout-6b7d9c-4tq8z -n shop   # why is this pod unhealthy
kubectl why deploy/api                          # why is this rollout stuck (includes its pods)
kubectl why svc/frontend                        # why does this Service have no endpoints
kubectl why pvc/data-postgres-0                 # why is this claim Pending
kubectl why node/ip-10-0-3-17                   # why is this node NotReady
kubectl why                                     # one line per unhealthy object in the namespace
kubectl why -A                                  # ... in every namespace
kubectl why rules                               # list all 44 rules
```

| Flag | |
|---|---|
| `-n`, `--namespace` / `-A`, `--all-namespaces` | Namespace, as in kubectl (default: the context's namespace) |
| `-o json` | Structured findings for scripts and agents |
| `--explain` | Background for each finding and the full log excerpt |
| `--logs=false`, `--log-lines N` | Do not fetch, or fetch N, previous-container log lines for crash findings (default 20) |
| `--exit-code` | Exit 3 when an error-level finding exists, for CI gates |
| `--kubeconfig`, `--context`, `--request-timeout` | As in kubectl |

`kubectl why -A` output, from the same test cluster:

```text
NAMESPACE  OBJECT                   SEVERITY   WHY
-          node/node-c              error      NotReady (False): KubeletNotReady
why-e2e    deploy/api               error      Rollout stuck: no progress for 600s (ProgressDeadlineExceeded) (+1 more)
why-e2e    pod/checkout             error      CrashLoopBackOff: container "app" application error (code 1)
why-e2e    pod/indexer              error      OOMKilled: container "app" exceeded its memory limit 512Mi (4 restarts)
why-e2e    pod/payments             error      ConfigMap "payments-config" does not exist (+1 more)
why-e2e    pod/too-big              error      Pending: insufficient cpu on 3/3 nodes (+1 more)
why-e2e    pvc/data-postgres-0      error      Pending: StorageClass "fast-ssd" does not exist
why-e2e    svc/frontend             error      No endpoints: selector app=webapp matches no pods
why-quota  deploy/reports           error      2 replica(s) missing: ResourceQuota compute has no room for another pod (+2 more)
...
18 of 23 objects in all namespaces have problems. Run `kubectl why <object> -n <namespace>` for evidence and fixes.
```

## Every rule

Every finding has a cause, evidence (the exact fields and events), a fix, and kubectl commands to verify it. The last column says whether the rule is also asserted against a real kube-apiserver in the integration suite ([what that means](#how-it-is-tested)).

| Rule | Kind | Checks | Real API server test |
|---|---|---|---|
| `sched-insufficient-resources` | Pod | Not enough free CPU, memory or other resources on any node; names each node and the shortfall | yes |
| `sched-taint-untolerated` | Pod | Nodes have taints the pod does not tolerate | yes |
| `sched-node-selector-mismatch` | Pod | nodeSelector matches no node | yes |
| `sched-node-affinity-mismatch` | Pod | Required node affinity matches no node | yes |
| `sched-node-cordoned` | Pod | Nodes are cordoned | unit only |
| `sched-topology-spread` | Pod | Topology spread constraints (DoNotSchedule) cannot be satisfied; shows pods per domain | unit only |
| `sched-unschedulable` | Pod | The scheduler reports a reason kubectl-why does not model (quoted) | unit only |
| `pod-pvc-missing` | Pod | The pod mounts a PersistentVolumeClaim that does not exist | unit only |
| `pod-pvc-unbound` | Pod | The pod waits for a PersistentVolumeClaim that is not bound, and why | yes |
| `image-pull` | Pod | Image pull failure, classified: bad tag, auth (and the pull Secret), registry unreachable, TLS, rate limit, platform, invalid name | yes, status written by the test |
| `crash-oomkilled` | Pod | OOMKilled: limit and request, or node-level OOM when there is no limit | yes, status written by the test |
| `crash-bad-command` | Pod | The command or entrypoint cannot be executed (not on PATH, no such file, not executable) | unit only |
| `crash-loop` | Pod | CrashLoopBackOff with the exit code explained and the last log lines, error lines highlighted | yes, status written by the test |
| `probe-readiness-failing` | Pod | Readiness probe failing, with the probe config and the kubelet's message classified | yes, status written by the test |
| `probe-liveness-failing` | Pod | Liveness probe failing: the kubelet keeps restarting the container | unit only |
| `probe-startup-failing` | Pod | Startup probe failing: the container never finishes starting | unit only |
| `probe-port-undeclared` | Pod | A probe uses a named port the container does not declare | unit only |
| `config-configmap-missing` | Pod | A referenced ConfigMap does not exist | yes |
| `config-configmap-key-missing` | Pod | A referenced ConfigMap key does not exist (lists the keys that do) | unit only |
| `config-secret-missing` | Pod | A referenced Secret does not exist | unit only |
| `config-secret-key-missing` | Pod | A referenced Secret key does not exist (key names only, never values) | yes |
| `config-create-container-error` | Pod | CreateContainerConfigError not explained by a missing reference (for example runAsNonRoot) | unit only |
| `pod-evicted` | Pod | The pod was evicted by the kubelet | unit only |
| `pod-stuck-terminating` | Pod | The pod has been terminating too long (finalizers, NotReady node) | unit only |
| `pod-sandbox-or-mount-stuck` | Pod | ContainerCreating: pod sandbox (CNI) or volume mount/attach failures | unit only |
| `rollout-progress-deadline` | Deployment | The rollout exceeded its progress deadline, and what its new pods say | yes, status written by the test |
| `rollout-replica-failure` | Deployment | Pods cannot be created: quota, PodSecurity, admission webhook, missing ServiceAccount | yes, status written by the test |
| `rollout-quota-exceeded` | Deployment | A ResourceQuota leaves no room for the missing pods (used vs hard per resource) | yes, status written by the test |
| `rollout-pdb-blocks-eviction` | Deployment | A PodDisruptionBudget allows zero disruptions, so drains and evictions hang | yes |
| `rollout-paused` | Deployment | The rollout is paused | unit only |
| `rollout-unavailable` | Deployment | Fewer replicas available than desired | unit only |
| `svc-selector-no-match` | Service | The selector matches no pods; shows the closest pods and which labels differ | yes |
| `svc-target-port-mismatch` | Service | targetPort is not a port the selected pods expose | yes |
| `svc-no-ready-pods` | Service | Pods match, but none is ready | unit only |
| `svc-no-selector-no-endpoints` | Service | A Service without a selector has no EndpointSlices | unit only |
| `pvc-storageclass-missing` | PVC | The StorageClass does not exist | yes |
| `pvc-no-default-storageclass` | PVC | No storageClassName and no default StorageClass | unit only |
| `pvc-no-matching-pv` | PVC | Static binding: no available PersistentVolume matches (says why each PV does not) | unit only |
| `pvc-provisioning-failed` | PVC | The provisioner failed (its error) or is not responding | unit only |
| `pvc-waiting-for-consumer` | PVC | WaitForFirstConsumer: Pending is expected until a pod is scheduled | unit only |
| `pvc-lost` | PVC | The claim lost its PersistentVolume | unit only |
| `node-not-ready` | Node | NotReady, or the kubelet stopped reporting | yes, status written by the test |
| `node-pressure` | Node | Memory, disk or PID pressure, or NetworkUnavailable | unit only |
| `node-cordoned` | Node | The node is cordoned | unit only |

Every rule is triggered by at least one unit-test fixture; `TestEveryRuleIsExercised` fails if a new rule is not.

## How it works

1. **One list call per kind.** It lists pods, nodes, events, PVCs, PVs, StorageClasses, ConfigMaps, Services, EndpointSlices, Deployments, ReplicaSets, PDBs, ResourceQuotas and LimitRanges once each, in parallel. That is 14 calls, whether you ask about one pod or the whole cluster. A Secret is read by name only when a pod references it, and logs only for crash findings on a single target. Scans never fetch logs. In the test cluster, `kubectl why -A` over 23 objects took 61 to 74 ms.
2. **Rules run over that snapshot**, not over the API server, so the same snapshot always gives the same findings.
3. **Scheduling is recomputed rather than read from the scheduler's message.** For every node, kubectl-why takes allocatable minus the requests of the pods already bound to it. A pod's requests are the larger of its containers plus sidecars and its largest init container, plus overhead. It then checks cordons, nodeSelector, required node affinity, taints and DoNotSchedule topology spread. So it can say "node-a: needs 8, 2 free (short by 6)" even after the `FailedScheduling` event has expired. When the pod fits somewhere by that model but the scheduler still says no, it quotes the scheduler instead of guessing.
4. **Events are matched by UID**, so events about a deleted pod with the same name are not mixed in.
5. **A missing permission is a warning, not a false "healthy"**: if a list is forbidden, the output says which checks were skipped.

## For AI agents: MCP server, Claude Code plugin, Agent Skill

`kubectl-why mcp` runs a [Model Context Protocol](https://modelcontextprotocol.io) server on stdio with three tools. All three are annotated `readOnlyHint: true, destructiveHint: false`:

| Tool | Arguments | Returns |
|---|---|---|
| `diagnose` | `target` (`pod/x`, `deploy/x`, `svc/x`, `pvc/x`, `node/x`), `namespace` | The findings for one object, as structured content and JSON text |
| `scan` | `namespace` or `allNamespaces` | Every unhealthy object, with its findings |
| `list_rules` | none | The 44 rules |

**It is read-only by construction.** The tools call the same collector as the CLI, which only issues `get` and `list` (plus `GET pods/log`). The integration suite runs the CLI and the MCP server as a user bound only to [`docs/rbac-readonly.yaml`](docs/rbac-readonly.yaml), turns on the API server's audit log, and fails if that user made any request other than get/list/watch. Run it under that role in your clusters as well, so read-only is enforced by RBAC and not just promised by the code.

The server is "dual-era". It answers MCP 2026-07-28 (`server/discover` and per-request `_meta`) and the `initialize` handshake of 2024-11-05 to 2025-11-25, which most agents still use. It is a small hand-written JSON-RPC implementation with no SDK dependency. The tests drive it as a client over stdio.

### Claude Code

As a plugin (the `/kubectl-why:why` command, the `k8s-troubleshoot` skill and the MCP server):

```bash
go install github.com/EsmeAbha/kubectl-why/cmd/kubectl-why@latest
claude plugin marketplace add EsmeAbha/kubectl-why
claude plugin install kubectl-why@kubectl-why
```

Then ask "why is checkout crashing in shop?", or run `/kubectl-why:why deploy/api -n shop`. To use only the MCP server: `claude mcp add kubectl-why -- kubectl-why mcp`.

### Codex CLI

```bash
codex mcp add kubectl-why -- kubectl-why mcp
```

or in `~/.codex/config.toml`:

```toml
[mcp_servers.kubectl-why]
command = "kubectl-why"
args = ["mcp"]
```

For the skill, copy `skills/k8s-troubleshoot/` into your Codex skills directory. Community guides give `~/.codex/skills/`; check the Codex docs for your version.

### Cursor

`~/.cursor/mcp.json` (or `.cursor/mcp.json` in a project):

```json
{ "mcpServers": { "kubectl-why": { "command": "kubectl-why", "args": ["mcp"] } } }
```

Any other MCP client works the same way: the command is `kubectl-why mcp`, which uses your current kubeconfig context. Add `--kubeconfig` or `--context` to pin it.

The [Agent Skill](skills/k8s-troubleshoot/SKILL.md) follows the [agentskills.io](https://agentskills.io/specification) format. It tells the agent to scan, diagnose, explain only what the findings say, propose the fix without applying it unasked, and verify with the finding's commands. `hack/agentfiles_test.go` checks the skill, plugin, marketplace and command files against the published format rules.

## How it compares

| | kubectl why | [k8sgpt](https://github.com/k8sgpt-ai/k8sgpt) | [Popeye](https://github.com/derailed/popeye) | [`kubectl debug`](https://kubernetes.io/docs/tasks/debug/debug-application/debug-running-pod/) |
|---|---|---|---|---|
| Question it answers | Why is *this* object broken, and how do I prove it | What looks broken in the cluster, optionally explained by an LLM | What is misconfigured or against best practice | Let me get a shell next to the process |
| How | Deterministic rules over one snapshot | Built-in analyzers, plus an LLM backend for `--explain` | Linters with a cluster score | Ephemeral debug containers |
| Evidence per finding | The exact fields and events, plus verify commands | Analyzer error text; the narrative comes from the LLM | Lint codes and messages | Not applicable (interactive) |
| Scheduling detail | Recomputes fit per node: which nodes, by how much | Reports the scheduler's message | No | No |
| Needs an LLM or network egress | No | Only for `--explain` | No | No |
| For agents | Read-only MCP server, Agent Skill, Claude Code plugin | Has its own MCP server and an operator | Report formats (JSON, JUnit, Prometheus) | No |
| Maturity | New, not yet run on a production cluster | CNCF sandbox project, about 8k stars, many analyzers (Ingress, CronJob, webhooks, Gateway...) | Long-established | Built into kubectl |

Use k8sgpt for broad coverage and LLM explanations, Popeye for hygiene audits, and `kubectl debug` once you know which process to poke. kubectl why fills the gap in between: a precise, repeatable answer to "why", with evidence you can check and nothing sent to a model. A different tool may well fit better for your case.

## How it is tested

| Suite | What | Count |
|---|---|---|
| Rule tests (`internal/diagnose`) | Each rule against YAML fixtures loaded into client-go's fake clientset, through the same collector the CLI uses, with a fixed clock. Includes false-positive guards (a healthy namespace must produce nothing; a pod that fits must not be flagged), a check that secret values never appear in output, and checks that the fake clientset only saw get/list | 27 tests (32 with subtests) |
| CLI and MCP (`internal/cli`, `internal/mcp`) | Text and JSON output, exit codes, the legacy and modern MCP protocols, unknown tools and arguments | 5 tests |
| Integration (`test/integration`) | The **real binary** against a **real kube-apiserver and etcd** (envtest 1.35), run as the read-only RBAC user, with the API server's audit log checked for writes | 7 tests (26 with subtests) |
| Repo checks (`hack`) | Agent Skill, Claude Code plugin, marketplace and command files against the published rules; rule count in the description | 3 tests |

**What envtest is, and what it is not.** envtest runs a real kube-apiserver and etcd, with validation, defaulting, admission (including ResourceQuota), RBAC, status subresources and audit. It has **no scheduler, no kube-controller-manager and no kubelet**, so the tests are split honestly:

- **Produced by the API server itself:** unschedulable pods (created and never scheduled, with real Node objects), a missing ConfigMap, a Secret without the key, a PVC whose StorageClass does not exist, a Service selector that matches nothing, a named targetPort that no pod has, and a PDB that allows no evictions. Two real API-server behaviours showed up along the way. The `TaintNodesByCondition` admission plugin taints every new node `not-ready`, and the test removes the taint from Ready nodes, as the node lifecycle controller would. The `DefaultTolerationSeconds` plugin adds tolerations, which kubectl-why correctly ignores.
- **Written by the test through the status subresource**, in the shape kubelets and controllers write them: CrashLoopBackOff, OOMKilled, ImagePullBackOff, readiness failures, node NotReady, and Deployment conditions. The API server validates and stores them, but it did not cause them. So these tests show that kubectl-why reads real objects correctly. They do not show that a real kubelet reports exactly these messages; the messages are copied from containerd and kubelet output formats. The quota case is half and half: the API server's quota admission really rejected the pod, and the test copied that exact error into the Deployment's `ReplicaFailure` condition, as the ReplicaSet controller would. The quota's `used` numbers were written by the test.
- **Unit fixtures** are hand-written in the shape of `kubectl get -o yaml` output, not captured from a production cluster.

```bash
go test ./internal/... ./hack/...        # unit, CLI, MCP, repo checks (no binaries needed)
make envtest && make test                # + integration (downloads kube-apiserver and etcd to ./bin)
# Windows: go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.23 use 1.35.0 --bin-dir ./bin
#          then: go test -count=1 ./...  (finds ./bin/k8s/* or KUBEBUILDER_ASSETS)
```

Without envtest binaries the integration tests skip with a message and everything else runs. CI also runs golangci-lint (with staticcheck), govulncheck and `goreleaser check`.

## Limits

- **Not yet run against a real cluster with real kubelets.** Everything above is tested against a real API server, but kubelet-side messages come from fixtures (see above).
- **Scheduling model:** inter-pod affinity and anti-affinity, host ports, volume topology (zonal disks), DRA and custom scheduler plugins are not recomputed. For those, `sched-unschedulable` quotes the scheduler. Topology spread does not model `matchLabelKeys`, `nodeTaintsPolicy: Honor` or `minDomains` beyond treating the minimum as zero.
- **OOMKilled** shows the limit and that usage reached it. kubectl-why does not read metrics-server, so it does not know peak or current usage.
- **Kinds:** Pods, Deployments, Services, PVCs and Nodes. StatefulSets, DaemonSets, Jobs, Ingress, Gateway API, HPA and NetworkPolicy are not covered yet. Their pods are still diagnosed.
- **Events expire** (one hour by default). Rules that need events, such as probe failures and provisioning errors, say when there are none.
- **The probe port hint** compares against declared `containerPorts`, which are optional, so a numeric mismatch is a warning, not an error.
- **Secrets:** to check that keys exist, kubectl-why reads referenced Secrets, so it can see their values. It prints only key names, and a test checks that no value appears in the output. Remove `secrets` from the RBAC role to skip those checks.
- **Not published yet:** no GitHub release, not in krew-index, not in a plugin directory.

## Contributing

Adding a rule is about 30 lines plus a fixture. See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

MIT, see [LICENSE](LICENSE).
