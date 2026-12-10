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
}
