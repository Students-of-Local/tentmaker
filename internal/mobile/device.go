package mobile

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var includedModule = regexp.MustCompile(`(?m)^\s*include\s*[(]?\s*["']:([a-zA-Z0-9_.-]+)["']`)

func hasAndroidManifest(root string) bool {
	const manifest = "src/main/AndroidManifest.xml"
	if regularFile(filepath.Join(root, manifest)) {
		return true
	}
	for _, name := range []string{"settings.gradle.kts", "settings.gradle"} {
		settings, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			continue
		}
		for _, match := range includedModule.FindAllSubmatch(settings, -1) {
			module := string(match[1])
			if module != ".." && regularFile(filepath.Join(root, module, manifest)) {
				return true
			}
		}
	}
	return false
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func sharedScheme(p Project) bool {
	for _, container := range []string{p.IOSWorkspace, p.IOSProject} {
		if container == "" {
			continue
		}
		if p.IOSWorkspace != "" && container == p.IOSProject {
			data, err := os.ReadFile(filepath.Join(p.Root, p.IOSWorkspace, "contents.xcworkspacedata"))
			type ref struct {
				Location string `xml:"location,attr"`
			}
			var ws struct {
				Refs []ref `xml:"FileRef"`
			}
			if err != nil || xml.Unmarshal(data, &ws) != nil || !slices.ContainsFunc(ws.Refs, func(r ref) bool {
				return r.Location == "group:"+filepath.Base(container)
			}) {
				return false
			}
		}
		path := filepath.Join(p.Root, container, "xcshareddata", "xcschemes", p.Scheme+".xcscheme")
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var scheme struct {
			Tests []struct{} `xml:"TestAction>Testables>TestableReference>BuildableReference"`
			Plans []struct{} `xml:"TestAction>TestPlans>TestPlanReference"`
		}
		return xml.Unmarshal(data, &scheme) == nil && len(scheme.Tests)+len(scheme.Plans) > 0
	}
	return false
}

// DeviceTests generates test jobs for native projects on prepared, disposable runners.
func DeviceTests(dir string) (Project, []GeneratedFile, error) {
	p := detect(dir, true)
	if p.Stack != StackNative || !(p.HasAndroid || p.HasIOS) {
		return p, nil, fmt.Errorf("device tests require a native Gradle or Xcode project")
	}
	var workflow strings.Builder
	workflow.WriteString(`name: Mobile device tests
on: [pull_request, workflow_dispatch]
permissions:
  contents: read
concurrency:
  group: mobile-device-tests-${{ github.event.pull_request.number || github.run_id }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}
jobs:
`)
	job := func(platform, labels, command, reports string) {
		fmt.Fprintf(&workflow, `  %s:
    if: >-
      github.event_name == 'workflow_dispatch' ||
      (github.event_name == 'pull_request' &&
       github.event.pull_request.head.repo.full_name == github.repository &&
       contains(fromJSON('["OWNER","MEMBER","COLLABORATOR"]'), github.event.pull_request.author_association))
    runs-on: [self-hosted, tentmaker, %s]
    timeout-minutes: 30
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
        with:
          persist-credentials: false
      - name: Run device tests
        run: |
          %s
      - uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9
        if: failure()
        with:
          name: %s-test-results
          path: |
            %s
          retention-days: 7
`, platform, labels, command, platform, reports)
	}
	if p.HasAndroid {
		wrapper := filepath.Join(dir, p.AndroidDir, "gradlew")
		if !regularFile(wrapper) {
			return p, nil, fmt.Errorf("device tests require the Gradle wrapper in %s", p.AndroidDir)
		}
		cmd := "cd " + wfQuote(filepath.ToSlash(p.AndroidDir)) + ` && bash ./gradlew testDebugUnitTest connectedDebugAndroidTest --build-cache --max-workers="${TENTMAKER_JOBS:-4}" -Pandroid.builder.sdkDownload=false`
		job("android", "Linux, android, android-emulator", cmd, `**/build/outputs/androidTest-results/**
            **/build/reports/androidTests/**
            **/build/test-results/**`)
	}
	if p.HasIOS {
		flag, path := "-project", p.IOSProject
		if p.IOSWorkspace != "" {
			flag, path = "-workspace", p.IOSWorkspace
		}
		if path == "" || p.Scheme == "" || !utf8.ValidString(path) || strings.IndexFunc(path, unicode.IsControl) >= 0 || strings.ContainsAny(path, "\u2028\u2029") || strings.Contains(path, "${{") {
			return p, nil, fmt.Errorf("device tests require a single-line Xcode container name and scheme without workflow expressions")
		}
		if !sharedScheme(p) {
			return p, nil, fmt.Errorf("device tests require a shared Xcode scheme named %q with tests or a test plan", p.Scheme)
		}
		cmd := "xcodebuild test " + flag + " " + wfQuote(filepath.ToSlash(path)) + " -scheme " + wfQuote(p.Scheme) +
			` -configuration Debug -destination "platform=iOS Simulator,name=${TENTMAKER_SIMULATOR:-iPhone 17 Pro},OS=latest" -parallelizeTargets -jobs "${TENTMAKER_JOBS:-4}" -maximum-parallel-testing-workers "${TENTMAKER_JOBS:-4}" -derivedDataPath "${TENTMAKER_DERIVED_DATA:-build/DerivedData}" -clonedSourcePackagesDirPath "${TENTMAKER_SPM_CLONED_PACKAGES:-build/spm-checkouts}" -resultBundlePath "$RUNNER_TEMP/Tests.xcresult"`
		job("ios", "macOS, ARM64, ios, ios-simulator", cmd, `${{ runner.temp }}/Tests.xcresult`)
	}
	return p, []GeneratedFile{{Path: ".github/workflows/tentmaker-device-tests.yml", Content: workflow.String()}}, nil
}
