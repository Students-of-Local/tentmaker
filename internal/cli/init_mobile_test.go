package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitDeviceTestsPreviewAndWrite(t *testing.T) {
	f := newFixture(t)
	f.setUp()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "ios", "Reader.xcworkspace"), 0755); err != nil {
		t.Fatal(err)
	}
	schemes := filepath.Join(dir, "ios", "Reader.xcodeproj", "xcshareddata", "xcschemes")
	if err := os.MkdirAll(schemes, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(schemes, "Reader.xcscheme"), []byte("<Scheme/>"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gradlew"), nil, 0755); err != nil {
		t.Fatal(err)
	}
	run := func(extra ...string) int {
		return f.run("", append([]string{"init", "mobile", dir, "--device-tests", "--json"}, extra...)...)
	}
	dst := filepath.Join(dir, ".github", "workflows", "tentmaker-device-tests.yml")
	if run() != ExitOK || !strings.Contains(f.stdout.String(), "xcodebuild test -workspace") {
		t.Fatal(f.stdout.String(), f.stderr.String())
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("preview wrote a file: %v", err)
	}
	if run("--sign-mode", "p12") == ExitOK {
		t.Fatal("accepted release signing")
	}
	if run("--write") != ExitOK {
		t.Fatal(f.stdout.String(), f.stderr.String())
	}
	data, err := os.ReadFile(dst)
	if err != nil || !strings.Contains(string(data), "ios-simulator") || strings.Contains(string(data), "android-emulator") {
		t.Fatal(string(data), err)
	}
}
