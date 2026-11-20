---
name: k8s-troubleshoot
description: Diagnose why a Kubernetes workload is unhealthy (pod Pending, CrashLoopBackOff, ImagePullBackOff, OOMKilled, not Ready, stuck Deployment rollout, Service with no endpoints, PVC Pending, node NotReady) using kubectl-why, then explain the cause from its evidence, propose the fix and verify it. Use when the user asks why a pod, deployment, service, PVC or node is broken, or wants to know what is unhealthy in a namespace or cluster.
license: MIT
compatibility: Needs the kubectl-why binary on PATH (go install github.com/EsmeAbha/kubectl-why/cmd/kubectl-why@latest) and a kubeconfig for the cluster. Works through the kubectl-why MCP server or the shell.
metadata:
  author: EsmeAbha
  repository: https://github.com/EsmeAbha/kubectl-why
---

# Kubernetes troubleshooting with kubectl-why

kubectl-why runs deterministic rules over the live cluster and returns findings. Each finding
has a `rule`, a `severity` (error, warning, info), a one-line `summary`, a `cause`, the
`evidence` (exact fields and events), a `fix` and `verify` commands. It only reads from the
cluster. Your job is to run it, explain what it found in plain words, propose the fix, and
verify the fix.

## 1. Find what is broken

If the user named an object, skip to step 2. Otherwise scan:

- MCP: call the `scan` tool (`{"namespace": "<ns>"}`, or `{"allNamespaces": true}`).
- Shell: `kubectl why -n <ns> -o json`, or `kubectl why -A -o json`.

Pick the objects with `error` findings first. A Deployment's findings already include its
failing pods, so diagnose the Deployment rather than each pod.

## 2. Diagnose one object

- MCP: call `diagnose` with `{"target": "pod/<name>", "namespace": "<ns>"}`. Targets are
  `pod/`, `deploy/`, `svc/`, `pvc/` and `node/`.
- Shell: `kubectl why <kind>/<name> -n <ns> -o json` (add `--explain` for background).

## 3. Explain it

- Lead with the `summary` and `cause` of the most severe finding, in one or two sentences.
- Quote the evidence lines that prove it (the node and the shortfall, the exit code and the
  highlighted log line, the missing key, the selector that matches nothing).
- Only state causes that are in the findings. If there are no findings, or only `info`, say
  that kubectl-why found nothing wrong and suggest `kubectl describe` and
  `kubectl get events` for what it does not model. Do not guess.
- If the output has `warnings` (a list was forbidden), say which checks were skipped.

## 4. Fix it

- Propose the change from `fix`, made concrete for this workload: the exact YAML field and
  value, or the command.
- kubectl-why never changes the cluster, and you should not either without the user's
  explicit go-ahead. Show the change (a manifest diff, or the `kubectl patch`/`kubectl set`
  command) and ask before applying it. Prefer changing the manifest in the user's repository
  over patching the live object, so GitOps does not revert it.

## 5. Verify

- Run the `verify` commands from the finding to show the evidence before and after.
- After a fix, run `diagnose` (or `kubectl why`) again on the same target. Done means the
  finding is gone; a different finding means the next problem is now visible (for example,
  after fixing a taint toleration the pod may hit insufficient memory).

## Notes

- Scheduling findings are recomputed from the nodes (allocatable minus the requests of pods
  already there), so they name the nodes and the shortfall even when the scheduler's event
  has expired. Inter-pod affinity and other unmodelled filters are reported by quoting the
  scheduler (`sched-unschedulable`).
- An `OOMKilled` finding proves usage reached the limit; it does not know the peak usage.
- Logs come from the previous container instance (`kubectl logs --previous`); lines that look
  like errors are marked `highlight: true`.
- The full rule list: `kubectl why rules` or the `list_rules` MCP tool.
