// Package hack holds repository checks that are not about the Go code itself.
package hack

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/EsmeAbha/kubectl-why/internal/diagnose"
)

const root = ".."

func frontmatter(t *testing.T, path string) (map[string]any, string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		t.Fatal(err)
	}
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		t.Fatalf("%s: must start with YAML frontmatter", path)
	}
	end := strings.Index(s[4:], "\n---\n")
	if end < 0 {
		t.Fatalf("%s: unterminated frontmatter", path)
	}
	var fm map[string]any
	if err := yaml.Unmarshal([]byte(s[4:4+end]), &fm); err != nil {
		t.Fatalf("%s: frontmatter: %v", path, err)
	}
	return fm, s[4+end+5:]
}

// The Agent Skills specification (agentskills.io/specification): name 1-64 chars of
// lowercase letters, digits and single hyphens, matching the directory; description
// 1-1024 chars; compatibility at most 500; metadata string to string.
func TestSkillFollowsAgentSkillsSpec(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join(root, "skills", "*", "SKILL.md"))
	if err != nil || len(dirs) == 0 {
		t.Fatal("no skills found")
	}
	nameRE := regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	for _, p := range dirs {
		rel, _ := filepath.Rel(root, p)
		fm, body := frontmatter(t, rel)
		name, _ := fm["name"].(string)
		dir := filepath.Base(filepath.Dir(p))
		if !nameRE.MatchString(name) || len(name) > 64 || name != dir {
			t.Errorf("%s: name %q must be lowercase-hyphenated, <=64 chars and equal the directory %q", rel, name, dir)
		}
		desc, _ := fm["description"].(string)
		if desc == "" || len(desc) > 1024 {
			t.Errorf("%s: description must be 1-1024 chars, is %d", rel, len(desc))
		}
		if c, ok := fm["compatibility"].(string); ok && (c == "" || len(c) > 500) {
			t.Errorf("%s: compatibility must be 1-500 chars", rel)
		}
		if m, ok := fm["metadata"].(map[string]any); ok {
			for k, v := range m {
				if _, ok := v.(string); !ok {
					t.Errorf("%s: metadata.%s must be a string", rel, k)
				}
			}
		}
		for k := range fm {
			switch k {
			case "name", "description", "license", "compatibility", "metadata", "allowed-tools":
			default:
				t.Errorf("%s: unknown frontmatter field %q", rel, k)
			}
		}
		if n := strings.Count(body, "\n"); n > 500 {
			t.Errorf("%s: keep SKILL.md under 500 lines (has %d)", rel, n)
		}
	}
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return m
}

// Claude Code plugin manifest and marketplace (code.claude.com/docs/en/plugins-reference,
// /plugin-marketplaces): name is kebab-case, entry name equals manifest name, relative
// sources start with ./, the MCP server runs the read-only `kubectl-why mcp`.
func TestClaudePluginAndMarketplace(t *testing.T) {
	kebab := regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	p := readJSON(t, ".claude-plugin/plugin.json")
	name, _ := p["name"].(string)
	if !kebab.MatchString(name) {
		t.Errorf("plugin name %q must be kebab-case", name)
	}
	for _, k := range []string{"version", "description", "author"} {
		if p[k] == nil {
			t.Errorf("plugin.json: %s is recommended and missing", k)
		}
	}
	if a, _ := p["author"].(map[string]any); a["name"] == nil {
		t.Errorf("plugin.json: author.name is required")
	}
	srv, _ := p["mcpServers"].(map[string]any)["kubectl-why"].(map[string]any)
	if srv["command"] != "kubectl-why" || len(srv["args"].([]any)) != 1 || srv["args"].([]any)[0] != "mcp" {
		t.Errorf("plugin.json: MCP server must run `kubectl-why mcp`: %v", srv)
	}

	m := readJSON(t, ".claude-plugin/marketplace.json")
	if m["name"] == nil || m["owner"] == nil {
		t.Errorf("marketplace.json: name and owner are required")
	}
	plugins, _ := m["plugins"].([]any)
	if len(plugins) != 1 {
		t.Fatalf("marketplace.json: want 1 plugin, got %d", len(plugins))
	}
	e := plugins[0].(map[string]any)
	if e["name"] != name {
		t.Errorf("marketplace entry name %v must equal plugin.json name %q", e["name"], name)
	}
	if src, _ := e["source"].(string); !strings.HasPrefix(src, "./") || strings.Contains(src, "..") {
		t.Errorf("marketplace source %q must be a ./ path without ..", src)
	}

	fm, body := frontmatter(t, "commands/why.md")
	if fm["description"] == nil || !strings.Contains(body, "$ARGUMENTS") {
		t.Errorf("commands/why.md: needs a description and must use $ARGUMENTS")
	}
	// The command may only pre-approve read-only kubectl commands.
	tools, _ := fm["allowed-tools"].(string)
	for _, verb := range []string{"apply", "delete", "patch", "edit", "scale", "set", "create", "Bash(kubectl:*)"} {
		if strings.Contains(tools, "kubectl "+verb) || strings.Contains(tools, verb+")") {
			t.Errorf("commands/why.md pre-approves a mutating command: %s", verb)
		}
	}
}

// The GitHub description must fit GitHub's 350-character limit, and the description and
// the README must quote the real rule count.
func TestGitHubDescription(t *testing.T) {
	want := fmt.Sprintf("%d rules", len(diagnose.Rules()))
	b, err := os.ReadFile(filepath.Join(root, "docs", "github-description.txt"))
	if err != nil {
		t.Fatal(err)
	}
	d := strings.TrimSpace(string(b))
	if n := len([]rune(d)); n > 350 {
		t.Errorf("description is %d characters, GitHub allows 350", n)
	}
	if !strings.Contains(d, want) {
		t.Errorf("description must quote the real rule count (%s): %q", want, d)
	}
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), want) {
		t.Errorf("README must quote the real rule count (%s)", want)
	}
}
