// Package render prints findings as coloured text or JSON.
package render

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/fatih/color"

	"github.com/EsmeAbha/kubectl-why/internal/diagnose"
)

// Options control text output.
type Options struct {
	Color   bool
	Explain bool
}

type painter struct {
	red, yellow, blue, green, bold, dim, cyan func(a ...any) string
}

func newPainter(on bool) painter {
	mk := func(attrs ...color.Attribute) func(a ...any) string {
		c := color.New(attrs...)
		if on {
			c.EnableColor()
		} else {
			c.DisableColor()
		}
		return c.SprintFunc()
	}
	return painter{
		red: mk(color.FgRed, color.Bold), yellow: mk(color.FgYellow, color.Bold), blue: mk(color.FgBlue),
		green: mk(color.FgGreen, color.Bold), bold: mk(color.Bold), dim: mk(color.Faint), cyan: mk(color.FgCyan),
	}
}

func (p painter) sev(s diagnose.Severity) string {
	switch s {
	case diagnose.Error:
		return p.red("✗ error")
	case diagnose.Warning:
		return p.yellow("! warning")
	default:
		return p.blue("i info")
	}
}

// Result is the answer for one object, as printed and as JSON.
type Result struct {
	Object   diagnose.Ref       `json:"object"`
	Owner    string             `json:"owner,omitempty"`
	Healthy  bool               `json:"healthy"`
	Findings []diagnose.Finding `json:"findings"`
	Warnings []string           `json:"warnings,omitempty"`
}

// ScanResult is the answer for a namespace or the whole cluster.
type ScanResult struct {
	Scope    string            `json:"scope"`
	Objects  int               `json:"objectsChecked"`
	Problems []diagnose.Report `json:"problems"`
	Warnings []string          `json:"warnings,omitempty"`
}

// JSON writes v as indented JSON.
func JSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// Text prints one object's diagnosis.
func Text(w io.Writer, r Result, o Options) {
	p := newPainter(o.Color)
	head := p.bold(r.Object.Short())
	if r.Object.Namespace != "" {
		head += p.dim("  namespace " + r.Object.Namespace)
	}
	if r.Owner != "" {
		head += p.dim(", owned by " + r.Owner)
	}
	fmt.Fprintln(w, head)
	for _, wn := range r.Warnings {
		fmt.Fprintln(w, p.yellow("  ! ")+p.dim(wn))
	}
	if len(r.Findings) == 0 {
		fmt.Fprintln(w, p.green("  ✓ no problems found"))
		return
	}
	for _, f := range r.Findings {
		fmt.Fprintln(w)
		obj := ""
		if f.Object != r.Object {
			obj = p.bold(f.Object.Short()) + ": "
		}
		fmt.Fprintf(w, "%s  %s%s  %s\n", p.sev(f.Severity), obj, p.bold(f.Summary), p.dim("["+f.Rule+"]"))
		if len(f.AlsoAffects) > 0 {
			fmt.Fprintf(w, "   %s\n", p.dim("also affects: "+strings.Join(f.AlsoAffects, ", ")))
		}
		wrap(w, "   ", f.Cause, 96)
		section(w, p, "Evidence", f.Evidence, "• ")
		if f.Logs != nil {
			logs(w, p, f.Logs, o.Explain)
		}
		section(w, p, "Fix", f.Fix, "→ ")
		if len(f.Verify) > 0 {
			fmt.Fprintln(w, "   "+p.cyan("Verify"))
			for _, v := range f.Verify {
				fmt.Fprintln(w, "     $ "+v)
			}
		}
		if o.Explain && f.Explain != "" {
			fmt.Fprintln(w, "   "+p.cyan("Explain"))
			wrap(w, "     ", f.Explain, 94)
		}
	}
}

func section(w io.Writer, p painter, title string, items []string, bullet string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintln(w, "   "+p.cyan(title))
	for _, it := range items {
		fmt.Fprintln(w, "     "+bullet+it)
	}
}

func logs(w io.Writer, p painter, l *diagnose.LogExcerpt, explain bool) {
	which := "current"
	if l.Previous {
		which = "previous"
	}
	fmt.Fprintf(w, "   %s\n", p.cyan(fmt.Sprintf("Last log lines (%s instance of %q)", which, l.Container)))
	if l.Error != "" {
		fmt.Fprintln(w, "     "+p.dim("logs unavailable: "+l.Error))
		return
	}
	lines := l.Lines
	if !explain && len(lines) > 10 {
		lines = lines[len(lines)-10:]
	}
	if len(lines) == 0 {
		fmt.Fprintln(w, "     "+p.dim("(empty)"))
	}
	for _, ln := range lines {
		t := truncate(ln.Text, 160)
		if ln.Highlight {
			fmt.Fprintln(w, "     "+p.red("▶ ")+p.red(t))
		} else {
			fmt.Fprintln(w, "     "+p.dim("│ "+t))
		}
	}
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

func wrap(w io.Writer, indent, s string, width int) {
	if s == "" {
		return
	}
	line := ""
	for _, word := range strings.Fields(s) {
		if line != "" && len(line)+1+len(word) > width {
			fmt.Fprintln(w, indent+line)
			line = word
			continue
		}
		if line == "" {
			line = word
		} else {
			line += " " + word
		}
	}
	if line != "" {
		fmt.Fprintln(w, indent+line)
	}
}

// Scan prints one line per unhealthy object.
func Scan(w io.Writer, r ScanResult, o Options) {
	p := newPainter(o.Color)
	for _, wn := range r.Warnings {
		fmt.Fprintln(w, p.yellow("! ")+p.dim(wn))
	}
	if len(r.Problems) == 0 {
		fmt.Fprintf(w, "%s %d objects checked in %s, no problems found\n", p.green("✓"), r.Objects, r.Scope)
		return
	}
	nsW, objW := len("NAMESPACE"), len("OBJECT")
	for _, pr := range r.Problems {
		nsW = max(nsW, len(pr.Object.Namespace))
		objW = max(objW, len(pr.Object.Short()))
	}
	fmt.Fprintf(w, "%-*s  %-*s  %-9s  %s\n", nsW, "NAMESPACE", objW, "OBJECT", "SEVERITY", "WHY")
	for _, pr := range r.Problems {
		f := pr.Findings[0]
		ns := pr.Object.Namespace
		if ns == "" {
			ns = "-"
		}
		sev := fmt.Sprintf("%-9s", string(f.Severity))
		switch f.Severity {
		case diagnose.Error:
			sev = p.red(sev)
		case diagnose.Warning:
			sev = p.yellow(sev)
		}
		more := ""
		if n := len(pr.Findings) - 1; n > 0 {
			more = p.dim(fmt.Sprintf(" (+%d more)", n))
		}
		fmt.Fprintf(w, "%-*s  %-*s  %s  %s%s\n", nsW, ns, objW, pr.Object.Short(), sev, truncate(f.Summary, 110), more)
	}
	fmt.Fprintf(w, "\n%d of %d objects in %s have problems. Run `kubectl why <object> -n <namespace>` for evidence and fixes.\n", len(r.Problems), r.Objects, r.Scope)
}
