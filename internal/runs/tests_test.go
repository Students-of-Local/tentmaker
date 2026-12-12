package runs

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func tested(id, sha, ref, concl string, at int, total int, failures ...string) Record {
	r := Record{ID: id, Kind: "runner", Repo: "o/r", Workflow: "ci", Job: "test", Device: "box", SHA: sha, Ref: ref,
		Conclusion: concl, EndedAt: t0.Add(time.Duration(at) * time.Minute)}
	r.Tests = &TestSummary{Total: total, Failed: len(failures), Passed: total - len(failures), Failures: failures, Suites: []string{"pkg"}}
	return r
}

func TestStoreTests(t *testing.T) {
	t.Parallel()
	s := Open(t.TempDir(), 10)
	if err := s.PutTests("tm-box-1", TestResults{Cases: []TestCase{{Name: "A", Status: TestFailed}}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PutTests before the record = %v", err)
	}
	if err := s.Add(Record{ID: "tm-box-1", Repo: "o/r", Device: "box", Conclusion: Failure}, nil); err != nil {
		t.Fatal(err)
	}
	cases := []TestCase{{Suite: "pkg", Name: "TestOK", Status: TestPassed}}
	for i := 0; i < MaxFailedCases+3; i++ {
		cases = append(cases, TestCase{Suite: "pkg", Name: "TestBad" + string(rune('a'+i%26)) + strings.Repeat("x", i/26),
			Status: TestFailed, Message: "token ghp_" + strings.Repeat("A", 36) + " " + strings.Repeat("m", 2*MaxMessage)})
	}
	if err := s.PutTests("tm-box-1", TestResults{Cases: cases}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Tests("tm-box-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Cases) != MaxFailedCases+1 || got.Dropped != 3 || got.Cases[0].Status != TestFailed {
		t.Fatalf("cases = %d, dropped = %d", len(got.Cases), got.Dropped)
	}
	m := got.Cases[0].Message
	if strings.Contains(m, "ghp_") || !strings.Contains(m, Mask) || len(m) > MaxMessage {
		t.Fatalf("message not redacted and capped: %d %q", len(m), m[:60])
	}
	r, _ := s.Get("tm-box-1")
	if r.Tests == nil || r.Tests.Failed != MaxFailedCases || r.Tests.Passed != 1 || len(r.Tests.Failures) != MaxSummaryFailures || !r.Tests.Truncated {
		t.Fatalf("summary = %+v", r.Tests)
	}
	if _, err := s.Tests("../x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bad id = %v", err)
	}
}

func TestMergePrefersJUnit(t *testing.T) {
	a := TestResults{Cases: []TestCase{{Suite: "p", Name: "T", Status: TestFailed, Source: SourceGoTestJSON}}}
	b := TestResults{Cases: []TestCase{{Suite: "p", Name: "T", Status: TestFailed, Message: "boom", Source: SourceJUnit},
		{Suite: "p", Name: "U", Status: TestPassed, Source: SourceJUnit}}}
	m := a.Merge(b)
	if len(m.Cases) != 2 || m.Cases[0].Message != "boom" {
		t.Fatalf("merged = %+v", m.Cases)
	}
	s := m.Summary()
	if s.Total != 2 || s.Failed != 1 || len(s.Sources) != 1 {
		t.Fatalf("summary = %+v", s)
	}
}

func TestCappedNames(t *testing.T) {
	long := strings.Repeat("n", 200<<10)
	c := TestResults{Cases: []TestCase{{Suite: long, Name: long, File: long, Status: TestFailed}}}.Capped().Cases[0]
	if len(c.Suite) > MaxName || len(c.Name) > MaxName || len(c.File) > MaxName {
		t.Fatalf("suite %d, name %d, file %d bytes", len(c.Suite), len(c.Name), len(c.File))
	}
}

func TestFlakySameCommit(t *testing.T) {
	recs := []Record{
		tested("tm-box-1", "abcdef1234", "refs/heads/main", Failure, 1, 3, "pkg.TestNet"),
		tested("tm-box-2", "abcdef1234", "refs/heads/main", Success, 5, 3),
		// Another job on the same commit doesn't count.
		func() Record {
			r := tested("tm-box-3", "abcdef1234", "", Failure, 6, 3, "pkg.TestDisk")
			r.Job = "lint"
			return r
		}(),
		func() Record { r := tested("tm-box-4", "abcdef1234", "", Success, 7, 3); r.Job = "build"; return r }(),
	}
	got := Flaky(recs)
	if len(got) != 1 || got[0].Test != "pkg.TestNet" || got[0].Reason != FlakySameCommit || got[0].Runs[1] != "tm-box-2" {
		t.Fatalf("flaky = %+v", got)
	}
	// A cut summary says nothing about the test.
	recs[1].Tests.Truncated = true
	if got := Flaky(recs[:2]); len(got) != 0 {
		t.Fatalf("flaky from a cut summary = %+v", got)
	}
	// Nor does a rerun that did not report the test's package whole: here
	// TestNet's events fell out of the log tail.
	rerun := TestResults{Cases: []TestCase{{Suite: "pkg", Name: "TestOther", Status: TestPassed, Partial: true},
		{Suite: "other", Name: "TestY", Status: TestPassed}}}
	recs[1].Tests = rerun.Summary()
	if got := Flaky(recs[:2]); len(got) != 0 || recs[1].Tests.Truncated {
		t.Fatalf("flaky from a rerun without pkg = %+v", got)
	}
}

func TestFlakyFlips(t *testing.T) {
	var recs []Record
	for i, f := range []bool{false, true, false, true, false} {
		var fails []string
		concl := Success
		if f {
			fails, concl = []string{"pkg.TestRace"}, Failure
		}
		recs = append(recs, tested("tm-box-"+string(rune('a'+i)), "sha000000"+string(rune('a'+i)), "refs/heads/main", concl, i, 4, fails...))
	}
	got := Flaky(recs)
	if len(got) != 1 || got[0].Reason != FlakyFlipped || got[0].Flips != 4 || got[0].Ref != "refs/heads/main" {
		t.Fatalf("flaky = %+v", got)
	}
	// A test that broke once and stayed broken is not flaky.
	steady := []Record{
		tested("tm-box-1", "1111111a", "refs/heads/main", Success, 1, 2),
		tested("tm-box-2", "1111111b", "refs/heads/main", Failure, 2, 2, "pkg.TestX"),
		tested("tm-box-3", "1111111c", "refs/heads/main", Failure, 3, 2, "pkg.TestX"),
	}
	if got := Flaky(steady); len(got) != 0 {
		t.Fatalf("steady failure called flaky: %+v", got)
	}
}

func TestLogExcerpt(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 40; i++ {
		b.WriteString("2026-11-22T10:00:00.1234567Z line\n")
	}
	b.WriteString("2026-11-22T10:00:01.0000000Z --- FAIL: TestParse (0.01s)\n")
	for i := 1; i <= 40; i++ {
		b.WriteString("after\n")
	}
	lines, at := LogExcerpt([]byte(b.String()))
	if at != 41 || len(lines) != WhyBefore+1+WhyAfter || lines[WhyBefore] != "--- FAIL: TestParse (0.01s)" {
		t.Fatalf("at = %d, %d lines, error line %q", at, len(lines), lines[WhyBefore])
	}
	lines, at = LogExcerpt([]byte(strings.Repeat("nothing wrong\n", 50)))
	if at != 0 || len(lines) != WhyFallback {
		t.Fatalf("fallback at = %d, %d lines", at, len(lines))
	}
}

func TestWhy(t *testing.T) {
	rec := tested("tm-box-9", "abcdef1234", "refs/heads/main", Failure, 10, 8,
		"pkg.T1", "pkg.T2", "pkg.T3", "pkg.T4", "pkg.T5", "pkg.T6")
	rec.FailedStep, rec.RunID = "go test", 77
	var tr TestResults
	for i := 1; i <= 6; i++ {
		tr.Cases = append(tr.Cases, TestCase{Suite: "pkg", Name: "T" + string(rune('0'+i)), Status: TestFailed,
			Message: "want 1, got 2 token=ghp_" + strings.Repeat("B", 36), Detail: strings.Repeat("stack\n", 30)})
	}
	log := []byte("setup\n##[group]Run go test\n--- FAIL: T1\n    x_test.go:9: want 1, got 2\nFAIL\n")
	a := Why(rec, &tr, log, nil)
	if a.FailedStep != "go test" || a.SHA != "abcdef1234" || a.Ref != "refs/heads/main" || a.RunID != 77 {
		t.Fatalf("answer = %+v", a)
	}
	if len(a.Failures) != WhyMaxFailures || a.MoreFailures != 1 || a.Failures[0].Test != "pkg.T1" {
		t.Fatalf("failures = %+v more %d", a.Failures, a.MoreFailures)
	}
	if strings.Contains(a.Failures[0].Message, "ghp_") || strings.Count(a.Failures[0].Detail, "\n") > WhyDetailLines {
		t.Fatalf("failure not redacted or cut: %+v", a.Failures[0])
	}
	if a.ErrorLine != 3 || a.Log[0] != "setup" || a.Flaky {
		t.Fatalf("log = %q at %d, flaky %v", a.Log, a.ErrorLine, a.Flaky)
	}
	// The same job passed on the same commit: it looks flaky.
	pass := tested("tm-box-10", "abcdef1234", "refs/heads/main", Success, 12, 8)
	if a := Why(rec, &tr, log, []Record{pass}); !a.Flaky || !strings.Contains(a.FlakyReason, "tm-box-10") {
		t.Fatalf("flaky = %v %q", a.Flaky, a.FlakyReason)
	}
	// Without the kept cases, the record's summary names the failures.
	if a := Why(rec, nil, nil, nil); len(a.Failures) != 5 || a.Failures[0].Test != "pkg.T1" || a.Log == nil {
		t.Fatalf("summary failures = %+v", a)
	}
}

func TestWhyKeepsBuildFailureBeforeCleanup(t *testing.T) {
	t.Parallel()
	for _, diagnostic := range []string{
		"src/plugin.cpp(42,9): error C2065: 'name': undeclared identifier",
		"Build.cs(137,25): error CS0103: The name 'item' does not exist in the current context",
		"app/src/main/kotlin/org/acme/Demo.kt:42:9 Unresolved reference 'project'.",
		"FAIL: test_url (tests.TestURL.test_url)",
		"source.swift:28:3: error: undeclared identifier",
		`C:\work tree\lib.h(21): fatal error C1083: Cannot open include file`,
		"1>src/my app/Build.cs(1,2): error CS1002: Missing semicolon",
		"e: file:///my app/Demo.kt:42:9 Unresolved reference: project",
		"ERROR: test_url (tests.TestURL)",
		"FAIL: test_url (tests.TestURL.test_url) (scheme='https')",
		"e: file:///C:/work/Demo.kt:42:9 Unresolved reference: project",
		"my project/app/Demo.kt:1:2 Unresolved reference: item",
		"Debug Tools/Build.cs(42,9): error CS0103: missing name",
		"Debug Tools/Demo.kt:42:9 Unresolved reference: project",
		"e: /work/app/Demo.kt: (42, 9): Unresolved reference: project",
		"src/my app/File Name.cs(2,3): error CS1002: expected semicolon",
		"./cmd/main.go:18:6: undefined: config",
		"./my package/main.go:18:6: undefined: config",
		"FAILED tests/my suite/test_app.py::test_parse - AssertionError",
		"src/app.tsx(14,6): error TS2322: Type 'string' is not assignable to type 'number'.",
		"src/app.ts:14:6 - error TS2322: Type mismatch",
		"src/app.c:12:6: fatal error: 'missing.h' file not found",
		"FAILED tests/test_app.py::test_parse - AssertionError: mismatch",
		"npm error code ERESOLVE",
		"main.c:12:6:\x1b[m\x1b[K \x1b[01;31m\x1b[Kerror:\x1b[m\x1b[K undeclared identifier",
		"\x1b[1m\x1b[31merror[E0308]\x1b[0m: mismatched types",
	} {
		t.Run(diagnostic, func(t *testing.T) {
			log := "2026-12-10T10:00:00Z build\r\n2026-12-10T10:00:01Z " + diagnostic +
				"\r\n" + strings.Repeat("cleanup\r\n", 40) + "##[error]Process completed with exit code 1.\r\n"
			a := Why(Record{Conclusion: Failure}, nil, []byte(log), nil)
			if a.ErrorLine != 2 || len(a.Log) != 2+WhyAfter || a.Log[0] != "build" {
				t.Fatalf("first error at %d, excerpt %q", a.ErrorLine, a.Log)
			}
			if !strings.Contains(diagnostic, "\x1b") && a.Log[1] != diagnostic {
				t.Fatalf("want %q in excerpt, got %q", diagnostic, a.Log[1])
			}
			if strings.Contains(a.Log[1], "\x1b") || strings.Contains(a.Log[1], "2026-12-10") {
				t.Fatalf("unexpected formatting in %q", a.Log[1])
			}
		})
	}
}

func TestLogExcerptSkipsWarningsAndOrdinaryOutput(t *testing.T) {
	t.Parallel()
	log := "source.c:10:5: warning: missing newline\n" +
		"    foo_test.go:14: checking input\n" +
		"src/app.ts(11,4): warning TS1234: sample warning\n" +
		"npm notice read the error guide\n" +
		"FAILED to reproduce the previous bug\n" +
		"ok  example.com/demo\n"
	if _, at := LogExcerpt([]byte(log)); at != 0 {
		t.Fatalf("mistook line %d for a failure", at)
	}
}

func TestLogExcerptSkipsGoOptimization(t *testing.T) {
	for _, note := range []string{"can inline main", "leaking param: s", "leaking param content: s", "moved to heap: s", "s escapes to heap"} {
		log := "./main.go:12:6: " + note + "\n" + strings.Repeat("building\n", 40) +
			"./main.go:14:6: undefined: config\n"
		if _, at := LogExcerpt([]byte(log)); at != 42 {
			t.Errorf("%s selected line %d instead of the build failure", note, at)
		}
	}
}

func TestDiagnosticLookalikes(t *testing.T) {
	for _, note := range []string{
		"src/plugin.cpp(42,9): warning C4101: unused variable",
		"Build.cs(137,25): warning CS0168: unused variable",
		"src/plugin.cpp(42,9): note: previous declaration",
		"src/plugin.cpp(42,9): error CS0103: mixed code",
		"Build.cs(0,4): error CS0103: invalid line",
		"Build.cs(4,?): error CS0103: invalid column",
		"Build.cs(4,3): error CS12: truncated code",
		"Build.cs(4,3): error CS0103:",
		"info: Build.cs(42,9): error CS0103: previous failure",
		"INFO Build.cs(42,9): error CS0103: previous failure",
		"warning src/plugin.cpp(42,9): error C2065: previous failure",
		"previously src/plugin.cpp(42,9): error C2065: old diagnostic",
		"DEBUG app/Demo.kt:42:9 Unresolved reference 'ignored'.",
		"w: /app/Demo.kt:42:9 Unresolved reference 'ignored'.",
		"i: /work/app/Demo.kt:42:9 Unresolved reference 'ignored'.",
		"FAIL: test_url (tests.TestURL.test_url) (retrying)",
		"FAIL: test_url (tests.TestURL.test_url) (scheme=)",
		"Replaying cached diagnostic Build.cs(42,9): error CS0103: previous failure",
		"Demo.kt:42:9 Unresolved reference checks passed",
		"Demo.kt:42:9 Unresolved reference '",
		"Build.cs(42): error CS0103: missing name",
		"e: /work/app/Demo.kt: (0, 9): Unresolved reference: project",
		"e: /work/app/Demo.kt: (42, 0): Unresolved reference: project",
		"e: /work/app/Demo.kt: (42, x): Unresolved reference: project",
		"e: /work/app/Demo.kt: (42): Unresolved reference: project",
		"expected 'Build.cs(42,9): error CS0103: missing name'",
		"w: file:///app/Demo.kt:42:9 Unresolved reference 'ignored'.",
		"Demo.kt:42:9 warning: Unresolved reference 'ignored'.",
		"Demo.kt:42:0 Unresolved reference 'invalid'.",
		"Demo.kt:42:9 Unresolved references are checked later",
		"FAIL: test report (not a unittest header)",
		"FAIL: test_url (retrying)",
		"INFO: FAIL: test_url (tests.TestURL.test_url)",
	} {
		if _, at := LogExcerpt([]byte(note)); at != 0 {
			t.Errorf("selected %q without an error", note)
		}
		first := "Build.cs(1,3): error CS1002: expected semicolon"
		lines, at := LogExcerpt([]byte(note + "\n" + first + "\nFAIL: test_url (tests.TestURL)\n"))
		if at != 2 || lines[1] != first {
			t.Errorf("after %q got line %d and %q", note, at, lines)
		}
	}
}

func BenchmarkLogExcerptDiagnostics(b *testing.B) {
	for _, tc := range []struct{ name, line string }{
		{"clean", "Build target 42 succeeded, waiting for the next task.\n"},
		{"warnings", "src/plugin.cpp(42,9): warning C4101: unused variable\n"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			log := []byte(strings.Repeat(tc.line, 1024))
			b.SetBytes(int64(len(log)))
			b.ReportAllocs()
			for b.Loop() {
				LogExcerpt(log)
			}
		})
	}
}
