// Command kubectl-why is a kubectl plugin: `kubectl why pod/x` explains why x is unhealthy.
package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/mattn/go-colorable"

	"github.com/EsmeAbha/kubectl-why/internal/cli"
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	env := cli.Env{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	// MCP speaks JSON-RPC on stdout, which must stay byte-exact; everywhere else the
	// colorable wrapper makes ANSI colours work on older Windows consoles.
	if len(os.Args) < 2 || os.Args[len(os.Args)-1] != "mcp" {
		if f, ok := colorableStdout(); ok {
			env.Stdout = f
			on := true
			env.Color = &on
		}
	}
	return cli.Run(ctx, os.Args[1:], env)
}

// colorableStdout returns a colour-capable stdout when it is a terminal and NO_COLOR is unset.
func colorableStdout() (w *colorWriter, ok bool) {
	if os.Getenv("NO_COLOR") != "" {
		return nil, false
	}
	st, err := os.Stdout.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return nil, false
	}
	return &colorWriter{colorable.NewColorableStdout()}, true
}

type colorWriter struct {
	w interface{ Write([]byte) (int, error) }
}

func (c *colorWriter) Write(b []byte) (int, error) { return c.w.Write(b) }
