package cli

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/Students-of-Local/tentmaker/skills"
)

const usageSkills = `tentmaker skills list [--json]
tentmaker skills install [--agent claude|gemini|codex|cursor|opencode|all] [--dir DIR] [--skill NAME]... [--json]

List or install Tentmaker's bundled agent skills (tentmaker, tentmaker-ci,
cut-bs-tests, great-prs, and the opt-in tentmaker-lite) offline from this binary. Needs no root.`

func (a *app) cmdSkills(args []string) (any, error) {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(a.env.Stdout, usageSkills)
		return nil, nil
	}
	switch args[0] {
	case "list":
		return a.cmdSkillsList(args[1:])
	case "install":
		return a.cmdSkillsInstall(args[1:])
	default:
		return nil, &cliError{code: ExitUsage, msg: fmt.Sprintf("unknown skills subcommand %q", args[0]), fix: "run: tentmaker skills list or tentmaker skills install"}
	}
}

func (a *app) cmdSkillsList(args []string) (any, error) {
	f := a.flags("skills list", usageSkills)
	pos, err := a.parse(f, args)
	if err != nil {
		return nil, err
	}
	if len(pos) > 0 {
		return nil, &cliError{code: ExitUsage, msg: "skills list takes no positional arguments", fix: "run: tentmaker skills list [--json]"}
	}
	list, err := skills.List()
	if err != nil {
		return nil, fail("", "%v", err)
	}
	if !a.json {
		tw := tabwriter.NewWriter(a.env.Stdout, 0, 0, 2, ' ', 0)
		for _, s := range list {
			fmt.Fprintf(tw, "%s\t%s\n", s.Name, s.Description)
		}
		tw.Flush()
	}
	return struct {
		Skills []skills.Skill `json:"skills"`
	}{Skills: list}, nil
}

func (a *app) cmdSkillsInstall(args []string) (any, error) {
	f := a.flags("skills install", usageSkills)
	agent := f.String("agent", "", "target agent: claude, gemini, codex, cursor, or all")
	dir := f.String("dir", "", "explicit destination skills folder")
	var only multi
	f.Var(&only, "skill", "install only this skill (repeatable)")
	pos, err := a.parse(f, args)
	if err != nil {
		return nil, err
	}
	if len(pos) > 0 {
		return nil, &cliError{code: ExitUsage, msg: fmt.Sprintf("unexpected argument %q", pos[0]), fix: "pass --agent NAME or --dir PATH"}
	}
	visited := map[string]bool{}
	f.Visit(func(fl *flag.Flag) { visited[fl.Name] = true })
	if visited["agent"] && visited["dir"] {
		return nil, &cliError{code: ExitUsage, msg: "pass either --agent or --dir, not both", fix: "choose one destination: --agent claude or --dir PATH"}
	}
	if visited["dir"] && strings.TrimSpace(*dir) == "" {
		return nil, &cliError{code: ExitUsage, msg: "--dir must not be empty", fix: "pass a destination directory path, like --dir ~/.claude/skills"}
	}
	if visited["agent"] && strings.TrimSpace(*agent) == "" {
		return nil, &cliError{code: ExitUsage, msg: "--agent must not be empty", fix: "use --agent claude, gemini, codex, cursor, or all"}
	}
	if !visited["agent"] && !visited["dir"] {
		*agent = "claude"
	}
	var targets []string
	if visited["dir"] {
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return nil, fail("", "%v", err)
		}
		targets = []string{abs}
	} else {
		// Validate --agent before resolving home so invalid agent names always return ExitUsage.
		if _, err := agentSkillDirs("/home", *agent); err != nil {
			return nil, &cliError{code: ExitUsage, msg: err.Error(), fix: "use --agent claude, gemini, codex, cursor, or all"}
		}
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil, fail("pass --dir PATH explicitly", "could not determine home directory")
		}
		dirs, err := agentSkillDirs(home, *agent)
		if err != nil {
			return nil, &cliError{code: ExitUsage, msg: err.Error(), fix: "use --agent claude, gemini, codex, cursor, or all"}
		}
		targets = dirs
	}

	var installed []string
	for _, dst := range targets {
		paths, err := skills.Install(dst, only)
		if err != nil {
			if strings.HasPrefix(err.Error(), "unknown skill") {
				return nil, &cliError{code: ExitUsage, msg: err.Error(), fix: "run tentmaker skills list to see valid skill names"}
			}
			return nil, fail("check folder permissions or pass --dir PATH", "%v", err)
		}
		installed = append(installed, paths...)
	}

	if !a.json {
		for _, p := range installed {
			fmt.Fprintln(a.env.Stdout, p)
		}
	}
	return struct {
		OK        bool     `json:"ok"`
		Targets   []string `json:"targets"`
		Installed []string `json:"installed"`
	}{OK: true, Targets: targets, Installed: installed}, nil
}

func agentSkillDirs(home, agent string) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case "claude":
		return []string{filepath.Join(home, ".claude", "skills")}, nil
	case "gemini", "antigravity":
		return []string{filepath.Join(home, ".gemini", "config", "skills")}, nil
	case "codex":
		return []string{filepath.Join(home, ".codex", "skills")}, nil
	case "cursor":
		return []string{filepath.Join(home, ".cursor", "skills")}, nil
	case "opencode":
		return []string{filepath.Join(home, ".config", "opencode", "skills")}, nil
	case "all":
		return []string{
			filepath.Join(home, ".claude", "skills"),
			filepath.Join(home, ".gemini", "config", "skills"),
			filepath.Join(home, ".codex", "skills"),
			filepath.Join(home, ".cursor", "skills"),
			filepath.Join(home, ".config", "opencode", "skills"),
		}, nil
	default:
		return nil, fmt.Errorf("unknown agent %q", agent)
	}
}
