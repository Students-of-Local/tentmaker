package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Students-of-Local/tentmaker/internal/daemon"
	"github.com/Students-of-Local/tentmaker/internal/mobile"
	"github.com/Students-of-Local/tentmaker/skills"
)

const usageAgent = `tentmaker agent info [--path DIR] [--json]
tentmaker agent setup [--agent auto|claude|gemini|codex|cursor|opencode|all] [--dir DIR] [--path DIR] [--json]

Single-command orientation and onboarding for coding agents.`

type agentRepoView struct {
	Path         string `json:"path"`
	Stack        string `json:"stack"`
	HasAndroid   bool   `json:"has_android"`
	HasIOS       bool   `json:"has_ios"`
	Scheme       string `json:"scheme,omitempty"`
	HasWorkflows bool   `json:"has_workflows"`
}

type agentSigningItem struct {
	Name      string `json:"name"`
	Platform  string `json:"platform"`
	Mode      string `json:"mode"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

type agentInfoView struct {
	OK              bool                   `json:"ok"`
	Version         string                 `json:"version"`
	OS              string                 `json:"os"`
	Arch            string                 `json:"arch"`
	Aliases         []string               `json:"aliases"`
	SetUp           bool                   `json:"set_up"`
	Running         bool                   `json:"running"`
	Profile         string                 `json:"profile,omitempty"`
	FreeSlots       int                    `json:"free_slots,omitempty"`
	RunningJobs     int                    `json:"running_jobs,omitempty"`
	PoolDevices     int                    `json:"pool_devices,omitempty"`
	Platforms       []string               `json:"platforms,omitempty"`
	Toolchains      mobile.ToolchainStatus `json:"toolchains"`
	SigningProfiles []agentSigningItem     `json:"signing_profiles"`
	Repo            *agentRepoView         `json:"repo,omitempty"`
	MCP             map[string]string      `json:"mcp"`
	SkillsInstalled map[string]bool        `json:"skills_installed,omitempty"`
	Next            string                 `json:"next,omitempty"`
}

type agentSetupView struct {
	OK        bool              `json:"ok"`
	Detected  []string          `json:"detected_harnesses"`
	Targets   []string          `json:"targets"`
	Installed []string          `json:"installed"`
	MCP       map[string]string `json:"mcp_commands"`
	Info      agentInfoView     `json:"info"`
}

func (a *app) cmdAgent(args []string) (any, error) {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(a.env.Stdout, usageAgent)
		return nil, nil
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return a.cmdAgentInfo(args)
	}
	switch args[0] {
	case "info":
		return a.cmdAgentInfo(args[1:])
	case "setup":
		return a.cmdAgentSetup(args[1:])
	default:
		return nil, &cliError{code: ExitUsage, msg: fmt.Sprintf("unknown agent subcommand %q", args[0]), fix: "run: tentmaker agent info or tentmaker agent setup"}
	}
}

func (a *app) cmdAgentInfo(args []string) (any, error) {
	f := a.flags("agent info", usageAgent)
	repoPath := f.String("path", ".", "repository path to inspect")
	pos, err := a.parse(f, args)
	if err != nil {
		return nil, err
	}
	if len(pos) > 0 {
		return nil, &cliError{code: ExitUsage, msg: fmt.Sprintf("unexpected argument %q", pos[0]), fix: "run: tentmaker agent info [--path DIR] [--json]"}
	}
	dir, err := a.resolveAgentDir(*repoPath)
	if err != nil {
		return nil, fail("pass --path DIR", "%v", err)
	}
	v := a.agentInfoData(a.ctx, dir)
	if !a.json {
		a.out("tentmaker %s (%s/%s)  aliases: %s\ndevice: set_up=%v running=%v profile=%s free_slots=%d pool_devices=%d\n",
			v.Version, v.OS, v.Arch, strings.Join(v.Aliases, ", "), v.SetUp, v.Running, v.Profile, v.FreeSlots, v.PoolDevices)
		if len(v.Platforms) > 0 {
			a.out("platforms: %s\n", strings.Join(v.Platforms, ", "))
		}
		a.out("signing profiles: %d  mcp: %s\n", len(v.SigningProfiles), v.MCP["claude"])
		if v.Next != "" {
			a.out("next: %s\n", v.Next)
		}
	}
	return v, nil
}

func (a *app) cmdAgentSetup(args []string) (any, error) {
	f := a.flags("agent setup", usageAgent)
	agent := f.String("agent", "auto", "target agent: auto, claude, gemini, codex, cursor, opencode, or all")
	dirFlag := f.String("dir", "", "explicit destination skills folder")
	repoPath := f.String("path", ".", "repository path to inspect")
	pos, err := a.parse(f, args)
	if err != nil {
		return nil, err
	}
	if len(pos) > 0 {
		return nil, &cliError{code: ExitUsage, msg: fmt.Sprintf("unexpected argument %q", pos[0]), fix: "run: tentmaker agent setup [--agent auto|claude|gemini|codex|cursor|opencode|all] [--json]"}
	}
	visited := map[string]bool{}
	f.Visit(func(fl *flag.Flag) { visited[fl.Name] = true })
	if visited["agent"] && visited["dir"] {
		return nil, &cliError{code: ExitUsage, msg: "pass either --agent or --dir, not both", fix: "choose --agent NAME or --dir PATH"}
	}
	home := a.userHomeDir()
	detected := detectAgentHarnesses(home)
	targets, err := resolveAgentTargets(home, *agent, *dirFlag, visited["dir"], detected)
	if err != nil {
		return nil, err
	}
	var installed []string
	for _, dst := range targets {
		paths, err := skills.Install(dst, nil)
		if err != nil {
			return nil, fail("check folder permissions or pass --dir PATH", "%v", err)
		}
		installed = append(installed, paths...)
	}
	repoDir, _ := a.resolveAgentDir(*repoPath)
	info := a.agentInfoData(a.ctx, repoDir)
	v := agentSetupView{
		OK: true, Detected: nonNil(detected), Targets: nonNil(targets), Installed: nonNil(installed),
		MCP: info.MCP, Info: info,
	}
	if !a.json {
		a.out("installed %d skill files into %d folder(s)\nregister MCP: %s\n", len(installed), len(targets), v.MCP["claude"])
		if info.Next != "" {
			a.out("next: %s\n", info.Next)
		}
	}
	return v, nil
}

func resolveAgentTargets(home, agent, dirFlag string, hasDir bool, detected []string) ([]string, error) {
	if hasDir {
		if strings.TrimSpace(dirFlag) == "" {
			return nil, &cliError{code: ExitUsage, msg: "--dir must not be empty", fix: "pass --dir PATH"}
		}
		abs, err := filepath.Abs(dirFlag)
		if err != nil {
			return nil, fail("", "%v", err)
		}
		return []string{abs}, nil
	}
	if strings.EqualFold(strings.TrimSpace(agent), "auto") {
		if home == "" {
			return nil, fail("pass --dir PATH explicitly", "could not determine home directory")
		}
		names := detected
		if len(names) == 0 {
			names = []string{"claude", "gemini"}
		}
		var out []string
		for _, n := range names {
			if ds, err := agentSkillDirs(home, n); err == nil {
				out = append(out, ds...)
			}
		}
		return out, nil
	}
	if _, err := agentSkillDirs("/home", agent); err != nil {
		return nil, &cliError{code: ExitUsage, msg: err.Error(), fix: "use --agent auto, claude, gemini, codex, cursor, opencode, or all"}
	}
	if home == "" {
		return nil, fail("pass --dir PATH explicitly", "could not determine home directory")
	}
	return agentSkillDirs(home, agent)
}

func (a *app) resolveAgentDir(p string) (string, error) {
	if p == "" || p == "." {
		if a.env.Getwd != nil {
			if wd, err := a.env.Getwd(); err == nil && wd != "" {
				return wd, nil
			}
		}
		return filepath.Abs(".")
	}
	return filepath.Abs(p)
}

func (a *app) userHomeDir() string {
	if a.env.Getenv != nil {
		for _, k := range []string{"HOME", "USERPROFILE"} {
			if h := a.env.Getenv(k); h != "" {
				return h
			}
		}
	}
	h, _ := os.UserHomeDir()
	return h
}

func detectAgentHarnesses(home string) []string {
	if home == "" {
		return nil
	}
	var out []string
	for _, d := range [][2]string{
		{"claude", filepath.Join(home, ".claude")},
		{"gemini", filepath.Join(home, ".gemini")},
		{"codex", filepath.Join(home, ".codex")},
		{"cursor", filepath.Join(home, ".cursor")},
		{"opencode", filepath.Join(home, ".config", "opencode")},
	} {
		if st, err := os.Stat(d[1]); err == nil && st.IsDir() {
			out = append(out, d[0])
		}
	}
	return out
}

func (a *app) agentInfoData(ctx context.Context, dir string) agentInfoView {
	toolsDir, _ := a.toolsDir()
	v := agentInfoView{
		OK: true, Version: a.env.Version, OS: a.env.GOOS, Arch: a.env.GOARCH,
		Aliases: []string{"tentmaker", "tm", "tentm"}, Toolchains: mobile.Status(toolsDir),
		SigningProfiles: []agentSigningItem{},
		MCP: map[string]string{
			"claude": "claude mcp add tentmaker -- tentmaker mcp",
			"codex":  "codex mcp add tentmaker -- tentmaker mcp",
			"stdio":  "tentmaker mcp --root " + dir,
		},
	}
	_, exists, err := a.loadConfig()
	v.SetUp = err == nil && exists
	platSet := map[string]bool{}
	collect := func(st daemon.Status) {
		if st.Worker == nil {
			return
		}
		for _, ex := range st.Worker.Executors {
			for _, p := range ex.Platforms {
				platSet[p] = true
			}
		}
	}
	if v.SetUp {
		if st, err := a.statusData(ctx); err == nil {
			v.Running, v.Profile = st.Service == "running", string(st.Decision.Profile)
			if st.Worker != nil {
				v.FreeSlots, v.RunningJobs = st.Worker.Slots.Free, len(st.Worker.Running)
			}
			collect(st)
		}
		if pv, err := a.poolData(ctx); err == nil {
			v.PoolDevices = len(pv.Devices)
			for _, d := range pv.Devices {
				var ds daemon.Status
				if len(d.Status) > 0 && json.Unmarshal(d.Status, &ds) == nil {
					collect(ds)
				}
			}
		}
	}
	for p := range platSet {
		v.Platforms = append(v.Platforms, p)
	}
	sort.Strings(v.Platforms)
	if ps, err := a.signingStore().List(); err == nil {
		for _, p := range ps {
			exp := ""
			if !p.ExpiresAt.IsZero() {
				exp = p.ExpiresAt.Format("2006-01-02")
			}
			v.SigningProfiles = append(v.SigningProfiles, agentSigningItem{Name: p.Name, Platform: string(p.Platform), Mode: p.Mode, ExpiresAt: exp})
		}
	}
	if dir != "" {
		proj := mobile.Detect(dir)
		st, err := os.Stat(filepath.Join(dir, ".github", "workflows"))
		if hasWF := err == nil && st.IsDir(); proj.HasAndroid || proj.HasIOS || hasWF {
			v.Repo = &agentRepoView{Path: dir, Stack: proj.Stack, HasAndroid: proj.HasAndroid, HasIOS: proj.HasIOS, Scheme: proj.Scheme, HasWorkflows: hasWF}
		}
	}
	anySkill := false
	if home := a.userHomeDir(); home != "" {
		v.SkillsInstalled = map[string]bool{}
		for _, name := range []string{"claude", "gemini", "codex", "cursor", "opencode"} {
			if ds, err := agentSkillDirs(home, name); err == nil && len(ds) > 0 {
				_, serr := os.Stat(filepath.Join(ds[0], "tentmaker", "SKILL.md"))
				v.SkillsInstalled[name] = serr == nil
				anySkill = anySkill || serr == nil
			}
		}
	}
	switch {
	case !v.SetUp:
		v.Next = "sudo tentmaker setup --yes --json"
		if a.env.GOOS == "windows" {
			v.Next = "tentmaker setup --yes --json"
		}
	case !v.Running:
		v.Next = "tentmaker doctor --json"
	case !anySkill:
		v.Next = "tentmaker agent setup --json"
	}
	return v
}
