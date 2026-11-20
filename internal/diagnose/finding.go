// Package diagnose turns a cluster.Snapshot into findings: what is wrong with an object,
// the evidence for it, how to fix it and the kubectl command that verifies it.
//
// Every rule is deterministic. The same snapshot always gives the same findings, and
// each finding points at the specific fields and events it was derived from.
package diagnose

import "sort"

// Severity orders findings. Error means "this is why it is broken", Warning means "this
// will break or is degraded", Info is context.
type Severity string

const (
	Error   Severity = "error"
	Warning Severity = "warning"
	Info    Severity = "info"
)

func (s Severity) rank() int {
	switch s {
	case Error:
		return 0
	case Warning:
		return 1
	default:
		return 2
	}
}

// Ref names a Kubernetes object.
type Ref struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// Short is the kubectl-style "pod/name" form.
func (r Ref) Short() string {
	return shortKind(r.Kind) + "/" + r.Name
}

func shortKind(k string) string {
	switch k {
	case "Pod":
		return "pod"
	case "Deployment":
		return "deploy"
	case "Service":
		return "svc"
	case "PersistentVolumeClaim":
		return "pvc"
	case "Node":
		return "node"
	case "ReplicaSet":
		return "rs"
	default:
		return k
	}
}

// Finding is one diagnosis.
type Finding struct {
	Rule     string   `json:"rule"`
	Severity Severity `json:"severity"`
	Object   Ref      `json:"object"`
	// Summary is the one-line answer, shown in scans.
	Summary string `json:"summary"`
	// Cause explains what is going on, in a sentence or two.
	Cause string `json:"cause"`
	// Evidence lists the exact fields and events the finding is based on.
	Evidence []string `json:"evidence"`
	Fix      []string `json:"fix"`
	// Verify are kubectl commands that show the evidence for yourself.
	Verify []string `json:"verify"`
	// Explain is background shown with --explain.
	Explain string `json:"explain,omitempty"`
	// Logs are the last log lines of the failing container, when relevant.
	Logs *LogExcerpt `json:"logs,omitempty"`
	// AlsoAffects lists other objects with the same finding (a Deployment's pods).
	AlsoAffects []string `json:"alsoAffects,omitempty"`
}

// LogExcerpt is the tail of a container log with the lines that look like errors marked.
type LogExcerpt struct {
	Container string    `json:"container"`
	Previous  bool      `json:"previous"`
	Lines     []LogLine `json:"lines,omitempty"`
	Error     string    `json:"error,omitempty"`
}

// LogLine is one log line.
type LogLine struct {
	Text      string `json:"text"`
	Highlight bool   `json:"highlight,omitempty"`
}

// SortFindings orders by severity, then object, then rule, so output is stable.
func SortFindings(fs []Finding) {
	sort.SliceStable(fs, func(i, j int) bool {
		a, b := fs[i], fs[j]
		if a.Severity.rank() != b.Severity.rank() {
			return a.Severity.rank() < b.Severity.rank()
		}
		if a.Object != b.Object {
			return a.Object.Short() < b.Object.Short()
		}
		return a.Rule < b.Rule
	})
}

// Worst returns the most severe level in fs, or "" if fs is empty.
func Worst(fs []Finding) Severity {
	var w Severity
	for _, f := range fs {
		if w == "" || f.Severity.rank() < w.rank() {
			w = f.Severity
		}
	}
	return w
}
