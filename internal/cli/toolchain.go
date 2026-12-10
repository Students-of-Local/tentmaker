package cli

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Students-of-Local/tentmaker/internal/mobile"
)

const usageToolchain = `tentmaker toolchain status [--json]
sudo tentmaker toolchain install android --accept-android-sdk-license [--api 35] [--build-tools 35.0.0] [--ndk VER --accept-android-ndk-license] [--json]
sudo tentmaker toolchain install ios --accept-xcode-license [--xcode /Applications/Xcode.app] [--skip-base-vm] [--json]`

type toolchainView struct {
	OK      bool                `json:"ok"`
	Android *mobile.AndroidMeta `json:"android,omitempty"`
	IOS     *mobile.IOSMeta     `json:"ios,omitempty"`
	Labels  []string            `json:"labels,omitempty"`
	Service string              `json:"service,omitempty"`
}

func (a *app) toolsDir() (string, string) {
	stateDir, cacheDir := a.env.Paths.State, a.env.Paths.Cache
	if cfg, exists, err := a.loadConfig(); err == nil && exists {
		r := a.resolved(cfg)
		stateDir, cacheDir = r.StateDir, r.CacheDir
	}
	return filepath.Join(stateDir, "tools"), cacheDir
}

func (a *app) cmdToolchain(args []string) (any, error) {
	if len(args) == 0 {
		return nil, usage("run `tentmaker toolchain --help`", "toolchain needs status or install")
	}
	switch args[0] {
	case "-h", "--help":
		fmt.Fprintln(a.env.Stdout, usageToolchain)
		return nil, nil
	case "status":
		if _, err := a.parse(a.flags("toolchain status", usageToolchain), args[1:]); err != nil {
			return nil, err
		}
		toolsDir, _ := a.toolsDir()
		st := mobile.Status(toolsDir)
		if !a.json && st.Android == nil && st.IOS == nil {
			a.out("no mobile toolchains installed\n")
		}
		if st.Android != nil {
			a.out("android: api=%s build-tools=%s sdk=%s\n", st.Android.API, st.Android.BuildTools, st.Android.SDKRoot)
		}
		if st.IOS != nil {
			a.out("ios/ipados: xcode=%s base_vm=%s (max %d macOS VMs)\n", st.IOS.XcodeVersion, st.IOS.BaseVMName, st.IOS.MaxMacOSVMs)
		}
		return toolchainView{OK: true, Android: st.Android, IOS: st.IOS, Labels: st.Labels}, nil
	case "install":
		if err := a.needRoot(); err != nil {
			return nil, err
		}
		if len(args) < 2 {
			return nil, usage("sudo tentmaker toolchain install android|ios ...", "toolchain install needs android or ios")
		}
		toolsDir, cacheDir := a.toolsDir()
		switch args[1] {
		case "android":
			f := a.flags("toolchain install android", usageToolchain)
			api, bt, ndk := f.String("api", "35", "API"), f.String("build-tools", "", "build-tools"), f.String("ndk", "", "NDK")
			accept, acceptNDK := f.Bool("accept-android-sdk-license", false, "accept SDK license"), f.Bool("accept-android-ndk-license", false, "accept NDK license")
			if _, err := a.parse(f, args[2:]); err != nil {
				return nil, err
			}
			meta, err := mobile.InstallAndroid(a.ctx, mobile.RealHost{}, mobile.AndroidInstallOpts{
				ToolsDir: toolsDir, CacheDir: cacheDir, API: *api, BuildTools: *bt, NDK: *ndk, AcceptLicense: *accept, AcceptNDKLicense: *acceptNDK,
			})
			if err != nil {
				return nil, fail("review "+mobile.AndroidLicenseURL+" and retry with --accept-android-sdk-license", "%v", err)
			}
			note := a.addDeviceLabels(meta.Labels)
			a.out("android sdk installed (api %s, build-tools %s); %s\n", meta.API, meta.BuildTools, note)
			return toolchainView{OK: true, Android: &meta, Labels: meta.Labels, Service: note}, nil
		case "ios":
			f := a.flags("toolchain install ios", usageToolchain)
			xcode, accept, skipVM := f.String("xcode", "/Applications/Xcode.app", "Xcode.app"), f.Bool("accept-xcode-license", false, "accept Xcode SLA"), f.Bool("skip-base-vm", false, "skip Tart IPSW VM")
			if _, err := a.parse(f, args[2:]); err != nil {
				return nil, err
			}
			meta, err := mobile.InstallIOS(a.ctx, mobile.RealHost{}, mobile.IOSInstallOpts{
				ToolsDir: toolsDir, StateDir: filepath.Dir(toolsDir), XcodePath: *xcode, AcceptXcodeLicense: *accept, SkipBaseVM: *skipVM,
			})
			if err != nil {
				return nil, fail("run on Apple silicon macOS with signed Xcode and --accept-xcode-license", "%v", err)
			}
			note := a.addDeviceLabels(meta.Labels)
			a.out("ios/ipados toolchain ready (Xcode %s, base VM %s); %s\n", meta.XcodeVersion, meta.BaseVMName, note)
			return toolchainView{OK: true, IOS: &meta, Labels: meta.Labels, Service: note}, nil
		default:
			return nil, usage("use android or ios", "unknown mobile toolchain %q", args[1])
		}
	default:
		return nil, usage("run `tentmaker toolchain --help`", "unknown toolchain subcommand %q", args[0])
	}
}

func (a *app) addDeviceLabels(labels []string) string {
	cfg, exists, err := a.loadConfig()
	if err != nil || !exists {
		return "toolchain saved (run `sudo tentmaker setup` to register labels)"
	}
	seen := make(map[string]bool, len(cfg.Labels))
	for _, l := range cfg.Labels {
		seen[strings.ToLower(l)] = true
	}
	orig := len(cfg.Labels)
	for _, l := range labels {
		if !seen[strings.ToLower(l)] {
			cfg.Labels, seen[strings.ToLower(l)] = append(cfg.Labels, l), true
		}
	}
	if len(cfg.Labels) == orig {
		return "labels already active"
	}
	if err := a.saveConfig(cfg); err != nil {
		return "installed, but saving labels failed: " + err.Error()
	}
	return a.reload()
}
