package cli

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/Students-of-Local/tentmaker/internal/audit"
)

const usageAudit = `tentmaker audit [PATH] [--base REF] [--max-lines N] [--json]

Check a local repository for slow or broken CI workflows, vacuous or
sleep-heavy tests, and PR-craft issues (oversized diffs, missing tests,
conflict markers, secret files). Read-only, offline, no root needed.

Exits 0 when there are no high-severity findings (ready: true), and 1
when any high-severity finding blocks a PR.`

type auditResult struct {
	audit.Report
}

func (r auditResult) exitCode() int {
	if !r.Ready {
		return ExitFailed
	}
	return ExitOK
}

func (a *app) cmdAudit(args []string) (any, error) {
	f := a.flags("audit", usageAudit)
	base := f.String("base", "", "git base ref for PR diff checks (default: origin/main or main)")
	maxLines := f.Int("max-lines", 400, "recommended maximum added lines for a single PR")
	pos, err := a.parse(f, args)
	if err != nil {
		return nil, err
	}
	if *maxLines <= 0 {
		return nil, &cliError{code: ExitUsage, msg: "--max-lines must be positive", fix: "pass a positive line limit, like --max-lines 400"}
	}
	if len(pos) > 1 {
		return nil, &cliError{code: ExitUsage, msg: "audit takes at most one path", fix: "run: tentmaker audit [PATH]"}
	}
	dir := ""
	if len(pos) == 1 {
		dir = pos[0]
	}
	rep, err := a.auditRepo(a.ctx, dir, *base, *maxLines)
	if err != nil {
		return nil, err
	}
	if !a.json {
		a.printAudit(rep)
	}
	return auditResult{rep}, nil
}

func (a *app) auditRepo(ctx context.Context, dir, base string, maxLines int) (audit.Report, error) {
	if dir == "" {
		wd, err := a.env.Getwd()
		if err != nil {
			return audit.Report{}, fail("pass a repository path: tentmaker audit PATH", "%v", err)
		}
		dir = wd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return audit.Report{}, fail("", "%v", err)
	}
	var gitFn audit.GitRunner
	if a.env.Git != nil {
		gitFn = a.env.Git
	}
	rep, err := audit.Run(ctx, audit.Options{
		Dir:        abs,
		Base:       base,
		MaxPRLines: maxLines,
		Git:        gitFn,
	})
	if err != nil {
		return audit.Report{}, fail("pass a readable repository directory", "%v", err)
	}
	return rep, nil
}

func (a *app) printAudit(rep audit.Report) {
	w := a.env.Stdout
	status := "ready"
	if !rep.Ready {
		status = "not ready"
	}
	fmt.Fprintf(w, "audit %s: %s (%d high, %d medium, %d low; %d workflows, %d test files)\n",
		rep.Path, status, rep.Summary.High, rep.Summary.Medium, rep.Summary.Low,
		rep.Summary.Workflows, rep.Summary.TestFiles)
	if rep.Base != "" {
		fmt.Fprintf(w, "pr diff vs %s: %d files, +%d lines\n", rep.Base, rep.Summary.ChangedFiles, rep.Summary.ChangedLines)
	}
	for _, f := range rep.Findings {
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		if loc != "" {
			fmt.Fprintf(w, "  [%s] %s (%s): %s\n", f.Severity, f.Rule, loc, f.Message)
		} else {
			fmt.Fprintf(w, "  [%s] %s: %s\n", f.Severity, f.Rule, f.Message)
		}
		fmt.Fprintf(w, "         fix: %s\n", f.Fix)
	}
}
