// Package mcp serves kubectl-why's diagnoses to AI agents over the Model Context Protocol,
// on stdio (newline-delimited JSON-RPC 2.0).
//
// The server is read-only by construction: its tools only call the same collector as the
// CLI, which issues list and get requests (plus GET pods/log). It never creates, updates,
// patches or deletes anything, and every tool is annotated readOnlyHint=true. Run it under
// a kubeconfig whose RBAC is read-only to make that a guarantee rather than a promise
// (docs/rbac-readonly.yaml).
//
// It is "dual-era": it answers the 2026-07-28 stateless protocol (server/discover and
// per-request _meta) and the earlier initialize handshake (2024-11-05 to 2025-11-25),
// because most agents in use today still speak the older one.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/EsmeAbha/kubectl-why/internal/app"
	"github.com/EsmeAbha/kubectl-why/internal/diagnose"
)

// Protocol versions this server speaks.
const (
	ModernVersion = "2026-07-28"
	LatestLegacy  = "2025-11-25"
)

var (
	modernVersions = []string{ModernVersion}
	legacyVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}
)

const instructions = `kubectl-why diagnoses unhealthy Kubernetes objects with deterministic rules and returns structured findings: cause, evidence (exact fields and events), fix, and the kubectl command that verifies it. All tools are read-only.
Use "scan" first to find what is broken in a namespace (or all namespaces), then "diagnose" on a specific object such as pod/<name> or deploy/<name>. Quote the evidence and the verify command to the user; do not invent causes that are not in the findings.`

// Server is an MCP server bound to one cluster.
type Server struct {
	cs        kubernetes.Interface
	defaultNS string
	version   string
	// Timeout bounds each tool call.
	Timeout time.Duration
}

// NewServer returns a server that answers for cs. defaultNS is used when a tool call
// does not give a namespace (the kubeconfig context's namespace).
func NewServer(cs kubernetes.Interface, defaultNS, version string) *Server {
	return &Server{cs: cs, defaultNS: defaultNS, version: version, Timeout: 60 * time.Second}
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve reads requests from in and writes responses to out until in is closed or ctx is
// cancelled. Requests are answered one at a time, in order.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	r := bufio.NewReaderSize(in, 1<<16)
	var mu sync.Mutex
	write := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		_, err = out.Write(append(b, '\n'))
		return err
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if resp := s.handle(ctx, line); resp != nil {
				if werr := write(resp); werr != nil {
					return werr
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (s *Server) handle(ctx context.Context, line []byte) *response {
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		return &response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: " + err.Error()}}
	}
	if len(req.ID) == 0 {
		return nil // a notification (notifications/initialized, cancelled...): no reply
	}
	reply := func(result any) *response { return &response{JSONRPC: "2.0", ID: req.ID, Result: result} }
	fail := func(code int, msg string, data any) *response {
		return &response{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: code, Message: msg, Data: data}}
	}

	var meta struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	_ = json.Unmarshal(req.Params, &meta)
	modern := false
	if raw, ok := meta.Meta["io.modelcontextprotocol/protocolVersion"]; ok {
		var v string
		_ = json.Unmarshal(raw, &v)
		if !contains(modernVersions, v) {
			return fail(-32022, "Unsupported protocol version", map[string]any{
				"supported": append(append([]string{}, modernVersions...), legacyVersions...), "requested": v})
		}
		modern = true
	}
	complete := func(m map[string]any) map[string]any {
		if modern {
			m["resultType"] = "complete"
		}
		return m
	}

	switch req.Method {
	case "server/discover":
		return reply(map[string]any{
			"resultType":        "complete",
			"supportedVersions": append(append([]string{}, modernVersions...), legacyVersions...),
			"capabilities":      map[string]any{"tools": map[string]any{}},
			"_meta":             map[string]any{"io.modelcontextprotocol/serverInfo": s.info()},
			"instructions":      instructions,
		})
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		v := LatestLegacy
		if contains(legacyVersions, p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		return reply(map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      s.info(),
			"instructions":    instructions,
		})
	case "ping":
		return reply(complete(map[string]any{}))
	case "tools/list":
		return reply(complete(map[string]any{"tools": tools()}))
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(-32602, "invalid params: "+err.Error(), nil)
		}
		result, known := s.call(ctx, p.Name, p.Arguments)
		if !known {
			return fail(-32602, "Unknown tool: "+p.Name, nil)
		}
		return reply(complete(result))
	default:
		return fail(-32601, "Method not found: "+req.Method, nil)
	}
}

func (s *Server) info() map[string]any {
	return map[string]any{"name": "kubectl-why", "title": "kubectl why", "version": s.version}
}

var readOnly = map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}

func tools() []map[string]any {
	ann := func(title string) map[string]any {
		m := map[string]any{"title": title}
		for k, v := range readOnly {
			m[k] = v
		}
		return m
	}
	return []map[string]any{
		{
			"name":        "scan",
			"title":       "Scan for unhealthy objects",
			"description": "List every unhealthy pod, deployment, service, PVC and node in a namespace (or all namespaces), each with its findings. Read-only.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"namespace":     map[string]any{"type": "string", "description": "Namespace to scan. Defaults to the kubeconfig context's namespace."},
					"allNamespaces": map[string]any{"type": "boolean", "description": "Scan every namespace (ignores namespace)."},
				},
				"additionalProperties": false,
			},
			"annotations": ann("Scan for unhealthy objects"),
		},
		{
			"name":        "diagnose",
			"title":       "Explain why an object is unhealthy",
			"description": "Explain why one object is unhealthy: cause, evidence (exact fields and events), fix and the kubectl command that verifies it. For crash findings it includes the last log lines of the previous container. Read-only.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target":    map[string]any{"type": "string", "description": "kind/name: pod/<name>, deploy/<name>, svc/<name>, pvc/<name> or node/<name>."},
					"namespace": map[string]any{"type": "string", "description": "Namespace of the object (ignored for nodes). Defaults to the kubeconfig context's namespace."},
				},
				"required":             []string{"target"},
				"additionalProperties": false,
			},
			"annotations": ann("Explain why an object is unhealthy"),
		},
		{
			"name":        "list_rules",
			"title":       "List diagnosis rules",
			"description": "List every rule kubectl-why can report, with the kind it applies to. Does not contact the cluster.",
			"inputSchema": map[string]any{"type": "object", "additionalProperties": false},
			"annotations": ann("List diagnosis rules"),
		},
	}
}

func toolError(msg string) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": msg}}, "isError": true}
}

func toolResult(v any) map[string]any {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolError("cannot encode result: " + err.Error())
	}
	var structured any
	_ = json.Unmarshal(b, &structured)
	return map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}, "structuredContent": structured, "isError": false}
}

func (s *Server) call(ctx context.Context, name string, raw json.RawMessage) (map[string]any, bool) {
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	switch name {
	case "list_rules":
		type rule struct {
			ID, Kind, Category, Title string
		}
		var out []rule
		for _, r := range diagnose.Rules() {
			out = append(out, rule{r.ID, r.Kind, r.Category, r.Title})
		}
		return toolResult(map[string]any{"count": len(out), "rules": out}), true
	case "scan":
		var a struct {
			Namespace     string `json:"namespace"`
			AllNamespaces bool   `json:"allNamespaces"`
		}
		if err := strictDecode(raw, &a); err != nil {
			return toolError("invalid arguments: " + err.Error()), true
		}
		ns := a.Namespace
		if ns == "" {
			ns = s.defaultNS
		}
		if a.AllNamespaces {
			ns = ""
		}
		res, err := app.Scan(ctx, s.cs, ns, app.Options{})
		if err != nil {
			return toolError(err.Error()), true
		}
		return toolResult(res), true
	case "diagnose":
		var a struct {
			Target    string `json:"target"`
			Namespace string `json:"namespace"`
		}
		if err := strictDecode(raw, &a); err != nil {
			return toolError("invalid arguments: " + err.Error()), true
		}
		t, err := app.ParseTarget([]string{a.Target})
		if err != nil {
			return toolError(err.Error()), true
		}
		ns := a.Namespace
		if ns == "" {
			ns = s.defaultNS
		}
		res, err := app.Diagnose(ctx, s.cs, ns, t, app.Options{Logs: true, LogLines: 20})
		if err != nil {
			return toolError(err.Error()), true
		}
		return toolResult(res), true
	}
	return nil, false
}

func strictDecode(raw json.RawMessage, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%w", err)
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
