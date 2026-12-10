// Package mobile provisions strictly ToS-compliant Android (APK/AAB) and
// iOS/iPadOS (IPA) build toolchains and detects mobile app stacks.
package mobile

import (
	"archive/zip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/config"
)

const (
	AndroidLicenseURL = "https://developer.android.com/studio/terms"

	// Official Google Android cmdline-tools (repository2-3.xml, 2026-12-09).
	AndroidToolsURLLinux     = "https://dl.google.com/android/repository/commandlinetools-linux-17093898_latest.zip"
	AndroidToolsSHA1Linux    = "004febf4fc1c08a429c3a8bb9811ce5b48c69652"
	AndroidToolsURLMacARM64  = "https://dl.google.com/android/repository/commandlinetools-mac_arm64-17093898_latest.zip"
	AndroidToolsSHA1MacARM64 = "5b48dd166df0f8c1fd468a2420f1b763df069a9c"
	AndroidToolsURLMacAMD64  = "https://dl.google.com/android/repository/commandlinetools-mac_x86_64-17093898_latest.zip"
	AndroidToolsSHA1MacAMD64 = "cb496b3939f2e07eb999cf766d5201641c485d2f"

	// Official Google android-sdk-license hashes (never covers NDK/preview).
	androidBaseLicenseHashes = "24333f8a63b6825ea9c5514f83c2829b004d1fee\nefa68a6b3c661d18699d5c026771d5911cdc2f83\n"
)

var (
	apiRe        = regexp.MustCompile(`^[0-9]{2,3}$`)
	buildToolsRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

// Host abstracts host commands and HTTP fetches so unit tests never touch
// the real host or network.
type Host interface {
	GOOS() string
	GOARCH() string
	Run(ctx context.Context, timeout time.Duration, name string, args ...string) (stdout, stderr string, err error)
	Fetch(ctx context.Context, url, dst string) error
}

// AndroidInstallOpts configures InstallAndroid.
type AndroidInstallOpts struct {
	ToolsDir         string
	CacheDir         string
	API              string // default "35"
	BuildTools       string // default "<API>.0.0"
	NDK              string // optional; requires AcceptNDKLicense
	AcceptLicense    bool   // explicit human acceptance of AndroidLicenseURL
	AcceptNDKLicense bool
	ToolsURL         string // test override
	ToolsSHA1        string // test override
}

// AndroidMeta records an installed Android toolchain on disk.
type AndroidMeta struct {
	SDKRoot     string    `json:"sdk_root"`
	API         string    `json:"api"`
	BuildTools  string    `json:"build_tools"`
	Source      string    `json:"source"`
	Labels      []string  `json:"labels"`
	InstalledAt time.Time `json:"installed_at"`
}

// AndroidSDKDir returns the root-owned Android SDK path under toolsDir.
func AndroidSDKDir(toolsDir string) string { return filepath.Join(toolsDir, "android") }

// ProbeAndroid reads installed Android toolchain metadata on disk, if any.
func ProbeAndroid(toolsDir string) *AndroidMeta {
	b, err := os.ReadFile(filepath.Join(AndroidSDKDir(toolsDir), "tentmaker-toolchain.json"))
	if err != nil {
		return nil
	}
	var am AndroidMeta
	if json.Unmarshal(b, &am) != nil || am.SDKRoot == "" {
		return nil
	}
	return &am
}

func androidDownload(goos, goarch string) (url, sum string, err error) {
	switch goos {
	case "linux":
		return AndroidToolsURLLinux, AndroidToolsSHA1Linux, nil
	case "darwin":
		if goarch == "arm64" {
			return AndroidToolsURLMacARM64, AndroidToolsSHA1MacARM64, nil
		}
		return AndroidToolsURLMacAMD64, AndroidToolsSHA1MacAMD64, nil
	default:
		return "", "", fmt.Errorf("android toolchain auto-install supports linux and darwin (host is %s/%s)", goos, goarch)
	}
}

// InstallAndroid fetches official Google Android command-line tools, checks
// their SHA-1, writes only the accepted base SDK license hash, installs the
// requested platform and build-tools, and records metadata.
func InstallAndroid(ctx context.Context, h Host, o AndroidInstallOpts) (AndroidMeta, error) {
	if !o.AcceptLicense {
		return AndroidMeta{}, fmt.Errorf("refusing to install Android SDK without explicit license acceptance; review %s and pass --accept-android-sdk-license", AndroidLicenseURL)
	}
	if o.NDK != "" {
		if !o.AcceptNDKLicense {
			return AndroidMeta{}, fmt.Errorf("refusing to install Android NDK %s without explicit NDK license acceptance; review %s", o.NDK, AndroidLicenseURL)
		}
		if !buildToolsRe.MatchString(o.NDK) {
			return AndroidMeta{}, fmt.Errorf("android NDK %q must look like 27.2.12479018", o.NDK)
		}
	}
	if o.API == "" {
		o.API = "35"
	}
	if !apiRe.MatchString(o.API) {
		return AndroidMeta{}, fmt.Errorf("android API level %q must be 2 to 3 digits like 35", o.API)
	}
	if o.BuildTools == "" {
		o.BuildTools = o.API + ".0.0"
	}
	if !buildToolsRe.MatchString(o.BuildTools) {
		return AndroidMeta{}, fmt.Errorf("android build-tools %q must look like 35.0.0", o.BuildTools)
	}
	url, wantSHA1 := o.ToolsURL, o.ToolsSHA1
	if url == "" {
		var err error
		url, wantSHA1, err = androidDownload(h.GOOS(), h.GOARCH())
		if err != nil {
			return AndroidMeta{}, err
		}
	}
	sdk := AndroidSDKDir(o.ToolsDir)
	zipPath := filepath.Join(o.CacheDir, "dist", filepath.Base(url))
	if err := os.MkdirAll(filepath.Dir(zipPath), 0o755); err != nil {
		return AndroidMeta{}, err
	}
	if _, err := os.Stat(zipPath); errors.Is(err, os.ErrNotExist) {
		if err := h.Fetch(ctx, url, zipPath); err != nil {
			return AndroidMeta{}, fmt.Errorf("download Android command-line tools: %w", err)
		}
	}
	gotSHA1, err := fileSHA1(zipPath)
	if err != nil {
		return AndroidMeta{}, err
	}
	if wantSHA1 != "" && !strings.EqualFold(gotSHA1, wantSHA1) {
		os.Remove(zipPath)
		return AndroidMeta{}, fmt.Errorf("Android command-line tools sha1 %s, want %s; deleted archive", gotSHA1, wantSHA1)
	}
	latestDir := filepath.Join(sdk, "cmdline-tools", "latest")
	if err := extractCmdlineTools(zipPath, latestDir); err != nil {
		return AndroidMeta{}, fmt.Errorf("extract Android command-line tools: %w", err)
	}
	licDir := filepath.Join(sdk, "licenses")
	if err := os.MkdirAll(licDir, 0o755); err != nil {
		return AndroidMeta{}, err
	}
	if err := config.WriteAtomic(filepath.Join(licDir, "android-sdk-license"), []byte(androidBaseLicenseHashes), 0o644); err != nil {
		return AndroidMeta{}, err
	}
	sdkmgr := filepath.Join(latestDir, "bin", "sdkmanager")
	pkgs := []string{"--sdk_root=" + sdk, "platform-tools", "build-tools;" + o.BuildTools, "platforms;android-" + o.API}
	if o.NDK != "" {
		pkgs = append(pkgs, "ndk;"+o.NDK)
	}
	if _, stderr, err := h.Run(ctx, 30*time.Minute, sdkmgr, pkgs...); err != nil {
		return AndroidMeta{}, fmt.Errorf("sdkmanager install: %v: %s", err, strings.TrimSpace(stderr))
	}
	meta := AndroidMeta{
		SDKRoot:     sdk,
		API:         o.API,
		BuildTools:  o.BuildTools,
		Source:      "official-google-dl",
		Labels:      []string{"android", "apk", "aab", "android-api-" + o.API},
		InstalledAt: time.Now().UTC(),
	}
	raw, _ := json.MarshalIndent(meta, "", "  ")
	if err := config.WriteAtomic(filepath.Join(sdk, "tentmaker-toolchain.json"), raw, 0o644); err != nil {
		return AndroidMeta{}, err
	}
	return meta, nil
}

func fileSHA1(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func extractCmdlineTools(zipPath, dstDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	tmp := dstDir + ".part"
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	for _, f := range zr.File {
		rel := strings.TrimPrefix(filepath.ToSlash(f.Name), "cmdline-tools/")
		if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
			continue
		}
		target := filepath.Join(tmp, filepath.FromSlash(rel))
		if !strings.HasPrefix(target, tmp+string(filepath.Separator)) && target != tmp {
			continue
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
		if err != nil {
			rc.Close()
			return err
		}
		_, cerr := io.Copy(out, io.LimitReader(rc, 512<<20))
		rc.Close()
		if werr := out.Close(); cerr != nil || werr != nil {
			return errors.Join(cerr, werr)
		}
	}
	os.RemoveAll(dstDir)
	return os.Rename(tmp, dstDir)
}
