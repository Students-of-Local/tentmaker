// Package audit inspects a local repository for CI speed bottlenecks,
// vacuous or sleep-heavy test smells, and PR-craft issues. It is read-only,
// makes no network calls, and walks files through os.OpenRoot so symlinks
// never escape the repository.
package audit

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// GitRunner runs git in dir and returns stdout. Matches cli.Env.Git.
type GitRunner func(ctx context.Context, dir string, stdin io.Reader, args ...string) (string, error)

// Options controls one audit run.
type Options struct {
	Dir        string
	Base       string    // git base ref for PR checks; default auto-detects origin/main or main
	MaxPRLines int       // added non-test+test lines threshold before flagging oversized PR; default 400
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

// Run audits the repository at opts.Dir.
func Run(ctx context.Context, opts Options) (Report, error) {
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

	// 1. Audit .github/workflows/*.yml / *.yaml.
	auditWorkflows(root, &rep, add)

	// 2. Audit test files for vacuous assertions, fixed sleeps, silent skips, and serial tests.
	auditTests(root, &rep, add)

	// 3. Audit PR diff readiness when git is available.
	if opts.Git != nil {
		auditPR(ctx, root, abs, opts.Base, maxLines, opts.Git, &rep, add)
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
	reRunsOnHosted   = regexp.MustCompile(`^\s*runs-on:\s*(ubuntu|macos|windows)-latest\b`)
	reRunsOnTM       = regexp.MustCompile(`tentmaker`)
	reContainerUser  = regexp.MustCompile(`(--user|-u)(\s+|=)["']?1000\b`)
	reContainerImg   = regexp.MustCompile(`^\s*image:\s*["']?([^\s"']+)["']?`)
	reContainerOpt   = regexp.MustCompile(`^\s*options:\s*(.+)$`)
	reJobHeader      = regexp.MustCompile(`^  ([A-Za-z0-9_-]+):\s*$`)
	reTimeout        = regexp.MustCompile(`^\s*timeout-minutes:\s*\d+`)
	rePullRequestEvt = regexp.MustCompile(`(?m)^\s*pull_request(_target)?\s*:|^\s*-\s*pull_request\b|\[[^\]]*\bpull_request\b`)
	reConcurrency    = regexp.MustCompile(`(?m)^concurrency\s*:`)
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
		auditWorkflowFile(rel, string(data), add)
	}
}

func auditWorkflowFile(rel, text string, add func(Finding)) {
	if rePullRequestEvt.MatchString(text) && !reConcurrency.MatchString(text) {
		add(Finding{
			Category: "ci",
			Severity: "medium",
			Rule:     "ci.missing-concurrency",
			File:     rel,
			Line:     1,
			Message:  "pull_request workflow has no concurrency group to cancel superseded runs",
			Fix:      "add top-level concurrency with cancel-in-progress: ${{ github.event_name == 'pull_request' }}",
		})
	}

	lines := strings.Split(text, "\n")
	inJobs := false
	jobName := ""
	jobLine := 0
	jobHasTimeout := false
	jobIsReusable := false
	jobUsesTM := false
	jobHasContainer := false
	jobContainerLine := 0
	jobOptions := ""
	jobOptionsLine := 0

	flushJob := func() {
		if jobName == "" {
			return
		}
		if !jobHasTimeout && !jobIsReusable {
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
		if jobHasContainer {
			if reContainerUser.MatchString(jobOptions) {
				line := jobOptionsLine
				if line == 0 {
					line = jobContainerLine
				}
				add(Finding{
					Category: "ci",
					Severity: "high",
					Rule:     "ci.container-user-1000",
					File:     rel,
					Line:     line,
					Message:  fmt.Sprintf("job %q passes --user 1000 in container.options, which breaks rootless Podman /__w/_actions access", jobName),
					Fix:      "remove --user 1000 from container.options and drop privileges inside the test step if needed",
				})
			}
			if jobUsesTM && !strings.Contains(jobOptions, "TENTMAKER_JOBS") {
				add(Finding{
					Category: "ci",
					Severity: "medium",
					Rule:     "ci.missing-tentmaker-jobs",
					File:     rel,
					Line:     jobContainerLine,
					Message:  fmt.Sprintf("container job %q on Tentmaker does not forward TENTMAKER_JOBS", jobName),
					Fix:      "add --env TENTMAKER_JOBS to container.options so test runners match the slot CPU budget",
				})
			}
			if !strings.Contains(jobOptions, "--init") {
				add(Finding{
					Category: "ci",
					Severity: "low",
					Rule:     "ci.missing-container-init",
					File:     rel,
					Line:     jobContainerLine,
					Message:  fmt.Sprintf("container job %q omits --init in container.options", jobName),
					Fix:      "add --init to container.options so zombie child processes are reaped",
				})
			}
		}
	}

	for i, raw := range lines {
		lineNo := i + 1
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(raw, "jobs:") {
			inJobs = true
			continue
		}
		if inJobs && len(raw) > 0 && raw[0] != ' ' && raw[0] != '\t' {
			flushJob()
			jobName = ""
			inJobs = false
			continue
		}
		if !inJobs {
			continue
		}
		if m := reJobHeader.FindStringSubmatch(raw); m != nil {
			flushJob()
			jobName = m[1]
			jobLine = lineNo
			jobHasTimeout = false
			jobIsReusable = false
			jobUsesTM = false
			jobHasContainer = false
			jobContainerLine = 0
			jobOptions = ""
			jobOptionsLine = 0
			continue
		}
		if jobName == "" {
			continue
		}
		if strings.HasPrefix(raw, "    uses:") {
			jobIsReusable = true
		}
		if reTimeout.MatchString(raw) {
			jobHasTimeout = true
		}
		if strings.HasPrefix(trimmed, "runs-on:") {
			if reRunsOnTM.MatchString(raw) {
				jobUsesTM = true
			} else if reRunsOnHosted.MatchString(raw) {
				add(Finding{
					Category: "ci",
					Severity: "low",
					Rule:     "ci.hosted-runner",
					File:     rel,
					Line:     lineNo,
					Message:  fmt.Sprintf("job %q runs on a GitHub-hosted runner", jobName),
					Fix:      "for private repos, run `tentmaker migrate` to move eligible jobs onto your Tentmaker pool",
				})
			}
		}
		if strings.HasPrefix(raw, "    container:") {
			jobHasContainer = true
			jobContainerLine = lineNo
			rest := strings.TrimSpace(strings.TrimPrefix(raw, "    container:"))
			if rest != "" {
				checkContainerImage(rel, lineNo, jobName, strings.Trim(rest, `"'`), add)
			}
		}
		if jobHasContainer {
			if m := reContainerImg.FindStringSubmatch(raw); m != nil {
				checkContainerImage(rel, lineNo, jobName, m[1], add)
			}
			if m := reContainerOpt.FindStringSubmatch(raw); m != nil {
				jobOptions = m[1]
				jobOptionsLine = lineNo
			}
		}
	}
	flushJob()
}

func checkContainerImage(rel string, line int, job, img string, add func(Finding)) {
	if img == "" || strings.Contains(img, "${{") {
		return
	}
	// Strip digest if present.
	if strings.Contains(img, "@sha256:") {
		return
	}
	colon := strings.LastIndex(img, ":")
	slash := strings.LastIndex(img, "/")
	if colon < slash || strings.HasSuffix(img, ":latest") {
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
	reGoTestFunc    = regexp.MustCompile(`^func\s+Test[A-Za-z0-9_]*\s*\(`)
	reGoSleep       = regexp.MustCompile(`time\.Sleep\(\s*([0-9]+)\s*\*\s*time\.(Second|Millisecond)`)
	rePySleep       = regexp.MustCompile(`\btime\.sleep\(\s*([0-9.]+)\s*\)`)
	reJSSleep       = regexp.MustCompile(`setTimeout\s*\([^,]+,\s*([0-9]+)\s*\)`)
	reSkipCall      = regexp.MustCompile(`\b(pytest\.skip|it\.skip|test\.skip|describe\.skip)\s*\(`)
	reTautology     = regexp.MustCompile(`\b(assert\s+True\b|assert\.True\([^,]+,\s*true\)|expect\(\s*true\s*\)\.toBe\(\s*true\s*\)|assert\.equal\(\s*true\s*,\s*true\s*\))`)
	reAnyAssertion  = regexp.MustCompile(`(?i)\b(errorf?|fatalf?|fail(now)?|assert|expect|require|should|panic|equal|deepEqual|match|throws|rejects|check)\b`)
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
		ents, err := f.ReadDir(512)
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

// stripGoStrings replaces Go double-quoted and raw backtick string literals
// with spaces while preserving newlines so fixture strings inside Go tests do
// not trigger false positives and line numbers stay exact.
func stripGoStrings(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inRaw, inQuote, inLineComment, inBlockComment := false, false, false, false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
			continue
		}
		if inBlockComment {
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlockComment = false
				b.WriteString("  ")
				i++
			} else if c == '\n' {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
			continue
		}
		if inRaw {
			if c == '`' {
				inRaw = false
				b.WriteByte(' ')
			} else if c == '\n' {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
			continue
		}
		if inQuote {
			if c == '\\' && i+1 < len(src) {
				b.WriteString("  ")
				i++
			} else if c == '"' {
				inQuote = false
				b.WriteByte(' ')
			} else if c == '\n' {
				inQuote = false
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			inLineComment = true
			b.WriteString("  ")
			i++
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			inBlockComment = true
			b.WriteString("  ")
			i++
			continue
		}
		if c == '`' {
			inRaw = true
			b.WriteByte(' ')
			continue
		}
		if c == '"' {
			inQuote = true
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func auditTestFile(rel, text string, add func(Finding)) {
	isGo := strings.HasSuffix(rel, "_test.go")
	isPy := strings.HasSuffix(rel, ".py")
	scanText := text
	if isGo {
		scanText = stripGoStrings(text)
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
		if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if isGo && reGoTestFunc.MatchString(raw) {
			testFuncs++
		} else if isPy && strings.HasPrefix(trimmed, "def test_") {
			testFuncs++
		} else if !isGo && !isPy && (strings.HasPrefix(trimmed, "test(") || strings.HasPrefix(trimmed, "it(")) {
			testFuncs++
		}

		if reAnyAssertion.MatchString(raw) {
			hasAssertion = true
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

func auditPR(ctx context.Context, root *os.Root, dir, base string, maxLines int, git GitRunner, rep *Report, add func(Finding)) {
	if base == "" {
		for _, cand := range []string{"origin/main", "main", "origin/master", "master"} {
			if _, err := git(ctx, dir, nil, "rev-parse", "--verify", "--quiet", cand); err == nil {
				base = cand
				break
			}
		}
	}
	if base == "" {
		return
	}
	rep.Base = base

	// Compare branch + working tree changes against the real merge-base so
	// unrelated commits that landed on base are never blamed on this PR.
	diffRef := base
	if mb, err := git(ctx, dir, nil, "merge-base", base, "HEAD"); err == nil {
		if trimmed := strings.TrimSpace(mb); trimmed != "" {
			diffRef = trimmed
		}
	}
	out, err := git(ctx, dir, nil, "diff", "--numstat", diffRef)
	if err != nil {
		return
	}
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
