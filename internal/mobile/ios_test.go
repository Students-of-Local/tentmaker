package mobile

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeIOSHost struct {
	goos, goarch, xcodeVer, sdks, tartList, auth string
	codesignErr, firstLaunchErr                  error
	calls                                        []string
}

func (h *fakeIOSHost) GOOS() string                                 { return h.goos }
func (h *fakeIOSHost) GOARCH() string                               { return h.goarch }
func (h *fakeIOSHost) Fetch(ctx context.Context, u, d string) error { return nil }
func (h *fakeIOSHost) Run(_ context.Context, _ time.Duration, name string, args ...string) (string, string, error) {
	line := name + " " + strings.Join(args, " ")
	h.calls = append(h.calls, line)
	switch {
	case name == "codesign" && len(args) > 0 && args[0] == "--verify":
		return "", "", h.codesignErr
	case name == "codesign" && len(args) > 0 && args[0] == "-dv":
		return "", h.auth, nil
	case strings.Contains(line, "-checkFirstLaunchStatus"):
		return "", "", h.firstLaunchErr
	case strings.Contains(line, "xcodebuild -version"):
		return h.xcodeVer, "", nil
	case strings.Contains(line, "xcodebuild -showsdks"):
		return h.sdks, "", nil
	case strings.Contains(line, "tart list"):
		return h.tartList, "", nil
	}
	return "", "", nil
}

func TestInstallIOSAppleSLAGatesAndBaseVM(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const appleAuth = "Authority=Software Signing\nAuthority=Apple Code Signing Certification Authority"
	cases := []struct {
		name string
		h    *fakeIOSHost
		o    IOSInstallOpts
		want string
	}{
		{"linux", &fakeIOSHost{goos: "linux", goarch: "amd64"}, IOSInstallOpts{ToolsDir: t.TempDir(), AcceptXcodeLicense: true}, "Apple silicon"},
		{"no-license", &fakeIOSHost{goos: "darwin", goarch: "arm64"}, IOSInstallOpts{ToolsDir: t.TempDir()}, "--accept-xcode-license"},
		{"bad-sig", &fakeIOSHost{goos: "darwin", goarch: "arm64", codesignErr: errors.New("bad")}, IOSInstallOpts{ToolsDir: t.TempDir(), AcceptXcodeLicense: true}, "signature"},
		{"bad-auth", &fakeIOSHost{goos: "darwin", goarch: "arm64", auth: "Authority=SelfSigned"}, IOSInstallOpts{ToolsDir: t.TempDir(), AcceptXcodeLicense: true}, "Apple authority"},
		{"no-firstlaunch", &fakeIOSHost{goos: "darwin", goarch: "arm64", auth: appleAuth, firstLaunchErr: errors.New("pending")}, IOSInstallOpts{ToolsDir: t.TempDir(), AcceptXcodeLicense: true}, "first-launch"},
		{"no-sdk", &fakeIOSHost{goos: "darwin", goarch: "arm64", auth: appleAuth, xcodeVer: "Xcode 16.2", sdks: "macosx15.2"}, IOSInstallOpts{ToolsDir: t.TempDir(), AcceptXcodeLicense: true}, "iphoneos"},
		{"2vm-cap", &fakeIOSHost{goos: "darwin", goarch: "arm64", auth: appleAuth, xcodeVer: "Xcode 16.2", sdks: "iphoneos18.2", tartList: `[{"Name":"a","OS":"darwin","State":"running"},{"Name":"b","OS":"darwin","State":"running"}]`}, IOSInstallOpts{ToolsDir: t.TempDir(), AcceptXcodeLicense: true}, "2 running macOS VMs"},
	}
	for _, tc := range cases {
		if _, err := InstallIOS(ctx, tc.h, tc.o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want %q", tc.name, err, tc.want)
		}
	}

	toolsDir, stateDir := t.TempDir(), t.TempDir()
	h := &fakeIOSHost{goos: "darwin", goarch: "arm64", auth: appleAuth, xcodeVer: "Xcode 16.2", sdks: "iphoneos18.2", tartList: `[]`}
	meta, err := InstallIOS(ctx, h, IOSInstallOpts{ToolsDir: toolsDir, StateDir: stateDir, AcceptXcodeLicense: true})
	if err != nil || meta.BaseVMName != "tmbase-ios-xcode-16" {
		t.Fatalf("InstallIOS = %+v, %v", meta, err)
	}
	if got := Status(toolsDir); got.IOS == nil || got.IOS.XcodeMajor != "16" || len(got.Labels) != 4 {
		t.Fatalf("Status = %+v", got)
	}
	joined := strings.Join(h.calls, "\n")
	wantTartHome := "TART_HOME=" + filepath.Join(stateDir, "macos-tart", "tart")
	wantDevDir := "DEVELOPER_DIR=" + filepath.Join("/Applications/Xcode.app", "Contents", "Developer")
	if !strings.Contains(joined, wantTartHome) || !strings.Contains(joined, wantDevDir) {
		t.Fatalf("missing TART_HOME or DEVELOPER_DIR in calls:\n%s", joined)
	}
}
