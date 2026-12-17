package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Students-of-Local/tentmaker/internal/signing"
)

func TestBuildCLIDryRunExpiryRepoACLMCPConfinementAndExport(t *testing.T) {
	f := newFixture(t)
	f.setUp()
	repo := t.TempDir()
	_ = os.WriteFile(filepath.Join(repo, "pubspec.yaml"), []byte("name: demo\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(repo, "android"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "android", "gradlew"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.MkdirAll(filepath.Join(repo, "ios", "Runner.xcworkspace"), 0o755)

	// Unsigned iPad dry-run targets macOS with device family ipad.
	if c := f.run("", "build", "ipad", repo, "--dry-run", "--json"); c != ExitOK || !strings.Contains(f.stdout.String(), `"device_family":"ipad"`) {
		t.Fatalf("build ipad dry-run (%d): %s %s", c, f.stdout, f.stderr)
	}

	// Expired profile is refused.
	ks := filepath.Join(t.TempDir(), "rel.jks")
	_ = os.WriteFile(ks, []byte("ks"), 0o600)
	if c := f.run("unit-val-alpha", "signing", "add", "android", "--name", "old", "--keystore-file", ks, "--alias", "app", "--expires", "2020-01-01", "--secret-stdin", "--json"); c != ExitOK {
		t.Fatalf("signing add old: %s", f.stderr)
	}
	if c := f.run("", "build", "apk", repo, "--sign", "old", "--dry-run", "--json"); c == ExitOK || !strings.Contains(f.stdout.String(), "expired") {
		t.Fatalf("expected expired refusal: %s", f.stdout)
	}
	if c := f.run("unit-val-alpha", "signing", "add", "android", "--name", "acl", "--keystore-file", ks, "--alias", "app", "--allow-repo", "example-org/other", "--secret-stdin", "--json"); c != ExitOK {
		t.Fatalf("signing add acl: %s", f.stderr)
	}
	if c := f.run("", "build", "apk", repo, "--sign", "acl", "--dry-run", "--json"); c == ExitOK || !strings.Contains(f.stdout.String(), "not allowed") {
		t.Fatalf("expected repo ACL refusal: %s", f.stdout)
	}
	if c := f.run("unit-val-alpha", "signing", "add", "android", "--name", "rel", "--keystore-file", ks, "--alias", "app", "--secret-stdin", "--json"); c != ExitOK {
		t.Fatalf("signing add rel: %s", f.stderr)
	}
	if c := f.run("", "build", "apk", repo, "--sign", "rel", "--dry-run", "--json"); c != ExitOK || !strings.Contains(f.stdout.String(), `"signed":true`) || strings.Contains(f.stdout.String(), "unit-val-alpha") {
		t.Fatalf("build apk dry-run: %s", f.stdout)
	}
	if plist, err := signing.ExportOptionsPlist(signing.ExportOpts{Method: "app-store", TeamID: "T1&2"}); err != nil || !strings.Contains(plist, "<string>T1&amp;2</string>") {
		t.Fatalf("ExportOptionsPlist: %v", err)
	}
	if cmd, args, err := signing.AndroidPostBuildSignArgs("/a.apk", "/o.apk", "/ks.jks", "/sp", "", "app"); err != nil || cmd != "apksigner" || !strings.Contains(strings.Join(args, " "), "file:/sp") {
		t.Fatalf("AndroidPostBuildSignArgs: %q %v %v", cmd, args, err)
	}
}
