---
description: Explain why a Kubernetes object is unhealthy (or scan a namespace) with kubectl-why, then propose and verify the fix
argument-hint: "[pod/<name> | deploy/<name> | svc/<name> | pvc/<name> | node/<name>] [-n <namespace>] [-A]"
allowed-tools: Bash(kubectl why:*), Bash(kubectl-why:*), Bash(kubectl get:*), Bash(kubectl describe:*), Bash(kubectl logs:*), Bash(kubectl rollout status:*)
---

Diagnose the Kubernetes problem the user asked about, using the k8s-troubleshoot skill.

Arguments: $ARGUMENTS

1. If the arguments name an object (for example `pod/api-123 -n shop`), run
   `kubectl why $ARGUMENTS -o json`, or call the kubectl-why MCP `diagnose` tool with that target
   and namespace. If they are empty or only a namespace/`-A`, run a scan instead
   (`kubectl why $ARGUMENTS -o json`, or the MCP `scan` tool) and pick the most severe object.
2. Explain the top finding in two or three sentences: the summary, the cause, and the evidence
   lines that prove it. Only state what the findings say.
3. Propose the concrete fix (the YAML change or command). Do not change the cluster unless the
   user explicitly asks you to.
4. Give the `verify` commands from the finding, and offer to re-run `kubectl why` on the
   same target once the fix is applied.
