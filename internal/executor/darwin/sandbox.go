package darwin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/core"
)

const guestSandboxWork = "/tmp/tentmaker-work"

var _ core.Sandboxer = (*Executor)(nil)

// Exec implements core.Sandboxer by running req.Argv inside a live macOS or
// Linux Tart sandbox VM via `tart exec`, streaming stdin/stdout/stderr.
func (e *Executor) Exec(ctx context.Context, name string, req core.SandboxExec, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(req.Argv) == 0 {
		return -1, errors.New("sandbox exec requires a command")
	}
	rel, err := req.WorkDir()
	if err != nil {
		return -1, err
	}
	workDir := guestSandboxWork
	if rel != "." && rel != "" {
		workDir = path.Join(guestSandboxWork, rel)
	}

	e.mu.Lock()
	j, ok := e.jobs[name]
	ended := ok && j.ended
	e.mu.Unlock()
	if !ok || ended || j.kind != core.KindSandbox {
		return -1, fmt.Errorf("sandbox %s is not running", name)
	}

	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(args, j.vm, "/bin/sh", "-c", `cd "$1" && shift && exec "$@"`, "_", workDir)
	args = append(args, req.Argv...)

	timeout := req.Timeout
	if timeout < 0 {
		timeout = 0
	}
	c := Cmd{Path: e.tartPath(), Args: args, Env: e.env(), Timeout: timeout}
	if st, ok := e.t.(StreamTools); ok {
		return st.Stream(ctx, c, stdin, stdout, stderr)
	}
	if stdin != nil {
		b, err := io.ReadAll(io.LimitReader(stdin, 64<<20))
		if err != nil {
			return -1, err
		}
		c.Stdin = b
	}
	if c.Timeout == 0 {
		c.Timeout = 30 * time.Minute
	}
	res, err := e.t.Run(ctx, c)
	if stdout != nil && res.Stdout != "" {
		_, _ = io.WriteString(stdout, res.Stdout)
	}
	if stderr != nil && res.Stderr != "" {
		_, _ = io.WriteString(stderr, res.Stderr)
	}
	if err != nil && res.Code < 0 {
		return -1, err
	}
	return res.Code, nil
}
