//go:build !windows

package darwin

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/core"
)

func TestDarwinSandboxStartExecAndStop(t *testing.T) {
	t.Parallel()
	ft := newFake()
	ft.respond = func(c Cmd) (Result, bool, error) {
		if len(c.Args) >= 2 && c.Args[0] == "exec" && strings.Contains(strings.Join(c.Args, " "), "echo hello") {
			return Result{Stdout: "hello\n", Code: 0}, true, nil
		}
		return Result{}, false, nil
	}
	e := New(Options{
		StateDir: t.TempDir(), CacheDir: t.TempDir(),
		HostArch: "arm64", Tools: ft, Sleep: func(time.Duration) {},
	})
	ctx := context.Background()
	spec := core.ExecSpec{
		Kind:        core.KindSandbox,
		Name:        "sbx-a1b2c3d4e5f6",
		Platform:    core.Platform{OS: "macos", Arch: "arm64"},
		Limits:      core.Resources{MemoryBytes: 4 << 30, CPUs: 2},
		MaxDuration: 15 * time.Minute,
	}
	if err := e.Start(ctx, spec); err != nil {
		t.Fatalf("Start KindSandbox: %v", err)
	}
	var out, errb bytes.Buffer
	code, err := e.Exec(ctx, spec.Name, core.SandboxExec{Argv: []string{"echo", "hello"}, Dir: "sub"}, strings.NewReader("in"), &out, &errb)
	if err != nil || code != 0 || out.String() != "hello\n" {
		t.Fatalf("Exec = %d, %v, out=%q", code, err, out.String())
	}
	if _, err := e.Exec(ctx, spec.Name, core.SandboxExec{Argv: []string{"ls"}, Dir: "../escape"}, nil, &out, &errb); err == nil {
		t.Fatal("accepted path traversal Dir")
	}
	if err := e.Stop(ctx, spec.Name); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
