package mobile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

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
		if info, err := os.Stat(wrapper); err != nil || !info.Mode().IsRegular() {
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
		if path == "" || p.Scheme == "" || strings.ContainsAny(path, "\r\n") || strings.Contains(path, "${{") {
			return p, nil, fmt.Errorf("device tests require a single-line Xcode container name and scheme without workflow expressions")
		}
		cmd := "xcodebuild test " + flag + " " + wfQuote(filepath.ToSlash(path)) + " -scheme " + wfQuote(p.Scheme) +
			` -configuration Debug -destination "platform=iOS Simulator,name=${TENTMAKER_SIMULATOR:-iPhone 17 Pro},OS=latest" -parallelizeTargets -jobs "${TENTMAKER_JOBS:-4}" -derivedDataPath "${TENTMAKER_DERIVED_DATA:-build/DerivedData}" -clonedSourcePackagesDirPath "${TENTMAKER_SPM_CLONED_PACKAGES:-build/spm-checkouts}" -resultBundlePath "$RUNNER_TEMP/Tests.xcresult"`
		job("ios", "macOS, ARM64, ios, ios-simulator", cmd, `${{ runner.temp }}/Tests.xcresult`)
	}
	return p, []GeneratedFile{{Path: ".github/workflows/tentmaker-device-tests.yml", Content: workflow.String()}}, nil
}
