package mobile

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeHost struct {
	goos, goarch string
	cmds         []string
	runFn        func(name string, args ...string) (string, string, error)
	fetchData    map[string][]byte
}

func (f *fakeHost) GOOS() string   { return f.goos }
func (f *fakeHost) GOARCH() string { return f.goarch }
func (f *fakeHost) Run(_ context.Context, _ time.Duration, name string, args ...string) (string, string, error) {
	f.cmds = append(f.cmds, strings.Join(append([]string{name}, args...), " "))
	if f.runFn != nil {
		return f.runFn(name, args...)
	}
	return "", "", nil
}
func (f *fakeHost) Fetch(_ context.Context, url, dst string) error {
	b, ok := f.fetchData[url]
	if !ok {
		return errors.New("unexpected fetch: " + url)
	}
	return os.WriteFile(dst, b, 0o644)
}

func makeCmdlineZip(t *testing.T) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("cmdline-tools/bin/sdkmanager")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("#!/bin/sh\nexit 0\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestInstallAndroidToSGatesAndHappyPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := &fakeHost{goos: "linux", goarch: "amd64", fetchData: map[string][]byte{}}

	if _, err := InstallAndroid(context.Background(), h, AndroidInstallOpts{ToolsDir: dir, CacheDir: dir}); err == nil || !strings.Contains(err.Error(), "--accept-android-sdk-license") {
		t.Fatalf("expected license gate error, got %v", err)
	}
	if _, err := InstallAndroid(context.Background(), h, AndroidInstallOpts{ToolsDir: dir, CacheDir: dir, AcceptLicense: true, NDK: "27.0.1"}); err == nil || !strings.Contains(err.Error(), "NDK") {
		t.Fatalf("expected NDK license gate error, got %v", err)
	}

	zipBytes, zipSHA1 := makeCmdlineZip(t)
	h.fetchData["https://dl.google.com/android/repository/test.zip"] = []byte("tampered")
	if _, err := InstallAndroid(context.Background(), h, AndroidInstallOpts{
		ToolsDir: dir, CacheDir: dir, AcceptLicense: true,
		ToolsURL: "https://dl.google.com/android/repository/test.zip", ToolsSHA1: zipSHA1,
	}); err == nil || !strings.Contains(err.Error(), "sha1") {
		t.Fatalf("expected sha1 mismatch error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dist", "test.zip")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tampered zip survived: %v", err)
	}

	h.fetchData["https://dl.google.com/android/repository/test.zip"] = zipBytes
	meta, err := InstallAndroid(context.Background(), h, AndroidInstallOpts{
		ToolsDir: dir, CacheDir: dir, AcceptLicense: true, API: "35", BuildTools: "35.0.0",
		ToolsURL: "https://dl.google.com/android/repository/test.zip", ToolsSHA1: zipSHA1,
	})
	if err != nil {
		t.Fatalf("InstallAndroid: %v", err)
	}
	if strings.Join(meta.Labels, ",") != "android,apk,aab,android-api-35" {
		t.Fatalf("labels = %v", meta.Labels)
	}
	lics, err := os.ReadDir(filepath.Join(AndroidSDKDir(dir), "licenses"))
	if err != nil || len(lics) != 1 || lics[0].Name() != "android-sdk-license" {
		t.Fatalf("unexpected licenses dir: %v %v", lics, err)
	}
	if got := ProbeAndroid(dir); got == nil || got.API != "35" {
		t.Fatalf("ProbeAndroid = %+v", got)
	}
}
