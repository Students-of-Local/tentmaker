package mobile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectStacksAndGenerateWorkflows(t *testing.T) {
	t.Parallel()
	// Flutter repo with Android + iOS workspace.
	fl := t.TempDir()
	_ = os.WriteFile(filepath.Join(fl, "pubspec.yaml"), []byte("name: demo\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(fl, "android"), 0o755)
	_ = os.WriteFile(filepath.Join(fl, "android", "gradlew"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.MkdirAll(filepath.Join(fl, "ios", "Runner.xcworkspace"), 0o755)

	p := Detect(fl)
	if p.Stack != StackFlutter || !p.HasAndroid || !p.HasIOS || p.Scheme != "Runner" {
		t.Fatalf("Detect(flutter) = %+v", p)
	}
	wfs, err := GenerateWorkflows(p, WorkflowOpts{DeviceFamily: "ipad", SignMode: "unsigned"})
	if err != nil || len(wfs) != 2 {
		t.Fatalf("GenerateWorkflows = %d, %v", len(wfs), err)
	}
	if !strings.Contains(wfs[0].Content, `"self-hosted","tentmaker","linux","android"`) || !strings.Contains(wfs[0].Content, "pull_request.head.repo.fork") {
		t.Fatalf("android workflow missing fork-safe tentmaker labels:\n%s", wfs[0].Content)
	}
	if !strings.Contains(wfs[1].Content, "TARGETED_DEVICE_FAMILY=2") || !strings.Contains(wfs[1].Content, `"macOS","ARM64","ios"`) {
		t.Fatalf("ios workflow missing iPad device family or Apple silicon labels:\n%s", wfs[1].Content)
	}
	if swfs, err := GenerateWorkflows(p, WorkflowOpts{SignMode: "p12"}); err != nil || !strings.Contains(swfs[0].Content, "jarsigner") || !strings.Contains(swfs[1].Content, "security -i") {
		t.Fatalf("signed workflows missing jarsigner or stdin security -i: %v", err)
	}
	if _, err := GenerateWorkflows(p, WorkflowOpts{SignMode: "bogus"}); err == nil {
		t.Fatal("accepted invalid sign mode")
	}

	// Managed Expo repo.
	ex := t.TempDir()
	_ = os.WriteFile(filepath.Join(ex, "package.json"), []byte(`{"dependencies":{"expo":"52.0.0"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(ex, "app.json"), []byte(`{"expo":{"name":"Demo"}}`), 0o644)
	if ep := Detect(ex); ep.Stack != StackExpo || !ep.HasAndroid || !ep.HasIOS {
		t.Fatalf("Detect(expo) = %+v", ep)
	}

	// Fast Apple CI flags and concurrency/timeout in generated iOS workflow.
	for _, want := range []string{
		"concurrency:",
		"timeout-minutes: 30",
		"-parallelizeTargets",
		`-jobs "${TENTMAKER_JOBS:-4}"`,
		`-clonedSourcePackagesDirPath "${TENTMAKER_SPM_CLONED_PACKAGES:-build/spm-checkouts}"`,
		`CLANG_MODULE_CACHE_PATH="${CLANG_MODULE_CACHE_PATH:-build/clang-modules}"`,
	} {
		if !strings.Contains(wfs[1].Content, want) {
			t.Errorf("ios workflow missing fast Apple CI setting %q:\n%s", want, wfs[1].Content)
		}
	}

	// SwiftPM macOS repo generates parallel Apple CI workflow.
	spm := t.TempDir()
	_ = os.WriteFile(filepath.Join(spm, "Package.swift"), []byte("// swift-tools-version: 6.0\nlet pkg = Package(name: \"FastTool\", platforms: [.macOS(.v14)])\n"), 0o644)
	sp := Detect(spm)
	if !sp.HasSwiftPM || !sp.HasMacOS || sp.HasIOS {
		t.Fatalf("Detect(swiftpm) = %+v", sp)
	}
	sw, err := GenerateWorkflows(sp, WorkflowOpts{})
	if err != nil || len(sw) != 1 || sw[0].Path != ".github/workflows/tentmaker-apple.yml" {
		t.Fatalf("GenerateWorkflows(swiftpm) = %+v, %v", sw, err)
	}
	if !strings.Contains(sw[0].Content, `swift test --parallel --num-workers "${TENTMAKER_JOBS:-4}"`) {
		t.Fatalf("swiftpm workflow missing parallel test command:\n%s", sw[0].Content)
	}
}
