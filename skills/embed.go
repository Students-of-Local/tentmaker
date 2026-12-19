// Package skills embeds Tentmaker's bundled agent skills (tentmaker,
// tentmaker-ci, cut-bs-tests, great-prs) into the binary so users and agents
// can list and install them offline in one command.
package skills

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Students-of-Local/tentmaker/internal/config"
)

//go:embed */SKILL.md
var bundle embed.FS

// Skill is one bundled SKILL.md document.
type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     []byte `json:"-"`
}

// List returns every bundled skill, sorted by name.
func List() ([]Skill, error) {
	matches, err := fs.Glob(bundle, "*/SKILL.md")
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	out := make([]Skill, 0, len(matches))
	for _, m := range matches {
		data, err := bundle.ReadFile(m)
		if err != nil {
			return nil, err
		}
		dir := path.Dir(m)
		name, desc := parseFrontmatter(string(data))
		if name == "" {
			name = dir
		}
		out = append(out, Skill{Name: name, Description: desc, Content: data})
	}
	return out, nil
}

// Install writes the selected skills (or the default set when names is
// empty) into destDir/<name>/SKILL.md using atomic writes, returning the
// written file paths.
func Install(destDir string, names []string) ([]string, error) {
	all, err := List()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]Skill, len(all))
	for _, s := range all {
		byName[s.Name] = s
	}
	var chosen []Skill
	if len(names) == 0 {
		for _, s := range all {
			if s.Name != "tentmaker-lite" {
				chosen = append(chosen, s)
			}
		}
	} else {
		seen := map[string]bool{}
		for _, n := range names {
			s, ok := byName[n]
			if !ok {
				avail := make([]string, 0, len(all))
				for _, a := range all {
					avail = append(avail, a.Name)
				}
				return nil, fmt.Errorf("unknown skill %q (available: %s)", n, strings.Join(avail, ", "))
			}
			if !seen[n] {
				seen[n] = true
				chosen = append(chosen, s)
			}
		}
	}
	written := make([]string, 0, len(chosen))
	for _, s := range chosen {
		dir := filepath.Join(destDir, s.Name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		dst := filepath.Join(dir, "SKILL.md")
		if err := config.WriteAtomic(dst, s.Content, 0o644); err != nil {
			return nil, err
		}
		written = append(written, dst)
	}
	return written, nil
}

func parseFrontmatter(doc string) (name, desc string) {
	if !strings.HasPrefix(doc, "---\n") && !strings.HasPrefix(doc, "---\r\n") {
		return "", ""
	}
	lines := strings.Split(doc, "\n")
	var descLines []string
	inDesc := false
	for i := 1; i < len(lines); i++ {
		raw := strings.TrimRight(lines[i], "\r")
		if raw == "---" {
			break
		}
		if inDesc {
			if strings.HasPrefix(raw, "  ") || strings.HasPrefix(raw, "\t") {
				descLines = append(descLines, strings.TrimSpace(raw))
				continue
			}
			inDesc = false
		}
		if v, ok := strings.CutPrefix(raw, "name:"); ok {
			name = strings.Trim(strings.TrimSpace(v), `"'`)
		} else if v, ok := strings.CutPrefix(raw, "description:"); ok {
			v = strings.TrimSpace(v)
			if v == ">-" || v == ">" || v == "|" || v == "|-" {
				inDesc = true
			} else {
				desc = strings.Trim(v, `"'`)
			}
		}
	}
	if desc == "" && len(descLines) > 0 {
		desc = strings.Join(descLines, " ")
	}
	return name, desc
}
