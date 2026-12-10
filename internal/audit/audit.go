// Package audit inspects a local repository for CI speed bottlenecks,
// vacuous or sleep-heavy test smells, and PR-craft issues. It is read-only,
// makes no network calls, and walks files through os.OpenRoot so symlinks
// never escape the repository.
package audit

import (
	"bytes"
	"context"
	"fmt"
	"go/scanner"
	"go/token"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// GitRunner runs git in dir and returns stdout. Matches cli.Env.Git.
type GitRunner func(ctx context.Context, dir string, stdin io.Reader, args ...string) (string, error)

// Options controls one audit run.
type Options struct {
	Dir        string
	Base       string    // git base ref for PR checks; default auto-detects origin/main or main
	MaxPRLines int       // added lines threshold before flagging oversized PR; default 400
	Git        GitRunner // optional; when nil, PR git diff checks are skipped
}

// Report is the JSON contract for `tentmaker audit --json` and MCP `audit_repo`.
type Report struct {
	Path     string    `json:"path"`
	Base     string    `json:"base,omitempty"`
	Ready    bool      `json:"ready"`
	Summary  Summary   `json:"summary"`
	Findings []Finding `json:"findings"`
}

// Summary rolls up finding counts and scanned scope.
type Summary struct {
	Total        int `json:"total"`
	High         int `json:"high"`
	Medium       int `json:"medium"`
	Low          int `json:"low"`
	CI           int `json:"ci"`
	Tests        int `json:"tests"`
	PR           int `json:"pr"`
	Workflows    int `json:"workflows"`
	TestFiles    int `json:"test_files"`
	ChangedFiles int `json:"changed_files,omitempty"`
	ChangedLines int `json:"changed_lines,omitempty"`
}

// Finding is one actionable audit issue.
type Finding struct {
	Category string `json:"category"` // "ci", "test", "pr"
	Severity string `json:"severity"` // "high", "medium", "low"
	Rule     string `json:"rule"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Message  string `json:"message"`
	Fix      string `json:"fix"`
}

const (
	maxScanFiles     = 4000
	maxFileBytes     = 1 << 20 // 1 MiB
	defaultMaxPRLine = 400
)

var skipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	"target":       true,
	".venv":        true,
	"venv":         true,
	"__pycache__":  true,
	"testdata":     true,
}

// ValidateGitRef checks that ref is a safe git ref name (never a git option flag).
func ValidateGitRef(ref string) error {
	if ref == "" {
		return nil
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("invalid git ref %q: must not start with '-'", ref)
	}
	for _, r := range ref {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("invalid git ref %q: must not contain spaces or control characters", ref)
		}
	}
	return nil
}

// Run audits the repository at opts.Dir.
func Run(ctx context.Context, opts Options) (Report, error) {
	if err := ValidateGitRef(opts.Base); err != nil {
		return Report{}, err
	}
	dir := opts.Dir
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Report{}, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return Report{}, err
	}
	defer root.Close()

	maxLines := opts.MaxPRLines
	if maxLines <= 0 {
		maxLines = defaultMaxPRLine
	}

	rep := Report{Path: abs, Findings: []Finding{}}
	add := func(f Finding) {
		rep.Findings = append(rep.Findings, f)
	}

	// 1. Audit .github/workflows/*.yml / *.yaml structurally via yaml.Node.
	auditWorkflows(root, &rep, add)

	// 2. Audit test files for vacuous assertions, fixed sleeps, silent skips, and serial tests.
	auditTests(root, &rep, add)

	// 3. Audit PR diff readiness when git is available.
	if opts.Git != nil {
		if err := auditPR(ctx, root, abs, opts.Base, maxLines, opts.Git, &rep, add); err != nil {
			return Report{}, err
		}
	}

	sort.Slice(rep.Findings, func(i, j int) bool {
		a, b := rep.Findings[i], rep.Findings[j]
		if sevRank(a.Severity) != sevRank(b.Severity) {
			return sevRank(a.Severity) < sevRank(b.Severity)
		}
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Rule < b.Rule
	})

	for _, f := range rep.Findings {
		rep.Summary.Total++
		switch f.Severity {
		case "high":
			rep.Summary.High++
		case "medium":
			rep.Summary.Medium++
		case "low":
			rep.Summary.Low++
		}
		switch f.Category {
		case "ci":
			rep.Summary.CI++
		case "test":
			rep.Summary.Tests++
		case "pr":
			rep.Summary.PR++
		}
	}
	rep.Ready = rep.Summary.High == 0
	return rep, nil
}

func sevRank(s string) int {
	switch s {
	case "high":
		return 0
	case "medium":
		return 1
	default:
		return 2
	}
}

func readLimited(root *os.Root, rel string) ([]byte, bool) {
	st, err := root.Lstat(filepath.FromSlash(rel))
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxFileBytes {
		return nil, false
	}
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil || len(data) > maxFileBytes {
		return nil, false
	}
	return data, true
}

var (
	reRunsOnHosted   = regexp.MustCompile(`^(ubuntu|macos|windows)-latest$`)
	reContainerUser  = regexp.MustCompile(`(--user|-u)(\s+|=)["']?1000\b`)
	reXcodeBuild     = regexp.MustCompile(`\bxcodebuild\b`)
	reXcodeNonBuild  = regexp.MustCompile(`\bxcodebuild\b[^\n]*(-exportArchive|-version|-showsdks|-list|-checkFirstLaunchStatus|-downloadPlatform)\b`)
	reBrewInstall    = regexp.MustCompile(`\bbrew\s+install\b`)
	reSwiftTest      = regexp.MustCompile(`\bswift\s+test\b`)
)

func auditWorkflows(root *os.Root, rep *Report, add func(Finding)) {
	wfDir := ".github/workflows"
	f, err := root.Open(filepath.FromSlash(wfDir))
	if err != nil {
		return
	}
	ents, err := f.ReadDir(256)
	f.Close()
	if err != nil {
		return
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].Name() < ents[j].Name() })
	for _, ent := range ents {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
			continue
		}
		rel := path.Join(wfDir, name)
		data, ok := readLimited(root, rel)
		if !ok {
			continue
		}
		rep.Summary.Workflows++
		auditWorkflowFile(rel, data, add)
	}
}

func yamlMapVal(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func workflowHasPullRequestTrigger(on *yaml.Node) bool {
	if on == nil {
		return false
	}
	switch on.Kind {
	case yaml.ScalarNode:
		return on.Value == "pull_request" || on.Value == "pull_request_target"
	case yaml.SequenceNode:
		for _, item := range on.Content {
			if item.Value == "pull_request" || item.Value == "pull_request_target" {
				return true
			}
		}
	case yaml.MappingNode:
		return yamlMapVal(on, "pull_request") != nil || yamlMapVal(on, "pull_request_target") != nil
	}
	return false
}

func runsOnValues(n *yaml.Node) []string {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case yaml.ScalarNode:
		return []string{strings.TrimSpace(n.Value)}
	case yaml.SequenceNode:
		out := make([]string, 0, len(n.Content))
		for _, item := range n.Content {
			out = append(out, strings.TrimSpace(item.Value))
		}
		return out
	case yaml.MappingNode:
		// Support group/labels mapping form.
		return runsOnValues(yamlMapVal(n, "labels"))
	}
	return nil
}

func auditWorkflowFile(rel string, data []byte, add func(Finding)) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return
	}
	onNode := yamlMapVal(root, "on")
	if workflowHasPullRequestTrigger(onNode) && yamlMapVal(root, "concurrency") == nil {
		line := 1
		if onNode != nil && onNode.Line > 0 {
			line = onNode.Line
		}
		add(Finding{
			Category: "ci",
			Severity: "medium",
			Rule:     "ci.missing-concurrency",
			File:     rel,
			Line:     line,
			Message:  "pull_request workflow has no concurrency group to cancel superseded runs",
			Fix:      "add top-level concurrency with cancel-in-progress: ${{ github.event_name == 'pull_request' }}",
		})
	}

	wfEnvHasBrewNoAuto := envHasKey(yamlMapVal(root, "env"), "HOMEBREW_NO_AUTO_UPDATE")
	jobsNode := yamlMapVal(root, "jobs")
	if jobsNode == nil || jobsNode.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(jobsNode.Content); i += 2 {
		keyNode := jobsNode.Content[i]
		jobNode := jobsNode.Content[i+1]
		jobName := keyNode.Value
		jobLine := keyNode.Line
		if jobNode.Kind != yaml.MappingNode {
			continue
		}

		isReusable := yamlMapVal(jobNode, "uses") != nil
		if !isReusable && yamlMapVal(jobNode, "timeout-minutes") == nil {
			add(Finding{
				Category: "ci",
				Severity: "medium",
				Rule:     "ci.missing-timeout",
				File:     rel,
				Line:     jobLine,
				Message:  fmt.Sprintf("job %q has no timeout-minutes; hung jobs can hold runner slots", jobName),
				Fix:      "add timeout-minutes (for example 15 or 20) to the job",
			})
		}

		runsOn := yamlMapVal(jobNode, "runs-on")
		vals := runsOnValues(runsOn)
		usesTM := false
		isHosted := false
		for _, v := range vals {
			if strings.Contains(strings.ToLower(v), "tentmaker") {
				usesTM = true
			}
			if reRunsOnHosted.MatchString(v) {
				isHosted = true
			}
		}
		if isHosted && !usesTM {
			line := jobLine
			if runsOn != nil && runsOn.Line > 0 {
				line = runsOn.Line
			}
			add(Finding{
				Category: "ci",
				Severity: "low",
				Rule:     "ci.hosted-runner",
				File:     rel,
				Line:     line,
				Message:  fmt.Sprintf("job %q runs on a GitHub-hosted runner", jobName),
				Fix:      "for private repos, run `tentmaker migrate` to move eligible jobs onto your Tentmaker pool",
			})
		}

		auditAppleJobSteps(rel, jobName, jobNode, usesTM, wfEnvHasBrewNoAuto, add)

		contNode := yamlMapVal(jobNode, "container")
		if contNode == nil {
			continue
		}
		contLine := contNode.Line
		var imgVal, optVal string
		imgLine, optLine := contLine, contLine
		switch contNode.Kind {
		case yaml.ScalarNode:
			imgVal = strings.TrimSpace(contNode.Value)
		case yaml.MappingNode:
			if img := yamlMapVal(contNode, "image"); img != nil {
				imgVal = strings.TrimSpace(img.Value)
				if img.Line > 0 {
					imgLine = img.Line
				}
			}
			if opt := yamlMapVal(contNode, "options"); opt != nil {
				optVal = opt.Value
				if opt.Line > 0 {
					optLine = opt.Line
				}
			}
		}
		checkContainerImage(rel, imgLine, jobName, imgVal, add)
		if reContainerUser.MatchString(optVal) {
			add(Finding{
				Category: "ci",
				Severity: "high",
				Rule:     "ci.container-user-1000",
				File:     rel,
				Line:     optLine,
				Message:  fmt.Sprintf("job %q passes --user 1000 in container.options, which breaks rootless Podman /__w/_actions access", jobName),
				Fix:      "remove --user 1000 from container.options and drop privileges inside the test step if needed",
			})
		}
		if usesTM && !strings.Contains(optVal, "TENTMAKER_JOBS") {
			add(Finding{
				Category: "ci",
				Severity: "medium",
				Rule:     "ci.missing-tentmaker-jobs",
				File:     rel,
				Line:     contLine,
				Message:  fmt.Sprintf("container job %q on Tentmaker does not forward TENTMAKER_JOBS", jobName),
				Fix:      "add --env TENTMAKER_JOBS to container.options so test runners match the slot CPU budget",
			})
		}
		if !strings.Contains(optVal, "--init") {
			add(Finding{
				Category: "ci",
				Severity: "low",
				Rule:     "ci.missing-container-init",
				File:     rel,
				Line:     contLine,
				Message:  fmt.Sprintf("container job %q omits --init in container.options", jobName),
				Fix:      "add --init to container.options so zombie child processes are reaped",
			})
		}
	}
}

func envHasKey(envNode *yaml.Node, key string) bool {
	return yamlMapVal(envNode, key) != nil
}

func auditAppleJobSteps(rel, jobName string, jobNode *yaml.Node, usesTM, wfNoAuto bool, add func(Finding)) {
	stepsNode := yamlMapVal(jobNode, "steps")
	if stepsNode == nil || stepsNode.Kind != yaml.SequenceNode {
		return
	}
	jobNoAuto := wfNoAuto || envHasKey(yamlMapVal(jobNode, "env"), "HOMEBREW_NO_AUTO_UPDATE")
	for _, step := range stepsNode.Content {
		if step.Kind != yaml.MappingNode {
			continue
		}
		runNode := yamlMapVal(step, "run")
		if runNode == nil || runNode.Kind != yaml.ScalarNode {
			continue
		}
		script := runNode.Value
		line := runNode.Line
		if reXcodeBuild.MatchString(script) && !reXcodeNonBuild.MatchString(script) {
			if !strings.Contains(script, "-derivedDataPath") || !strings.Contains(script, "-clonedSourcePackagesDirPath") {
				add(Finding{
					Category: "ci",
					Severity: "medium",
					Rule:     "ci.apple-xcode-uncached",
					File:     rel,
					Line:     line,
					Message:  fmt.Sprintf("job %q runs xcodebuild without -derivedDataPath and -clonedSourcePackagesDirPath", jobName),
					Fix:      `pass -derivedDataPath "${TENTMAKER_DERIVED_DATA:-build/DerivedData}" -clonedSourcePackagesDirPath "${TENTMAKER_SPM_CLONED_PACKAGES:-build/spm-checkouts}" so Xcode and SwiftPM reuse the VirtioFS repo cache`,
				})
			}
			if !strings.Contains(script, "-jobs") && !strings.Contains(script, "-parallelizeTargets") {
				add(Finding{
					Category: "ci",
					Severity: "low",
					Rule:     "ci.apple-xcode-serial",
					File:     rel,
					Line:     line,
					Message:  fmt.Sprintf("job %q runs xcodebuild without -parallelizeTargets or -jobs", jobName),
					Fix:      `pass -parallelizeTargets -jobs "${TENTMAKER_JOBS:-4}" to match the slot CPU budget`,
				})
			}
		}
		if !usesTM && reBrewInstall.MatchString(script) && !jobNoAuto && !envHasKey(yamlMapVal(step, "env"), "HOMEBREW_NO_AUTO_UPDATE") && !strings.Contains(script, "HOMEBREW_NO_AUTO_UPDATE") {
			add(Finding{
				Category: "ci",
				Severity: "medium",
				Rule:     "ci.apple-brew-autoupdate",
				File:     rel,
				Line:     line,
				Message:  fmt.Sprintf("job %q runs brew install without HOMEBREW_NO_AUTO_UPDATE=1", jobName),
				Fix:      "set HOMEBREW_NO_AUTO_UPDATE=1 (or run on Tentmaker macOS runners, which set it automatically)",
			})
		}
		if reSwiftTest.MatchString(script) && !strings.Contains(script, "--parallel") {
			add(Finding{
				Category: "ci",
				Severity: "low",
				Rule:     "ci.apple-swift-serial",
				File:     rel,
				Line:     line,
				Message:  fmt.Sprintf("job %q runs swift test without --parallel", jobName),
				Fix:      `use swift test --parallel --num-workers "${TENTMAKER_JOBS:-4}"`,
			})
		}
	}
}

func checkContainerImage(rel string, line int, job, img string, add func(Finding)) {
	if img == "" || strings.Contains(img, "${{") || strings.Contains(img, "@sha256:") {
		return
	}
	colon := strings.LastIndex(img, ":")
	slash := strings.LastIndex(img, "/")
	if colon < 0 || colon < slash || strings.HasSuffix(img, ":latest") {
		add(Finding{
			Category: "ci",
			Severity: "medium",
			Rule:     "ci.unpinned-image",
			File:     rel,
			Line:     line,
			Message:  fmt.Sprintf("job %q uses unpinned container image %q", job, img),
			Fix:      "pin a stable major/minor tag (like node:24-bookworm or python:3.11-trixie) for warm container cache hits",
		})
	}
}

var (
	reGoTestFunc    = regexp.MustCompile(`^func\s+Test[A-Za-z0-9_]*\s*\([^)]*\*testing\.T`)
	reGoSleep       = regexp.MustCompile(`time\.Sleep\(\s*([0-9]+)\s*\*\s*time\.(Second|Millisecond)`)
	rePySleep       = regexp.MustCompile(`\btime\.sleep\(\s*([0-9.]+)\s*\)`)
	reJSSleep       = regexp.MustCompile(`setTimeout\s*\([^,]+,\s*([0-9]+)\s*\)`)
	reSkipCall      = regexp.MustCompile(`\b(pytest\.skip|it\.skip|test\.skip|describe\.skip)\s*\(`)
	reTautology     = regexp.MustCompile(`(\bassert\s+True\s*(#|$)|\bassert\.True\([^,]+,\s*true\)|\bexpect\(\s*true\s*\)\.toBe\(\s*true\s*\)|\bassert\.equal\(\s*true\s*,\s*true\s*\))`)
	reGoAssertion   = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*\.(Error|Errorf|Fatal|Fatalf|Fail|FailNow)|assert\.[A-Za-z0-9_]+|require\.[A-Za-z0-9_]+|panic\s*\()|\b(check|assert|expect)[A-Za-z0-9_]*\s*\(`)
	rePyAssertion   = regexp.MustCompile(`\bassert\b|\.assert[A-Za-z0-9_]*\s*\(|pytest\.(raises|fail|warns)\s*\(`)
	reJSAssertion   = regexp.MustCompile(`\bassert(\.[A-Za-z0-9_]+)?\s*\(|\bexpect\s*\(|\.(toBe|toEqual|toThrow|toContain|toMatch|rejects|resolves)\b|\b(strictEqual|deepStrictEqual|deepEqual|notEqual|throws|rejects|fail)\s*\(`)
	reGoGlobalTouch = regexp.MustCompile(`\b(t\.Setenv|os\.Setenv|os\.Chdir)\s*\(`)
)

func isTestFile(rel string) bool {
	base := path.Base(rel)
	if strings.HasSuffix(base, "_test.go") {
		return true
	}
	if strings.HasSuffix(base, ".py") && (strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py")) {
		return true
	}
	for _, ext := range []string{".test.js", ".test.mjs", ".test.cjs", ".test.ts", ".test.tsx", ".spec.js", ".spec.mjs", ".spec.ts", ".spec.tsx"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	return false
}

func isProdCodeFile(rel string) bool {
	if isTestFile(rel) {
		return false
	}
	switch strings.ToLower(path.Ext(rel)) {
	case ".go", ".py", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".rs":
		return true
	}
	return false
}

func auditTests(root *os.Root, rep *Report, add func(Finding)) {
	scanned := 0
	var walk func(rel string, depth int)
	walk = func(rel string, depth int) {
		if depth > 12 || scanned >= maxScanFiles {
			return
		}
		openRel := rel
		if openRel == "" {
			openRel = "."
		}
		f, err := root.Open(filepath.FromSlash(openRel))
		if err != nil {
			return
		}
		ents, err := f.ReadDir(-1)
		f.Close()
		if err != nil {
			return
		}
		sort.Slice(ents, func(i, j int) bool { return ents[i].Name() < ents[j].Name() })
		for _, ent := range ents {
			if scanned >= maxScanFiles {
				return
			}
			name := ent.Name()
			child := name
			if rel != "" {
				child = path.Join(rel, name)
			}
			if ent.IsDir() {
				if skipDirs[name] || (strings.HasPrefix(name, ".") && name != ".github") {
					continue
				}
				walk(child, depth+1)
				continue
			}
			scanned++
			if !isTestFile(child) {
				continue
			}
			data, ok := readLimited(root, child)
			if !ok {
				continue
			}
			rep.Summary.TestFiles++
			auditTestFile(child, string(data), add)
		}
	}
	walk("", 0)
}

// stripGoLiteralsAndComments blanks Go string, char/rune, and comment tokens
// using go/scanner while preserving newlines so line numbers stay exact and
// rune literals like '`' or fixture strings never trigger false positives.
func stripGoLiteralsAndComments(src string) string {
	raw := []byte(src)
	out := make([]byte, len(raw))
	copy(out, raw)

	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(raw))
	var s scanner.Scanner
	s.Init(file, raw, func(token.Position, string) {}, scanner.ScanComments)
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok != token.STRING && tok != token.CHAR && tok != token.COMMENT {
			continue
		}
		off := file.Offset(pos)
		end := off + len(lit)
		if end > len(out) {
			end = len(out)
		}
		for i := off; i < end; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	return string(out)
}

func auditTestFile(rel, text string, add func(Finding)) {
	isGo := strings.HasSuffix(rel, "_test.go")
	isPy := strings.HasSuffix(rel, ".py")
	scanText := strings.ReplaceAll(text, "\r\n", "\n")
	if isGo {
		scanText = stripGoLiteralsAndComments(scanText)
	}
	lines := strings.Split(scanText, "\n")

	testFuncs := 0
	hasAssertion := false
	hasParallel := strings.Contains(scanText, "t.Parallel()")
	hasTempDir := strings.Contains(scanText, "t.TempDir()")
	touchesGlobal := reGoGlobalTouch.MatchString(scanText)

	for i, raw := range lines {
		lineNo := i + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if isGo && reGoTestFunc.MatchString(raw) {
			testFuncs++
		} else if isPy && strings.HasPrefix(trimmed, "def test_") {
			testFuncs++
		} else if !isGo && !isPy && (strings.HasPrefix(trimmed, "test(") || strings.HasPrefix(trimmed, "it(")) {
			testFuncs++
		}

		if isGo {
			if reGoAssertion.MatchString(raw) {
				hasAssertion = true
			}
		} else if isPy {
			if rePyAssertion.MatchString(raw) {
				hasAssertion = true
			}
		} else {
			if reJSAssertion.MatchString(raw) {
				hasAssertion = true
			}
		}

		if reTautology.MatchString(raw) {
			add(Finding{
				Category: "test",
				Severity: "high",
				Rule:     "test.tautology",
				File:     rel,
				Line:     lineNo,
				Message:  "tautological assertion always passes and proves vacuous truth",
				Fix:      "assert a real observable output or state change that fails when production code breaks",
			})
		}

		if reSkipCall.MatchString(raw) {
			add(Finding{
				Category: "test",
				Severity: "medium",
				Rule:     "test.silent-skip",
				File:     rel,
				Line:     lineNo,
				Message:  "skipped test can hide broken fixtures or missing tools in CI",
				Fix:      "remove the skip or isolate platform-only tests cleanly so required CI suites have zero silent skips",
			})
		}

		if isGo {
			if m := reGoSleep.FindStringSubmatch(raw); m != nil {
				n, _ := strconv.Atoi(m[1])
				if (m[2] == "Second" && n >= 1) || (m[2] == "Millisecond" && n >= 250) {
					add(Finding{
						Category: "test",
						Severity: "medium",
						Rule:     "test.fixed-sleep",
						File:     rel,
						Line:     lineNo,
						Message:  fmt.Sprintf("fixed sleep (%s * %s) slows tests and flakes under load", m[1], m[2]),
						Fix:      "wait on a channel, condition poll, or fake clock instead of a fixed sleep",
					})
				}
			}
		} else if isPy {
			if m := rePySleep.FindStringSubmatch(raw); m != nil {
				if v, err := strconv.ParseFloat(m[1], 64); err == nil && v >= 0.25 {
					add(Finding{
						Category: "test",
						Severity: "medium",
						Rule:     "test.fixed-sleep",
						File:     rel,
						Line:     lineNo,
						Message:  fmt.Sprintf("fixed sleep (time.sleep(%s)) slows tests and flakes under load", m[1]),
						Fix:      "replace fixed sleeps with deterministic synchronization or condition polling",
					})
				}
			}
		} else {
			if m := reJSSleep.FindStringSubmatch(raw); m != nil {
				if n, err := strconv.Atoi(m[1]); err == nil && n >= 250 {
					add(Finding{
						Category: "test",
						Severity: "medium",
						Rule:     "test.fixed-sleep",
						File:     rel,
						Line:     lineNo,
						Message:  fmt.Sprintf("fixed sleep (setTimeout %sms) slows tests and flakes under load", m[1]),
						Fix:      "replace fixed sleeps with event waits, condition polling, or fake timers",
					})
				}
			}
		}
	}

	if testFuncs > 0 && !hasAssertion {
		add(Finding{
			Category: "test",
			Severity: "high",
			Rule:     "test.zero-assertions",
			File:     rel,
			Line:     1,
			Message:  fmt.Sprintf("test file defines %d test(s) with no detectable assertions", testFuncs),
			Fix:      "assert real return values, side effects, or error contracts that fail when production code breaks",
		})
	}

	if isGo && testFuncs >= 3 && hasTempDir && !hasParallel && !touchesGlobal {
		add(Finding{
			Category: "test",
			Severity: "low",
			Rule:     "test.missing-parallel",
			File:     rel,
			Line:     1,
			Message:  fmt.Sprintf("%d isolated Go tests use t.TempDir() without t.Parallel()", testFuncs),
			Fix:      "add t.Parallel() to isolated tests and verify with go test -race",
		})
	}
}

var reHexOID = regexp.MustCompile(`^[0-9a-fA-F]{40,64}$`)

func auditPR(ctx context.Context, root *os.Root, dir, base string, maxLines int, git GitRunner, rep *Report, add func(Finding)) error {
	explicitBase := base != ""
	var baseOID string
	if explicitBase {
		out, err := git(ctx, dir, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", base+"^{commit}")
		oid := strings.TrimSpace(out)
		if err != nil || !reHexOID.MatchString(oid) {
			return fmt.Errorf("could not resolve base ref %q to a commit", base)
		}
		baseOID = oid
	} else {
		for _, cand := range []string{"origin/main", "main", "origin/master", "master"} {
			out, err := git(ctx, dir, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", cand+"^{commit}")
			oid := strings.TrimSpace(out)
			if err == nil && reHexOID.MatchString(oid) {
				base = cand
				baseOID = oid
				break
			}
		}
	}
	if baseOID == "" {
		return nil
	}

	// Compare branch + working tree changes against the real merge-base OID.
	diffOID := baseOID
	if mb, err := git(ctx, dir, nil, "merge-base", baseOID, "HEAD"); err == nil {
		if trimmed := strings.TrimSpace(mb); reHexOID.MatchString(trimmed) {
			diffOID = trimmed
		}
	}
	out, err := git(ctx, dir, nil, "diff", "--no-renames", "--numstat", diffOID, "--")
	if err != nil {
		if explicitBase {
			return fmt.Errorf("git diff against %q failed: %w", base, err)
		}
		return nil
	}
	rep.Base = base

	seen := map[string]bool{}
	var changed []string
	addedLines := 0
	prodChanged := false
	testChanged := false

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 3 {
			continue
		}
		file := filepath.ToSlash(fields[2])
		if !seen[file] {
			seen[file] = true
			changed = append(changed, file)
		}
		if n, err := strconv.Atoi(fields[0]); err == nil {
			addedLines += n
		}
		if isTestFile(file) {
			testChanged = true
		} else if isProdCodeFile(file) {
			prodChanged = true
		}
	}
	if untracked, err := git(ctx, dir, nil, "ls-files", "--others", "--exclude-standard"); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(untracked), "\n") {
			file := filepath.ToSlash(strings.TrimSpace(line))
			if file == "" || seen[file] {
				continue
			}
			seen[file] = true
			changed = append(changed, file)
			if isTestFile(file) {
				testChanged = true
			} else if isProdCodeFile(file) {
				prodChanged = true
			}
		}
	}

	rep.Summary.ChangedFiles = len(changed)
	rep.Summary.ChangedLines = addedLines

	if addedLines > maxLines {
		add(Finding{
			Category: "pr",
			Severity: "medium",
			Rule:     "pr.oversized-diff",
			Message:  fmt.Sprintf("PR adds %d lines across %d files (recommended limit: %d)", addedLines, len(changed), maxLines),
			Fix:      "split into smaller, single-concern PRs so reviews and CI stay fast",
		})
	}

	if prodChanged && !testChanged {
		add(Finding{
			Category: "pr",
			Severity: "medium",
			Rule:     "pr.no-tests-for-code",
			Message:  "production code changed without any test file change",
			Fix:      "add a forced-red test covering the changed behavior before opening the PR",
		})
	}

	for _, rel := range changed {
		// Only inspect files that still exist in the tree (a cleanup PR deleting
		// a leaked .env should not be blocked).
		st, err := root.Lstat(filepath.FromSlash(rel))
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		if isSecretPath(rel) {
			add(Finding{
				Category: "pr",
				Severity: "high",
				Rule:     "pr.secret-file",
				File:     rel,
				Message:  fmt.Sprintf("sensitive file %q is part of the diff", rel),
				Fix:      "remove secrets or key files from git and add them to .gitignore",
			})
			continue
		}
		data, ok := readLimited(root, rel)
		if !ok {
			continue
		}
		if line := findConflictMarker(data); line > 0 {
			add(Finding{
				Category: "pr",
				Severity: "high",
				Rule:     "pr.conflict-markers",
				File:     rel,
				Line:     line,
				Message:  "unresolved merge conflict marker found in changed file",
				Fix:      "resolve the merge conflict and re-run tests before pushing",
			})
		}
	}
	return nil
}

func isSecretPath(rel string) bool {
	base := strings.ToLower(path.Base(rel))
	if base == ".env" || (strings.HasPrefix(base, ".env.") && !strings.HasSuffix(base, ".example") && !strings.HasSuffix(base, ".sample") && !strings.HasSuffix(base, ".template")) {
		return true
	}
	if base == "id_rsa" || base == "id_ed25519" || strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") {
		return true
	}
	return false
}

func findConflictMarker(data []byte) int {
	lines := bytes.Split(data, []byte("\n"))
	for i, l := range lines {
		if bytes.HasPrefix(l, []byte("<<<<<<< ")) || bytes.HasPrefix(l, []byte(">>>>>>> ")) {
			return i + 1
		}
	}
	return 0
}
