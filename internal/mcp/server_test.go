package mcp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/EsmeAbha/kubectl-why/internal/mcp"
)

// Client is a minimal MCP client over a pair of pipes: it writes newline-delimited
// JSON-RPC requests to the server's stdin and reads responses from its stdout, exactly as
// an agent does with `kubectl-why mcp`. It is exported for the envtest suite.
type Client struct {
	t   testing.TB
	in  io.WriteCloser
	out *bufio.Reader
	id  int
}

// Start runs a server for cs in a goroutine and returns a client connected to it.
func Start(t testing.TB, cs kubernetes.Interface, ns string) *Client {
	sr, cw := io.Pipe()
	cr, sw := io.Pipe()
	srv := mcp.NewServer(cs, ns, "test")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(context.Background(), sr, sw)
		_ = sw.Close()
	}()
	t.Cleanup(func() { _ = cw.Close(); <-done })
	return &Client{t: t, in: cw, out: bufio.NewReader(cr)}
}

// Call sends a request and returns the raw response object.
func (c *Client) Call(method string, params any) map[string]any {
	c.t.Helper()
	c.id++
	req := map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method}
	if params != nil {
		req["params"] = params
	}
	b, _ := json.Marshal(req)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatal(err)
	}
	line, err := c.out.ReadBytes('\n')
	if err != nil {
		c.t.Fatal(err)
	}
	var resp map[string]any
	if err := json.Unmarshal(line, &resp); err != nil {
		c.t.Fatalf("server wrote a non-JSON line: %q", line)
	}
	if id, _ := resp["id"].(float64); int(id) != c.id {
		c.t.Fatalf("response id %v, want %d", resp["id"], c.id)
	}
	return resp
}

// Notify sends a notification (no response expected).
func (c *Client) Notify(method string) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	_, _ = c.in.Write(append(b, '\n'))
}

// Tool calls a tool and returns its structuredContent and whether it was an error.
func (c *Client) Tool(name string, args map[string]any) (map[string]any, bool, string) {
	c.t.Helper()
	resp := c.Call("tools/call", map[string]any{"name": name, "arguments": args})
	res, ok := resp["result"].(map[string]any)
	if !ok {
		c.t.Fatalf("tools/call %s: no result: %v", name, resp)
	}
	isErr, _ := res["isError"].(bool)
	text := ""
	if content, _ := res["content"].([]any); len(content) > 0 {
		text, _ = content[0].(map[string]any)["text"].(string)
	}
	sc, _ := res["structuredContent"].(map[string]any)
	return sc, isErr, text
}

func load(t *testing.T, files ...string) *fake.Clientset {
	var objs []runtime.Object
	for _, name := range files {
		b, err := os.ReadFile(filepath.Join("..", "diagnose", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(b)))
		for {
			doc, err := r.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if len(bytes.TrimSpace(doc)) == 0 {
				continue
			}
			obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(doc, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			objs = append(objs, obj)
		}
	}
	return fake.NewClientset(objs...)
}

func TestLegacyHandshakeAndTools(t *testing.T) {
	cs := load(t, "services.yaml", "crashes.yaml")
	c := Start(t, cs, "shop")

	init := c.Call("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"}})
	r := init["result"].(map[string]any)
	if r["protocolVersion"] != "2025-06-18" {
		t.Errorf("server must echo a supported legacy version, got %v", r["protocolVersion"])
	}
	c.Notify("notifications/initialized")

	tl := c.Call("tools/list", nil)["result"].(map[string]any)["tools"].([]any)
	if len(tl) != 3 {
		t.Fatalf("want 3 tools, got %d", len(tl))
	}
	for _, x := range tl {
		tool := x.(map[string]any)
		ann := tool["annotations"].(map[string]any)
		if ann["readOnlyHint"] != true || ann["destructiveHint"] != false {
			t.Errorf("tool %v must be annotated read-only and non-destructive: %v", tool["name"], ann)
		}
	}

	sc, isErr, _ := c.Tool("diagnose", map[string]any{"target": "pod/checkout-6b7d9c-4tq8z"})
	if isErr {
		t.Fatalf("diagnose failed: %v", sc)
	}
	findings := sc["findings"].([]any)
	f0 := findings[0].(map[string]any)
	if f0["rule"] != "crash-loop" || !strings.Contains(f0["summary"].(string), "application error (code 1)") {
		t.Errorf("unexpected first finding: %v", f0)
	}
	if f0["verify"] == nil || f0["evidence"] == nil || f0["fix"] == nil {
		t.Errorf("finding must carry evidence, fix and verify: %v", f0)
	}

	sc, _, _ = c.Tool("scan", map[string]any{"namespace": "shop"})
	if n := len(sc["problems"].([]any)); n < 4 {
		t.Errorf("scan found %d problems, want at least 4", n)
	}

	_, isErr, text := c.Tool("diagnose", map[string]any{"target": "pod/does-not-exist"})
	if !isErr || !strings.Contains(text, "not found") {
		t.Errorf("unknown pod should be a tool error, got isError=%v %q", isErr, text)
	}
	_, isErr, text = c.Tool("diagnose", map[string]any{"target": "pod/x", "force": true})
	if !isErr || !strings.Contains(text, "unknown field") {
		t.Errorf("unknown arguments must be rejected: %q", text)
	}
	if e := c.Call("tools/call", map[string]any{"name": "delete_pod", "arguments": map[string]any{}})["error"]; e == nil {
		t.Errorf("unknown tool must be a protocol error")
	}

	for _, a := range cs.Actions() {
		if v := a.GetVerb(); v != "list" && v != "get" {
			t.Errorf("MCP server issued %s on %s: it must be read-only", v, a.GetResource().Resource)
		}
	}
}

func TestModernProtocol(t *testing.T) {
	c := Start(t, load(t, "services.yaml"), "shop")
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": mcp.ModernVersion, "io.modelcontextprotocol/clientInfo": map[string]any{"name": "t", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}

	d := c.Call("server/discover", map[string]any{"_meta": meta})["result"].(map[string]any)
	if d["resultType"] != "complete" || !strings.Contains(strings.Join(toStrings(d["supportedVersions"]), ","), mcp.ModernVersion) {
		t.Errorf("bad discover result: %v", d)
	}
	// No initialize: modern requests are stateless.
	res := c.Call("tools/call", map[string]any{"_meta": meta, "name": "diagnose", "arguments": map[string]any{"target": "svc/frontend"}})["result"].(map[string]any)
	if res["resultType"] != "complete" || res["isError"] != false {
		t.Errorf("bad modern tool result: %v", res)
	}
	bad := map[string]any{"io.modelcontextprotocol/protocolVersion": "1900-01-01"}
	e := c.Call("tools/list", map[string]any{"_meta": bad})["error"].(map[string]any)
	if e["code"].(float64) != -32022 {
		t.Errorf("unsupported version must give -32022, got %v", e)
	}
	if c.Call("no/such/method", nil)["error"] == nil {
		t.Errorf("unknown method must be an error")
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}
