package mobile

import (
	"fmt"
	"strings"
)

// WorkflowOpts configures generated Tentmaker mobile CI workflows.
type WorkflowOpts struct {
	DeviceFamily string // universal (default), iphone, ipad
	SignMode     string // unsigned (default), api-key, p12
}

// GeneratedFile is one workflow file to preview or write.
type GeneratedFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func wfQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// GenerateWorkflows renders fork-safe, cached, ToS-compliant Android and
// iOS/iPadOS GitHub Actions workflows with separate-job post-build signing.
func GenerateWorkflows(p Project, o WorkflowOpts) ([]GeneratedFile, error) {
	family := strings.ToLower(strings.TrimSpace(o.DeviceFamily))
	if family == "" {
		family = "universal"
	}
	if family != "universal" && family != "iphone" && family != "ipad" {
		return nil, fmt.Errorf("device family %q must be universal, iphone or ipad", o.DeviceFamily)
	}
	signMode := strings.ToLower(strings.TrimSpace(o.SignMode))
	if signMode == "" {
		signMode = "unsigned"
	}
	if signMode != "unsigned" && signMode != "api-key" && signMode != "p12" {
		return nil, fmt.Errorf("sign mode %q must be unsigned, api-key or p12", o.SignMode)
	}
	var out []GeneratedFile
	if p.HasAndroid {
		out = append(out, GeneratedFile{
			Path:    ".github/workflows/tentmaker-android.yml",
			Content: renderAndroidWorkflow(p, signMode != "unsigned"),
		})
	}
	if p.HasIOS {
		out = append(out, GeneratedFile{
			Path:    ".github/workflows/tentmaker-ios.yml",
			Content: renderIOSWorkflow(p, family, signMode),
		})
	}
	if p.HasSwiftPM && !p.HasIOS {
		out = append(out, GeneratedFile{
			Path:    ".github/workflows/tentmaker-apple.yml",
			Content: renderSwiftPMWorkflow(),
		})
	}
	return out, nil
}

func renderSwiftPMWorkflow() string {
	return `name: Apple SwiftPM (Tentmaker)
on: [push, pull_request, workflow_dispatch]
concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}
jobs:
  test:
    timeout-minutes: 20
    runs-on: ${{ github.event.pull_request.head.repo.fork && 'macos-15' || fromJSON('["self-hosted","tentmaker","macOS","ARM64"]') }}
    steps:
      - uses: actions/checkout@v4
      - name: Build and test Swift package in parallel
        run: swift test --parallel --num-workers "${TENTMAKER_JOBS:-4}"
`
}

func renderAndroidWorkflow(p Project, signed bool) string {
	dir := p.AndroidDir
	if dir == "" {
		dir = "android"
	}
	gradle := fmt.Sprintf("cd %s && ./gradlew assembleRelease bundleRelease --no-daemon --build-cache -Pandroid.builder.sdkDownload=false --max-workers=\"${TENTMAKER_JOBS:-4}\"", wfQuote(dir))
	buildCmd := gradle
	switch p.Stack {
	case StackFlutter:
		buildCmd = "flutter pub get && flutter build apk --release && flutter build appbundle --release"
	case StackReactNative:
		buildCmd = "npm ci && " + gradle
	case StackExpo:
		buildCmd = "npm ci && npx expo prebuild --platform android --no-install && " + gradle
	case StackCapacitor:
		buildCmd = "npm ci && npm run build && npx cap sync android && " + gradle
	}
	signJob := ""
	if signed {
		signJob = `
  sign:
    needs: build
    timeout-minutes: 15
    if: github.event_name != 'pull_request'
    runs-on: [self-hosted, tentmaker, linux, android]
    steps:
      - uses: actions/download-artifact@v4
        with:
          name: android-unsigned
          path: unsigned
      - name: Sign APK and AAB in isolated post-build job
        env:
          ANDROID_KEYSTORE_B64: ${{ secrets.ANDROID_KEYSTORE_B64 }}
          ANDROID_STORE_PASS: ${{ secrets.ANDROID_STORE_PASS }}
          ANDROID_KEY_ALIAS: ${{ secrets.ANDROID_KEY_ALIAS }}
        run: |
          set -eu
          TMPD="$(mktemp -d)"; trap 'rm -rf "$TMPD"' EXIT; chmod 700 "$TMPD"
          mkdir -p signed
          printf '%s' "$ANDROID_KEYSTORE_B64" | base64 -d > "$TMPD/ks.jks" && chmod 600 "$TMPD/ks.jks"
          printf '%s' "$ANDROID_STORE_PASS" > "$TMPD/sp" && chmod 600 "$TMPD/sp"
          APKSIGNER="$(command -v apksigner || ls -1d "${ANDROID_HOME:-/var/lib/tentmaker/tools/android}"/build-tools/*/apksigner 2>/dev/null | sort -V | tail -n 1)"
          APK="$(find unsigned -name '*.apk' | head -n 1)"
          if [ -n "$APK" ]; then "$APKSIGNER" sign --ks "$TMPD/ks.jks" --ks-pass "file:$TMPD/sp" --ks-key-alias "$ANDROID_KEY_ALIAS" --out signed/app-signed.apk "$APK"; fi
          AAB="$(find unsigned -name '*.aab' | head -n 1)"
          if [ -n "$AAB" ]; then jarsigner -keystore "$TMPD/ks.jks" -storepass:file "$TMPD/sp" -signedjar signed/app-signed.aab "$AAB" "$ANDROID_KEY_ALIAS"; fi
      - uses: actions/upload-artifact@v4
        with:
          name: android-signed
          path: signed/*
`
	}
	return fmt.Sprintf(`name: Android (Tentmaker)
on: [push, pull_request, workflow_dispatch]
concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}
jobs:
  build:
    timeout-minutes: 30
    runs-on: ${{ github.event.pull_request.head.repo.fork && 'ubuntu-latest' || fromJSON('["self-hosted","tentmaker","linux","android"]') }}
    steps:
      - uses: actions/checkout@v4
      - name: Build unsigned Android APK and AAB (%s)
        run: %s
      - uses: actions/upload-artifact@v4
        with:
          name: android-unsigned
          path: |
            **/*.apk
            **/*.aab
%s`, p.Stack, buildCmd, signJob)
}

func renderIOSWorkflow(p Project, family, signMode string) string {
	devFam := map[string]string{"universal": "1,2", "iphone": "1", "ipad": "2"}[family]
	scheme := p.Scheme
	if scheme == "" {
		scheme = "App"
	}
	target := "-project " + wfQuote(p.IOSProject)
	if p.IOSWorkspace != "" {
		target = "-workspace " + wfQuote(p.IOSWorkspace)
	}
	xcodeSpeedFlags := `-parallelizeTargets -jobs "${TENTMAKER_JOBS:-4}" -derivedDataPath "${TENTMAKER_DERIVED_DATA:-build/DerivedData}" -clonedSourcePackagesDirPath "${TENTMAKER_SPM_CLONED_PACKAGES:-build/spm-checkouts}" CLANG_MODULE_CACHE_PATH="${CLANG_MODULE_CACHE_PATH:-build/clang-modules}"`
	archiveLines := fmt.Sprintf(`xcodebuild archive %s -scheme %s -configuration Release -sdk iphoneos -destination 'generic/platform=iOS' TARGETED_DEVICE_FAMILY=%s %s -archivePath build/App.xcarchive CODE_SIGNING_ALLOWED=NO`, target, wfQuote(scheme), devFam, xcodeSpeedFlags)
	switch p.Stack {
	case StackFlutter:
		archiveLines = "flutter pub get && flutter build ios --release --no-codesign\n          " + archiveLines
	case StackReactNative:
		archiveLines = "npm ci && (cd ios && pod install)\n          " + archiveLines
	case StackExpo:
		archiveLines = fmt.Sprintf(`npm ci && npx expo prebuild --platform ios --no-install && (cd ios && pod install)
          WS="$(find ios -maxdepth 1 -name '*.xcworkspace' ! -name 'project.xcworkspace' | head -n 1)"
          SCH="$(basename "$WS" .xcworkspace)"
          xcodebuild archive -workspace "$WS" -scheme "$SCH" -configuration Release -sdk iphoneos -destination 'generic/platform=iOS' TARGETED_DEVICE_FAMILY=%s %s -archivePath build/App.xcarchive CODE_SIGNING_ALLOWED=NO`, devFam, xcodeSpeedFlags)
	case StackCapacitor:
		archiveLines = "npm ci && npm run build && npx cap sync ios\n          " + archiveLines
	}

	if signMode == "unsigned" {
		return fmt.Sprintf(`name: iOS & iPadOS (Tentmaker)
on: [push, pull_request, workflow_dispatch]
concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}
jobs:
  build:
    timeout-minutes: 30
    runs-on: ${{ github.event.pull_request.head.repo.fork && 'macos-15' || fromJSON('["self-hosted","tentmaker","macOS","ARM64","ios"]') }}
    steps:
      - uses: actions/checkout@v4
      - name: Archive unsigned iOS/iPadOS app (%s, %s)
        run: |
          set -eu
          %s
          APP="$(find build/App.xcarchive/Products/Applications -maxdepth 1 -name '*.app' | head -n 1)"
          mkdir -p build/Payload && cp -R "$APP" build/Payload/
          (cd build && zip -qry App-unsigned.ipa Payload)
      - uses: actions/upload-artifact@v4
        with:
          name: ios-unsigned-ipa
          path: build/App-unsigned.ipa
`, p.Stack, family, archiveLines)
	}

	signStep := `      - name: Export signed IPA via App Store Connect API key
        env:
          IOS_TEAM_ID: ${{ secrets.IOS_TEAM_ID }}
          ASC_KEY_ID: ${{ secrets.ASC_KEY_ID }}
          ASC_ISSUER_ID: ${{ secrets.ASC_ISSUER_ID }}
          ASC_KEY_P8: ${{ secrets.ASC_KEY_P8 }}
        run: |
          set -eu
          TMPD="$(mktemp -d)"; trap 'rm -rf "$TMPD"' EXIT; chmod 700 "$TMPD"
          printf '%s' "$ASC_KEY_P8" > "$TMPD/AuthKey.p8" && chmod 600 "$TMPD/AuthKey.p8"
          printf '<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>method</key><string>ad-hoc</string><key>teamID</key><string>%s</string><key>signingStyle</key><string>automatic</string></dict></plist>\n' "$IOS_TEAM_ID" > "$TMPD/ExportOptions.plist"
          xcodebuild -exportArchive -archivePath build/App.xcarchive -exportPath signed -exportOptionsPlist "$TMPD/ExportOptions.plist" -allowProvisioningUpdates -authenticationKeyPath "$TMPD/AuthKey.p8" -authenticationKeyID "$ASC_KEY_ID" -authenticationKeyIssuerID "$ASC_ISSUER_ID"`
	if signMode == "p12" {
		signStep = `      - name: Export signed IPA via ephemeral P12 keychain
        env:
          IOS_TEAM_ID: ${{ secrets.IOS_TEAM_ID }}
          IOS_P12_B64: ${{ secrets.IOS_P12_B64 }}
          IOS_P12_PASS: ${{ secrets.IOS_P12_PASS }}
          IOS_PROFILE_B64: ${{ secrets.IOS_PROFILE_B64 }}
        run: |
          set -eu
          TMPD="$(mktemp -d)"; KC="$TMPD/tm.keychain-db"; ORIG_KC="$(security list-keychains -d user | tr -d '"' | tr '\n' ' ')"
          trap 'security list-keychains -d user -s $ORIG_KC 2>/dev/null || true; security delete-keychain "$KC" 2>/dev/null || true; rm -f "$HOME/Library/MobileDevice/Provisioning Profiles/${UUID:-none}.mobileprovision"; rm -rf "$TMPD"' EXIT
          chmod 700 "$TMPD"; KPASS="$(openssl rand -hex 24)"
          printf '%s' "$IOS_P12_B64" | base64 -d > "$TMPD/cert.p12" && chmod 600 "$TMPD/cert.p12"
          printf '%s' "$IOS_PROFILE_B64" | base64 -d > "$TMPD/prof.mobileprovision" && chmod 600 "$TMPD/prof.mobileprovision"
          security cms -D -i "$TMPD/prof.mobileprovision" > "$TMPD/prof.plist"
          UUID="$(/usr/libexec/PlistBuddy -c 'Print :UUID' "$TMPD/prof.plist")"
          APPID="$(/usr/libexec/PlistBuddy -c 'Print :Entitlements:application-identifier' "$TMPD/prof.plist")"; BUNDLE="${APPID#*.}"
          mkdir -p "$HOME/Library/MobileDevice/Provisioning Profiles" && cp "$TMPD/prof.mobileprovision" "$HOME/Library/MobileDevice/Provisioning Profiles/$UUID.mobileprovision"
          { printf 'create-keychain -p "%s" "%s"\nunlock-keychain -p "%s" "%s"\nimport "%s" -k "%s" -P "%s" -T /usr/bin/codesign -T /usr/bin/xcodebuild\nset-key-partition-list -S apple-tool:,apple: -s -k "%s" "%s"\n' "$KPASS" "$KC" "$KPASS" "$KC" "$TMPD/cert.p12" "$KC" "$IOS_P12_PASS" "$KPASS" "$KC"; } > "$TMPD/sec.cmd"
          chmod 600 "$TMPD/sec.cmd" && security -i < "$TMPD/sec.cmd" && security list-keychains -d user -s "$KC"
          printf '<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>method</key><string>ad-hoc</string><key>teamID</key><string>%s</string><key>signingStyle</key><string>manual</string></dict></plist>\n' "$IOS_TEAM_ID" > "$TMPD/ExportOptions.plist"
          /usr/libexec/PlistBuddy -c "Add :provisioningProfiles dict" "$TMPD/ExportOptions.plist" && /usr/libexec/PlistBuddy -c "Add :provisioningProfiles:$BUNDLE string $UUID" "$TMPD/ExportOptions.plist"
          xcodebuild -exportArchive -archivePath build/App.xcarchive -exportPath signed -exportOptionsPlist "$TMPD/ExportOptions.plist"`
	}
	return fmt.Sprintf(`name: iOS & iPadOS (Tentmaker)
on: [push, pull_request, workflow_dispatch]
concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}
jobs:
  build:
    timeout-minutes: 30
    runs-on: ${{ github.event.pull_request.head.repo.fork && 'macos-15' || fromJSON('["self-hosted","tentmaker","macOS","ARM64","ios"]') }}
    steps:
      - uses: actions/checkout@v4
      - name: Archive unsigned iOS/iPadOS app (%s, %s)
        run: |
          set -eu
          %s
      - uses: actions/upload-artifact@v4
        with:
          name: ios-xcarchive
          path: build/App.xcarchive
  sign:
    needs: build
    timeout-minutes: 15
    if: github.event_name != 'pull_request'
    runs-on: [self-hosted, tentmaker, macOS, ARM64, ios]
    steps:
      - uses: actions/download-artifact@v4
        with:
          name: ios-xcarchive
          path: build/App.xcarchive
%s
      - uses: actions/upload-artifact@v4
        with:
          name: ios-signed-ipa
          path: signed/*.ipa
`, p.Stack, family, archiveLines, signStep)
}
