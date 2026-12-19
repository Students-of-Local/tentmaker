package cli

import (
	"fmt"
	"path/filepath"

	"github.com/Students-of-Local/tentmaker/internal/config"
	"github.com/Students-of-Local/tentmaker/internal/mobile"
)

const usageInit = `tentmaker init mobile [PATH] [--write] [--device-tests] [--device-family universal|iphone|ipad] [--sign-mode unsigned|api-key|p12] [--json]

Detect a mobile repository (Xcode, Gradle, Flutter, React Native, Expo,
Capacitor) and preview or write cached Tentmaker Android and iOS/iPadOS workflows.
Use --device-tests alone for native simulator and emulator checks instead of packaging.`

func (a *app) cmdInit(args []string) (any, error) {
	if len(args) == 0 {
		return nil, usage("tentmaker init mobile [PATH] [--write]", "init needs a target: mobile")
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(a.env.Stdout, usageInit)
		return nil, nil
	}
	if args[0] != "mobile" {
		return nil, usage("tentmaker init mobile [PATH] [--write]", "unknown init target %q", args[0])
	}
	f := a.flags("init mobile", usageInit)
	tests := f.Bool("device-tests", false, "generate native device tests only")
	write := f.Bool("write", false, "write workflow files into the repository")
	family := f.String("device-family", "universal", "universal, iphone or ipad")
	signMode := f.String("sign-mode", "unsigned", "unsigned, api-key or p12")
	pos, err := a.parse(f, args[1:])
	if err != nil {
		return nil, err
	}
	dir := "."
	if len(pos) > 0 {
		dir = pos[0]
	} else if wd, err := a.env.Getwd(); err == nil {
		dir = wd
	}
	var p mobile.Project
	var files []mobile.GeneratedFile
	if *tests {
		if *family != "universal" || *signMode != "unsigned" {
			return nil, usage("omit packaging options", "--device-tests uses the runner's test devices and debug configuration")
		}
		p, files, err = mobile.DeviceTests(dir)
	} else {
		p = mobile.Detect(dir)
		if !p.HasAndroid && !p.HasIOS {
			return nil, fail("run from a repo with android/, ios/, pubspec.yaml, or an Xcode/Gradle project", "no Android or iOS/iPadOS project found in %s", dir)
		}
		files, err = mobile.GenerateWorkflows(p, mobile.WorkflowOpts{DeviceFamily: *family, SignMode: *signMode})
	}
	if err != nil {
		return nil, usage("see tentmaker init mobile --help", "%v", err)
	}
	var written []string
	if *write {
		for _, gf := range files {
			dst := filepath.Join(dir, gf.Path)
			if err := config.WriteAtomic(dst, []byte(gf.Content), 0o644); err != nil {
				return nil, fail("check directory permissions", "write %s: %v", gf.Path, err)
			}
			written = append(written, gf.Path)
		}
	}
	if !a.json {
		a.out("detected %s mobile project (android=%v ios=%v)\n", p.Stack, p.HasAndroid, p.HasIOS)
		for _, gf := range files {
			action := "would write"
			if *write {
				action = "wrote"
			}
			a.out("  %s %s\n", action, gf.Path)
		}
	}
	return struct {
		OK      bool                   `json:"ok"`
		Project mobile.Project         `json:"project"`
		Files   []mobile.GeneratedFile `json:"files"`
		Written []string               `json:"written,omitempty"`
	}{true, p, files, written}, nil
}
