package mobile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/config"
)

const (
	XcodeLicenseURL  = "https://www.apple.com/legal/sla/docs/xcode.pdf"
	AppleMaxMacOSVMs = 2
	IOSBaseVMPrefix  = "tmbase-ios-xcode-"
	ManagedTartBin   = "/usr/local/lib/tentmaker/tart/tart.app/Contents/MacOS/tart"
)

var xcodeVerRe = regexp.MustCompile(`Xcode\s+([0-9]+(?:\.[0-9]+)*)`)

type IOSInstallOpts struct {
	ToolsDir, StateDir, XcodePath  string
	AcceptXcodeLicense, SkipBaseVM bool
}

type IOSMeta struct {
	XcodePath    string    `json:"xcode_path"`
	XcodeVersion string    `json:"xcode_version"`
	XcodeMajor   string    `json:"xcode_major"`
	BaseVMName   string    `json:"base_vm_name,omitempty"`
	MaxMacOSVMs  int       `json:"max_macos_vms"`
	Source       string    `json:"source"`
	Labels       []string  `json:"labels"`
	InstalledAt  time.Time `json:"installed_at"`
}

type ToolchainStatus struct {
	Android *AndroidMeta `json:"android,omitempty"`
	IOS     *IOSMeta     `json:"ios,omitempty"`
	Labels  []string     `json:"labels,omitempty"`
}

func IOSToolchainDir(toolsDir string) string { return filepath.Join(toolsDir, "ios") }

func ProbeIOS(toolsDir string) *IOSMeta {
	b, err := os.ReadFile(filepath.Join(IOSToolchainDir(toolsDir), "tentmaker-toolchain.json"))
	var m IOSMeta
	if err != nil || json.Unmarshal(b, &m) != nil || m.XcodeVersion == "" {
		return nil
	}
	return &m
}

func Status(toolsDir string) ToolchainStatus {
	st := ToolchainStatus{Android: ProbeAndroid(toolsDir), IOS: ProbeIOS(toolsDir)}
	if st.Android != nil {
		st.Labels = append(st.Labels, st.Android.Labels...)
	}
	if st.IOS != nil {
		st.Labels = append(st.Labels, st.IOS.Labels...)
	}
	return st
}

// InstallIOS verifies Apple silicon, Apple-signed Xcode, first-launch status,
// iPhoneOS SDK, and Apple's 2-VM SLA cap across default and Tentmaker TART_HOME.
func InstallIOS(ctx context.Context, h Host, o IOSInstallOpts) (IOSMeta, error) {
	if h.GOOS() != "darwin" || h.GOARCH() != "arm64" {
		return IOSMeta{}, fmt.Errorf("iOS/iPadOS builds require genuine Apple silicon macOS (darwin/arm64) per Apple SLA; this host is %s/%s", h.GOOS(), h.GOARCH())
	}
	if !o.AcceptXcodeLicense {
		return IOSMeta{}, fmt.Errorf("explicit Xcode license acceptance required: read %s and pass --accept-xcode-license", XcodeLicenseURL)
	}
	if o.ToolsDir == "" {
		return IOSMeta{}, errors.New("tools dir is required")
	}
	xcodePath := o.XcodePath
	if xcodePath == "" {
		xcodePath = "/Applications/Xcode.app"
	}
	if _, stderr, err := h.Run(ctx, 3*time.Minute, "codesign", "--verify", "--deep", "--strict", xcodePath); err != nil {
		return IOSMeta{}, fmt.Errorf("Xcode signature check failed for %s: %w (%s)", xcodePath, err, strings.TrimSpace(stderr))
	}
	if out, stderr, err := h.Run(ctx, 30*time.Second, "codesign", "-dv", "--verbose=4", xcodePath); err != nil ||
		(!strings.Contains(out+stderr, "Authority=Apple") && !strings.Contains(out+stderr, "Authority=Software Signing")) {
		return IOSMeta{}, fmt.Errorf("Xcode at %s is not signed by an Apple authority", xcodePath)
	}
	devDir := "DEVELOPER_DIR=" + filepath.Join(xcodePath, "Contents", "Developer")
	if _, stderr, err := h.Run(ctx, 30*time.Second, "env", devDir, "xcodebuild", "-checkFirstLaunchStatus"); err != nil {
		return IOSMeta{}, fmt.Errorf("Xcode first-launch/license not completed (%s); run `sudo xcodebuild -runFirstLaunch`", strings.TrimSpace(stderr))
	}
	verOut, stderr, err := h.Run(ctx, 30*time.Second, "env", devDir, "xcodebuild", "-version")
	if err != nil {
		return IOSMeta{}, fmt.Errorf("xcodebuild -version failed: %w (%s)", err, strings.TrimSpace(stderr))
	}
	m := xcodeVerRe.FindStringSubmatch(verOut)
	if len(m) < 2 {
		return IOSMeta{}, fmt.Errorf("could not parse Xcode version from %q", strings.TrimSpace(verOut))
	}
	ver := m[1]
	major, _, _ := strings.Cut(ver, ".")
	if sdksOut, stderr, err := h.Run(ctx, 30*time.Second, "env", devDir, "xcodebuild", "-showsdks"); err != nil {
		return IOSMeta{}, fmt.Errorf("xcodebuild -showsdks failed: %w (%s)", err, strings.TrimSpace(stderr))
	} else if !strings.Contains(sdksOut, "iphoneos") {
		return IOSMeta{}, errors.New("iOS/iPadOS SDK (iphoneos) is not installed; run `xcodebuild -downloadPlatform iOS` on this Mac first")
	}
	baseVM := ""
	if !o.SkipBaseVM {
		baseVM = IOSBaseVMPrefix + major
		tartBin, tartHome := "tart", ""
		if _, err := os.Stat(ManagedTartBin); err == nil {
			tartBin = ManagedTartBin
		}
		if o.StateDir != "" {
			tartHome = filepath.Join(o.StateDir, "macos-tart", "tart")
		}
		runningMac, hasBase, err := probeTartVMs(ctx, h, tartBin, tartHome, baseVM)
		if err != nil {
			return IOSMeta{}, err
		}
		if runningMac >= AppleMaxMacOSVMs {
			return IOSMeta{}, fmt.Errorf("Apple SLA permits at most %d running macOS VMs on this Mac (%d running)", AppleMaxMacOSVMs, runningMac)
		}
		if !hasBase {
			args := []string{tartBin, "create", "--from-ipsw=latest", baseVM}
			if tartHome != "" {
				args = append([]string{"TART_HOME=" + tartHome}, args...)
			}
			if _, stderr, err := h.Run(ctx, 45*time.Minute, "env", args...); err != nil {
				return IOSMeta{}, fmt.Errorf("create local IPSW base VM %s: %w (%s)", baseVM, err, strings.TrimSpace(stderr))
			}
		}
	}
	meta := IOSMeta{
		XcodePath: xcodePath, XcodeVersion: ver, XcodeMajor: major, BaseVMName: baseVM,
		MaxMacOSVMs: AppleMaxMacOSVMs, Source: "apple-official-ipsw-and-host-xcode",
		Labels: []string{"ios", "ipados", "xcode", "xcode-" + major}, InstalledAt: time.Now().UTC(),
	}
	b, _ := json.MarshalIndent(meta, "", "  ")
	return meta, config.WriteAtomic(filepath.Join(IOSToolchainDir(o.ToolsDir), "tentmaker-toolchain.json"), b, 0o644)
}

func probeTartVMs(ctx context.Context, h Host, tartBin, tartHome, wantBase string) (running int, hasBase bool, err error) {
	homes := []string{""}
	if tartHome != "" {
		homes = []string{tartHome, ""}
	}
	seen := map[string]bool{}
	for idx, home := range homes {
		args := []string{tartBin, "list", "--source", "local", "--format", "json"}
		if home != "" {
			args = append([]string{"TART_HOME=" + home}, args...)
		}
		out, stderr, rerr := h.Run(ctx, 30*time.Second, "env", args...)
		if rerr != nil {
			if idx > 0 {
				continue
			}
			return 0, false, fmt.Errorf("tart list failed: %w (%s)", rerr, strings.TrimSpace(stderr))
		}
		var vms []struct{ Name, OS, State string }
		if err := json.Unmarshal([]byte(out), &vms); err != nil {
			return 0, false, fmt.Errorf("parse tart list: %w", err)
		}
		for _, v := range vms {
			hasBase = hasBase || (idx == 0 && v.Name == wantBase)
			if k := home + ":" + v.Name; !seen[k] && strings.EqualFold(v.OS, "darwin") && strings.EqualFold(v.State, "running") {
				seen[k], running = true, running+1
			}
		}
	}
	return running, hasBase, nil
}

// RealHost implements Host using local exec and HTTP downloads.
type RealHost struct{}

func (RealHost) GOOS() string   { return runtime.GOOS }
func (RealHost) GOARCH() string { return runtime.GOARCH }
func (RealHost) Run(ctx context.Context, timeout time.Duration, name string, args ...string) (string, string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	return out.String(), errb.String(), cmd.Run()
}
func (RealHost) Fetch(ctx context.Context, url, dst string) error {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 15 * time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	f, err := os.Create(dst + ".tmp")
	if err != nil {
		return err
	}
	_, cpErr := io.Copy(f, resp.Body)
	if clErr := f.Close(); cpErr != nil || clErr != nil {
		_ = os.Remove(dst + ".tmp")
		return errors.Join(cpErr, clErr)
	}
	return os.Rename(dst+".tmp", dst)
}
