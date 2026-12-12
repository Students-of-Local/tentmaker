package mobile

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestDeviceTests(t *testing.T) {
	dir := t.TempDir()
	mkdir := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, path), 0755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, path), []byte(text), 0755); err != nil {
			t.Fatal(err)
		}
	}
	type step struct {
		Run, If, Uses string
		With          map[string]string
	}
	type job struct {
		If, Needs string
		Steps     []step
		Labels    []string `yaml:"runs-on"`
	}
	generate := func(want ...string) map[string]job {
		t.Helper()
		_, files, err := DeviceTests(dir)
		if len(want) == 0 {
			if err == nil || len(files) != 0 {
				t.Fatalf("expected rejection, got %v", files)
			}
			return nil
		}
		if err != nil || len(files) != 1 {
			t.Fatalf("workflow: %v %v", files, err)
		}
		var flow struct {
			Jobs        map[string]job
			Concurrency map[string]string
		}
		if err := yaml.Unmarshal([]byte(files[0].Content), &flow); err != nil {
			t.Fatal(err)
		}
		if len(flow.Jobs) != len(want) || !strings.Contains(flow.Concurrency["group"], "github.event.pull_request.number || github.run_id") || flow.Concurrency["cancel-in-progress"] != "${{ github.event_name == 'pull_request' }}" {
			t.Fatal(files[0].Content)
		}
		for _, osName := range want {
			j := flow.Jobs[osName]
			if j.Needs != "" || len(j.Steps) != 3 || j.Steps[2].If != "failure()" || j.Steps[2].With["path"] == "" || j.Steps[0].With["persist-credentials"] != "false" {
				t.Fatal(j)
			}
			if strings.Join(strings.Fields(j.If), " ") != `github.event_name == 'workflow_dispatch' || (github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository && contains(fromJSON('["OWNER","MEMBER","COLLABORATOR"]'), github.event.pull_request.author_association))` {
				t.Fatal(j.If)
			}
			device := map[string]string{"ios": "ios-simulator", "android": "android-emulator"}[osName]
			if !strings.Contains(strings.Join(j.Labels, ","), device) || !strings.HasPrefix(j.Steps[2].Uses, "actions/upload-artifact@") {
				t.Fatal(j)
			}
			if strings.Contains(j.Steps[1].Run, "Release") || strings.Contains(files[0].Content, "secrets.") {
				t.Fatal(j)
			}
		}
		return flow.Jobs
	}
	generate()
	jvm := t.TempDir()
	if err := os.WriteFile(filepath.Join(jvm, "gradlew"), nil, 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := DeviceTests(jvm); err == nil {
		t.Fatal("accepted an unrelated Gradle wrapper")
	}
	mkdir("apps/android/app/src/main")
	write("apps/android/app/src/main/AndroidManifest.xml", "<manifest/>")
	write("apps/android/build.gradle", "")
	generate()
	stub := `#!/bin/bash
printf '%s\n' "$@"
exit "$STATUS"
`
	write("apps/android/gradlew", stub)
	generate("android")
	write("Package.swift", "let platforms = [.iOS(.v17)]")
	generate()
	mkdir("apps/ios/Reader's App.xcodeproj/xcshareddata/xcschemes")
	generate()
	write("apps/ios/Reader's App.xcodeproj/xcshareddata/xcschemes/Reader's App.xcscheme", "<Scheme/>")
	jobs := generate("android", "ios")
	if p := Detect(dir); p.HasAndroid || p.IOSProject != "" || !p.HasSwiftPM {
		t.Fatal(p)
	}
	plain := t.TempDir()
	if err := os.WriteFile(filepath.Join(plain, "Package.swift"), []byte("let platforms = [.iOS(.v17)]"), 0644); err != nil {
		t.Fatal(err)
	}
	before, err := GenerateWorkflows(Detect(plain), WorkflowOpts{})
	if err != nil {
		t.Fatal(err)
	}
	after, err := GenerateWorkflows(Detect(dir), WorkflowOpts{})
	if err != nil || !slices.Equal(before, after) {
		t.Fatalf("packaging changed: %v", err)
	}
	mkdir("apps/ios/${{ github.ref }}.xcworkspace")
	generate()
	if runtime.GOOS == "windows" {
		return
	}
	write("xcodebuild", stub)
	for platform, args := range map[string][]string{
		"ios":     {"test", "-project", "apps/ios/Reader's App.xcodeproj", "-scheme", "Reader's App", "platform=iOS Simulator,name=iPhone 17,OS=latest", "-jobs", "6", "-maximum-parallel-testing-workers"},
		"android": {"testDebugUnitTest", "connectedDebugAndroidTest", "--max-workers=6"},
	} {
		for _, status := range []string{"0", "7"} {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			cmd := exec.CommandContext(ctx, "bash", "-ec", jobs[platform].Steps[1].Run)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "TENTMAKER_JOBS=6", "TENTMAKER_SIMULATOR=iPhone 17", "RUNNER_TEMP=" + dir, "STATUS=" + status}
			out, err := cmd.CombinedOutput()
			cancel()
			if (err == nil) != (status == "0") || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != int(status[0]-'0') {
				t.Fatalf("%s: %s %v", platform, out, err)
			}
			for _, arg := range args {
				if !strings.Contains("\n"+string(out), "\n"+arg+"\n") {
					t.Fatalf("%s missing %q in %s", platform, arg, out)
				}
			}
		}
	}
}
