package mobile

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	StackNative      = "native"
	StackFlutter     = "flutter"
	StackReactNative = "react-native"
	StackExpo        = "expo"
	StackCapacitor   = "capacitor"
)

// Project describes a detected mobile repository layout.
type Project struct {
	Root         string `json:"root"`
	Stack        string `json:"stack"`
	HasAndroid   bool   `json:"has_android"`
	HasIOS       bool   `json:"has_ios"`
	HasMacOS     bool   `json:"has_macos,omitempty"`
	HasSwiftPM   bool   `json:"has_swiftpm,omitempty"`
	AndroidDir   string `json:"android_dir,omitempty"`
	IOSDir       string `json:"ios_dir,omitempty"`
	IOSWorkspace string `json:"ios_workspace,omitempty"`
	IOSProject   string `json:"ios_project,omitempty"`
	Scheme       string `json:"scheme,omitempty"`
}

// Detect inspects dir and classifies its mobile framework and platforms.
func Detect(dir string) Project {
	return detect(dir, false)
}

func detect(dir string, nested bool) Project {
	p := Project{Root: dir, Stack: StackNative}
	dirs := func(platform string) []string {
		if nested {
			return []string{platform, filepath.Join("apps", platform), "."}
		}
		return []string{platform, "."}
	}
	hasFile := func(rel string) bool {
		_, err := os.Stat(filepath.Join(dir, rel))
		return err == nil
	}
	pkgBytes, _ := os.ReadFile(filepath.Join(dir, "package.json"))
	pkgText := string(pkgBytes)

	switch {
	case hasFile("pubspec.yaml"):
		p.Stack = StackFlutter
	case (hasFile("app.json") || hasFile("app.config.js") || hasFile("app.config.ts")) && strings.Contains(pkgText, `"expo"`):
		p.Stack = StackExpo
	case hasFile("capacitor.config.ts") || hasFile("capacitor.config.json") || hasFile("capacitor.config.js"):
		p.Stack = StackCapacitor
	case strings.Contains(pkgText, `"react-native"`):
		p.Stack = StackReactNative
	}

	// Detect Android directory.
	for _, cand := range dirs("android") {
		if nested && !hasAndroidManifest(filepath.Join(dir, cand)) {
			continue
		}
		if hasFile(filepath.Join(cand, "gradlew")) || hasFile(filepath.Join(cand, "build.gradle")) ||
			hasFile(filepath.Join(cand, "build.gradle.kts")) || hasFile(filepath.Join(cand, "settings.gradle")) ||
			hasFile(filepath.Join(cand, "settings.gradle.kts")) {
			p.HasAndroid = true
			p.AndroidDir = cand
			if nested && !regularFile(filepath.Join(dir, cand, "gradlew")) {
				continue
			}
			break
		}
	}

	// Detect iOS/iPadOS workspace or Xcode project.
	for _, cand := range dirs("ios") {
		ws, proj := findXcodeContainers(filepath.Join(dir, cand))
		if ws != "" || proj != "" {
			p.HasIOS = true
			p.IOSDir = cand
			if ws != "" {
				p.IOSWorkspace = filepath.Join(cand, ws)
				p.Scheme = strings.TrimSuffix(ws, ".xcworkspace")
			}
			if proj != "" {
				p.IOSProject = filepath.Join(cand, proj)
				if p.Scheme == "" {
					p.Scheme = strings.TrimSuffix(proj, ".xcodeproj")
				}
			}
			break
		}
	}
	if hasFile("Package.swift") {
		p.HasSwiftPM = true
		if b, err := os.ReadFile(filepath.Join(dir, "Package.swift")); err == nil {
			txt := string(b)
			if !p.HasIOS && strings.Contains(txt, ".iOS(") {
				p.HasIOS = true
				p.IOSDir = "."
			}
			if strings.Contains(txt, ".macOS(") || !strings.Contains(txt, ".iOS(") {
				p.HasMacOS = true
			}
		}
	}
	if p.Stack == StackExpo {
		// Managed Expo projects generate native android/ios via expo prebuild.
		p.HasAndroid, p.HasIOS = true, true
	}
	return p
}

func findXcodeContainers(dir string) (workspace, project string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", ""
	}
	names := make([]string, len(ents))
	for i, e := range ents {
		names[i] = e.Name()
	}
	sort.Strings(names)
	for _, n := range names {
		if strings.HasSuffix(n, ".xcworkspace") && !strings.HasPrefix(n, "project.") && workspace == "" {
			workspace = n
		} else if strings.HasSuffix(n, ".xcodeproj") && project == "" {
			project = n
		}
	}
	return workspace, project
}
