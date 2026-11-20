// Package cli is the kubectl-why command line.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/pflag"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/EsmeAbha/kubectl-why/internal/app"
	"github.com/EsmeAbha/kubectl-why/internal/diagnose"
	"github.com/EsmeAbha/kubectl-why/internal/mcp"
	"github.com/EsmeAbha/kubectl-why/internal/render"
)

// Version is set at build time by GoReleaser (-ldflags "-X ...cli.Version=v1.2.3").
var Version = "dev"

// Exit codes.
const (
	ExitOK       = 0
	ExitFailure  = 1 // bad usage, cannot reach the cluster, object not found
	ExitProblems = 3 // only with --exit-code: error-level findings were found
)

// Env is the outside world, injectable for tests.
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// Color forces colour on or off; nil means "if stdout is a terminal and NO_COLOR is unset".
	Color *bool
	// NewClient builds a clientset from kubeconfig flags, and returns the namespace of the
	// current context.
	NewClient func(kubeconfig, context string) (kubernetes.Interface, string, error)
}

// DefaultClient loads the kubeconfig the way kubectl does ($KUBECONFIG, ~/.kube/config,
// or in-cluster).
func DefaultClient(kubeconfig, kctx string) (kubernetes.Interface, string, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: kctx})
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, "", err
	}
	cfg.UserAgent = "kubectl-why/" + Version
	cfg.QPS, cfg.Burst = 50, 100
	ns, _, err := cc.Namespace()
	if err != nil || ns == "" {
		ns = "default"
	}
	cs, err := kubernetes.NewForConfig(cfg)
	return cs, ns, err
}

const usage = `kubectl why: explains in plain English why a Kubernetes object is unhealthy, with the
evidence, the fix and the kubectl command that verifies it. Deterministic rules, no LLM.

Usage:
  kubectl why pod/<name>      [-n ns]    why a pod is Pending, crashing, not ready...
  kubectl why deploy/<name>   [-n ns]    why a rollout is stuck (and what its pods say)
  kubectl why svc/<name>      [-n ns]    why a Service has no endpoints
  kubectl why pvc/<name>      [-n ns]    why a claim is Pending
  kubectl why node/<name>                why a node is NotReady or under pressure
  kubectl why                 [-n ns]    one line per unhealthy object in the namespace
  kubectl why -A                         ... in every namespace
  kubectl why rules                      list every rule
  kubectl why mcp                        run as a read-only MCP server on stdio (for AI agents)

Flags:
`

// Run runs the command and returns the exit code.
func Run(ctx context.Context, args []string, env Env) int {
	if env.NewClient == nil {
		env.NewClient = DefaultClient
	}
	fs := pflag.NewFlagSet("kubectl-why", pflag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	var (
		namespace  = fs.StringP("namespace", "n", "", "namespace (default: the current context's)")
		allNS      = fs.BoolP("all-namespaces", "A", false, "scan every namespace")
		output     = fs.StringP("output", "o", "text", "output format: text or json")
		explain    = fs.Bool("explain", false, "show background for each finding and the full log excerpt")
		noColor    = fs.Bool("no-color", false, "disable colour (also: NO_COLOR=1)")
		logs       = fs.Bool("logs", true, "fetch the previous container's last log lines for crash findings")
		logLines   = fs.Int64("log-lines", 20, "how many log lines to fetch")
		exitCode   = fs.Bool("exit-code", false, fmt.Sprintf("exit %d when error-level problems are found (for CI)", ExitProblems))
		kubeconfig = fs.String("kubeconfig", "", "path to the kubeconfig file")
		kctx       = fs.String("context", "", "kubeconfig context to use")
		timeout    = fs.Duration("request-timeout", 30*time.Second, "timeout for the whole run")
		version    = fs.Bool("version", false, "print the version")
	)
	fs.Usage = func() {
		fmt.Fprint(env.Stderr, usage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return ExitOK
		}
		return ExitFailure
	}
	if *version {
		fmt.Fprintln(env.Stdout, "kubectl-why", Version)
		return ExitOK
	}
	rest := fs.Args()
	if len(rest) == 1 && rest[0] == "rules" {
		printRules(env.Stdout)
		return ExitOK
	}
	if len(rest) == 1 && rest[0] == "version" {
		fmt.Fprintln(env.Stdout, "kubectl-why", Version)
		return ExitOK
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(env.Stderr, "kubectl-why: "+format+"\n", a...)
		return ExitFailure
	}
	if *output != "text" && *output != "json" {
		return fail("--output must be text or json, not %q", *output)
	}

	cs, ctxNS, err := env.NewClient(*kubeconfig, *kctx)
	if err != nil {
		return fail("cannot load kubeconfig: %v", err)
	}
	if len(rest) == 1 && rest[0] == "mcp" {
		in := env.Stdin
		if in == nil {
			in = os.Stdin
		}
		srv := mcp.NewServer(cs, ctxNS, Version)
		if err := srv.Serve(ctx, in, env.Stdout); err != nil {
			return fail("mcp: %v", err)
		}
		return ExitOK
	}

	ns := *namespace
	if ns == "" {
		ns = ctxNS
	}
	color := !*noColor && os.Getenv("NO_COLOR") == "" && isTerminal(env.Stdout)
	if env.Color != nil {
		color = *env.Color && !*noColor
	}
	ro := render.Options{Color: color, Explain: *explain}

	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	if len(rest) == 0 {
		if *allNS {
			ns = ""
		}
		res, err := app.Scan(ctx, cs, ns, app.Options{})
		if err != nil {
			return fail("%v", err)
		}
		if *output == "json" {
			_ = render.JSON(env.Stdout, res)
		} else {
			render.Scan(env.Stdout, res, ro)
		}
		if *exitCode {
			for _, p := range res.Problems {
				if diagnose.Worst(p.Findings) == diagnose.Error {
					return ExitProblems
				}
			}
		}
		return ExitOK
	}
	if *allNS {
		return fail("--all-namespaces scans; it cannot be combined with a target")
	}
	t, err := app.ParseTarget(rest)
	if err != nil {
		return fail("%v", err)
	}
	res, err := app.Diagnose(ctx, cs, ns, t, app.Options{Logs: *logs, LogLines: *logLines})
	if err != nil {
		return fail("%v", err)
	}
	if *output == "json" {
		_ = render.JSON(env.Stdout, res)
	} else {
		render.Text(env.Stdout, res, ro)
	}
	if *exitCode && diagnose.Worst(res.Findings) == diagnose.Error {
		return ExitProblems
	}
	return ExitOK
}

func printRules(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "RULE\tKIND\tCATEGORY\tCHECKS")
	for _, r := range diagnose.Rules() {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.ID, r.Kind, r.Category, r.Title)
	}
	_ = tw.Flush()
	fmt.Fprintf(w, "\n%d rules.\n", len(diagnose.Rules()))
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && (st.Mode()&os.ModeCharDevice) != 0 && !strings.EqualFold(os.Getenv("TERM"), "dumb")
}
