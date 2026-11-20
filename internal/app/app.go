// Package app ties collection, diagnosis and results together. The CLI and the MCP server
// both call it, so they always give the same answers.
package app

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/client-go/kubernetes"

	"github.com/EsmeAbha/kubectl-why/internal/cluster"
	"github.com/EsmeAbha/kubectl-why/internal/diagnose"
	"github.com/EsmeAbha/kubectl-why/internal/render"
)

// Target is "kind/name".
type Target struct {
	Kind string // Pod, Deployment, Service, PersistentVolumeClaim, Node
	Name string
}

var kinds = map[string]string{
	"pod": "Pod", "pods": "Pod", "po": "Pod",
	"deploy": "Deployment", "deployment": "Deployment", "deployments": "Deployment", "deployment.apps": "Deployment", "deployments.apps": "Deployment",
	"svc": "Service", "service": "Service", "services": "Service",
	"pvc": "PersistentVolumeClaim", "persistentvolumeclaim": "PersistentVolumeClaim", "persistentvolumeclaims": "PersistentVolumeClaim",
	"node": "Node", "nodes": "Node", "no": "Node",
}

// ParseTarget accepts "pod/x", "pod x", "deploy/x", "svc/x", "pvc/x", "node/x" and the
// usual kubectl aliases.
func ParseTarget(args []string) (Target, error) {
	var kind, name string
	switch len(args) {
	case 1:
		var ok bool
		kind, name, ok = strings.Cut(args[0], "/")
		if !ok {
			return Target{}, fmt.Errorf("target %q: use kind/name, for example pod/%s", args[0], args[0])
		}
	case 2:
		kind, name = args[0], args[1]
	default:
		return Target{}, fmt.Errorf("expected one target like pod/name, got %d arguments", len(args))
	}
	k, ok := kinds[strings.ToLower(kind)]
	if !ok {
		return Target{}, fmt.Errorf("unsupported kind %q: kubectl why understands pod, deploy, svc, pvc and node", kind)
	}
	if name == "" {
		return Target{}, fmt.Errorf("target %q has no name", strings.Join(args, " "))
	}
	return Target{Kind: k, Name: name}, nil
}

// Options for a run.
type Options struct {
	Logs     bool
	LogLines int64
}

// NotFoundError says the target does not exist.
type NotFoundError struct{ Msg string }

func (e *NotFoundError) Error() string { return e.Msg }

// Diagnose answers "why is this object unhealthy". namespace is ignored for nodes.
func Diagnose(ctx context.Context, cs kubernetes.Interface, namespace string, t Target, o Options) (render.Result, error) {
	copt := cluster.Options{Namespace: namespace}
	if t.Kind == "Node" {
		// A node's problems involve pods from every namespace, but only those on this node.
		copt = cluster.Options{Namespace: "", PodFieldSelector: "spec.nodeName=" + t.Name}
	}
	s, err := cluster.Collect(ctx, cs, copt)
	if err != nil {
		return render.Result{}, err
	}
	e := diagnose.New(s, diagnose.Options{Logs: o.Logs, LogLines: o.LogLines})
	res := render.Result{Object: diagnose.Ref{Kind: t.Kind, Namespace: namespace, Name: t.Name}, Warnings: s.Warnings}
	notFound := func() error {
		where := " in namespace " + namespace
		if t.Kind == "Node" {
			where = ""
			res.Object.Namespace = ""
		}
		if s.Unavailable[listName(t.Kind)] {
			return fmt.Errorf("cannot list %s%s: %s", listName(t.Kind), where, strings.Join(s.Warnings, "; "))
		}
		return &NotFoundError{Msg: fmt.Sprintf("%s %q not found%s", strings.ToLower(t.Kind), t.Name, where)}
	}
	switch t.Kind {
	case "Pod":
		for i := range s.Pods {
			if p := &s.Pods[i]; p.Name == t.Name {
				res.Owner = diagnose.Owner(s, p)
				res.Findings = e.Pod(p)
				return finish(res), nil
			}
		}
	case "Deployment":
		for i := range s.Deployments {
			if d := &s.Deployments[i]; d.Name == t.Name {
				res.Findings = e.Deployment(d)
				return finish(res), nil
			}
		}
	case "Service":
		for i := range s.Services {
			if svc := &s.Services[i]; svc.Name == t.Name {
				res.Findings = e.Service(svc)
				return finish(res), nil
			}
		}
	case "PersistentVolumeClaim":
		for i := range s.PVCs {
			if p := &s.PVCs[i]; p.Name == t.Name {
				res.Findings = e.PVC(p)
				return finish(res), nil
			}
		}
	case "Node":
		res.Object.Namespace = ""
		for i := range s.Nodes {
			if n := &s.Nodes[i]; n.Name == t.Name {
				res.Findings = e.Node(n)
				return finish(res), nil
			}
		}
	}
	return res, notFound()
}

func finish(r render.Result) render.Result {
	r.Healthy = true
	for _, f := range r.Findings {
		if f.Severity != diagnose.Info {
			r.Healthy = false
		}
	}
	if r.Findings == nil {
		r.Findings = []diagnose.Finding{}
	}
	return r
}

func listName(kind string) string {
	switch kind {
	case "Pod":
		return "pods"
	case "Deployment":
		return "deployments"
	case "Service":
		return "services"
	case "PersistentVolumeClaim":
		return "persistentvolumeclaims"
	default:
		return "nodes"
	}
}

// Scan lists every unhealthy object in a namespace ("" = all namespaces).
func Scan(ctx context.Context, cs kubernetes.Interface, namespace string, o Options) (render.ScanResult, error) {
	s, err := cluster.Collect(ctx, cs, cluster.Options{Namespace: namespace})
	if err != nil {
		return render.ScanResult{}, err
	}
	// Scans stay fast: no per-container log calls.
	e := diagnose.New(s, diagnose.Options{Logs: false})
	scope := "namespace " + namespace
	if namespace == "" {
		scope = "all namespaces"
	}
	probs := e.Scan()
	if probs == nil {
		probs = []diagnose.Report{}
	}
	return render.ScanResult{
		Scope:    scope,
		Objects:  len(s.Pods) + len(s.Deployments) + len(s.Services) + len(s.PVCs) + len(s.Nodes),
		Problems: probs,
		Warnings: s.Warnings,
	}, nil
}
