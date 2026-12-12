package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Students-of-Local/tentmaker/internal/config"
)

func TestInitDeviceTestsPreviewAndWrite(t *testing.T) {
	f := newFixture(t)
	f.setUp()
	dir := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := config.WriteAtomic(filepath.Join(dir, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("ios/Reader.xcworkspace/contents.xcworkspacedata", "<Workspace/>")
	write("ios/Reader.xcodeproj/xcshareddata/xcschemes/Reader.xcscheme", "<Scheme><TestAction><TestPlans><TestPlanReference/></TestPlans></TestAction></Scheme>")
	write("gradlew", "")
	run := func(extra ...string) int {
		return f.run("", append([]string{"init", "mobile", dir, "--device-tests", "--json"}, extra...)...)
	}
	if run() == ExitOK {
		t.Fatal("accepted a project outside the workspace")
	}
	write("ios/Reader.xcworkspace/contents.xcworkspacedata", `<Workspace><FileRef location="group:Reader.xcodeproj"/></Workspace>`)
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
