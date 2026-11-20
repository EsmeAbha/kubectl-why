package integration

import (
	"bufio"
	"encoding/json"
	"os"
	"sort"
	"testing"
)

// TestAuditLogShowsOnlyReads runs last (files are compiled in name order) and reads the API
// server's audit log: every request kubectl-why made, through the CLI and the MCP server,
// must be a get, list or watch.
func TestAuditLogShowsOnlyReads(t *testing.T) {
	requireEnvtest(t)
	f, err := os.Open(auditLog)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	verbs := map[string]int{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var ev struct {
			Stage string `json:"stage"`
			Verb  string `json:"verb"`
			User  struct {
				Username string `json:"username"`
			} `json:"user"`
			ObjectRef struct {
				Resource, Subresource string
			} `json:"objectRef"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.User.Username != readerUser || ev.Stage != "ResponseComplete" {
			continue
		}
		verbs[ev.Verb]++
		switch ev.Verb {
		case "get", "list", "watch":
		default:
			if ev.ObjectRef.Resource == "configmaps" && ev.Verb == "create" {
				continue // TestReaderCannotWrite's deliberate, forbidden attempt
			}
			t.Errorf("kubectl-why issued %s on %s/%s", ev.Verb, ev.ObjectRef.Resource, ev.ObjectRef.Subresource)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if verbs["list"] == 0 {
		t.Fatalf("no requests from %s in the audit log: is auditing on?", readerUser)
	}
	keys := make([]string, 0, len(verbs))
	for k := range verbs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Logf("audit: %s x%d", k, verbs[k])
	}
}
