package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Students-of-Local/tentmaker/skills"
)

func TestSkillsListAndInstall(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	code := Run(f.env, []string{"skills", "list", "--json"})
	if code != ExitOK {
		t.Fatalf("skills list exit = %d, err=%s", code, f.stderr.String())
	}
	var out struct {
		Skills []skills.Skill `json:"skills"`
	}
	if err := json.Unmarshal(f.stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, f.stdout.String())
	}
	got := map[string]string{}
	for _, s := range out.Skills {
		got[s.Name] = s.Description
		if strings.ContainsAny(s.Description, "\u2013\u2014") {
			t.Errorf("skill %s description has em/en dash: %q", s.Name, s.Description)
		}
	}
	for _, want := range []string{"tentmaker", "tentmaker-ci", "cut-bs-tests", "great-prs"} {
		if got[want] == "" {
			t.Fatalf("missing bundled skill %q in %+v", want, out.Skills)
		}
	}

	dest := t.TempDir()
	f2 := newFixture(t)
	code = Run(f2.env, []string{"skills", "install", "--dir", dest, "--json"})
	if code != ExitOK {
		t.Fatalf("skills install exit = %d, out=%s err=%s", code, f2.stdout.String(), f2.stderr.String())
	}
	for _, want := range []string{"tentmaker", "tentmaker-ci", "cut-bs-tests", "great-prs"} {
		p := filepath.Join(dest, want, "SKILL.md")
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("expected installed skill at %s: %v", p, err)
		}
		if !strings.Contains(string(data), "name: "+want) {
			t.Errorf("%s missing frontmatter name %s", p, want)
		}
		if strings.ContainsAny(string(data), "\u2013\u2014") {
			t.Errorf("%s contains em/en dash", p)
		}
	}
}

func TestSkillsInstallValidationErrors(t *testing.T) {
	t.Parallel()
	dest := t.TempDir()
	cases := [][]string{
		{"skills", "install", "--dir", dest, "--skill", "does-not-exist", "--json"},
		{"skills", "install", "--agent", "bogus", "--json"},
		{"skills", "install", "--agent", "claude", "--dir", dest, "--json"},
		{"skills", "install", "--dir", "", "--json"},
		{"skills", "install", "--agent", "", "--json"},
		{"skills", "install", "codex", "--json"},
		{"skills", "list", "extra", "--json"},
		{"skills", "bogus", "--json"},
	}
	for _, argv := range cases {
		f := newFixture(t)
		code := Run(f.env, argv)
		if code != ExitUsage {
			t.Errorf("Run(%v) exit = %d, want ExitUsage (2); out=%s", argv, code, f.stdout.String())
		}
	}
}
