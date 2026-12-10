package mobile

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const DistDir = ".tentmaker-dist"

var safeArgRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// BuildRequest configures a direct mobile build (apk, aab, ipa, or ipad).
type BuildRequest struct {
	Target       string // apk, aab, ipa, ipad
	DeviceFamily string // universal, iphone, ipad (ipad target forces ipad)
	Scheme       string // iOS/iPadOS Xcode scheme override
	Flavor       string // optional Android Gradle flavor
	SignMode     string // "", "unsigned", "api-key", "p12", "keystore"
	Alias        string // Android keystore alias
	APIKeyID     string // App Store Connect key ID
	IssuerID     string // App Store Connect issuer ID
}

// BuildPlan describes a two-stage compile and (optional) isolated-sandbox sign plan.
// For signed builds, callers MUST destroy the build sandbox after copying out
// UnsignedArtifact, create a fresh clean signing sandbox with only
// UnsignedArtifact copied in, and pipe secrets on stdin to SignScript.
type BuildPlan struct {
	Target           string `json:"target"`
	TargetOS         string `json:"target_os"`
	Stack            string `json:"stack"`
	DeviceFamily     string `json:"device_family,omitempty"`
	Signed           bool   `json:"signed"`
	DistDir          string `json:"dist_dir"`
	UnsignedArtifact string `json:"unsigned_artifact"`
	ArtifactName     string `json:"artifact_name"`
	BuildScript      string `json:"build_script"`
	SignScript       string `json:"sign_script,omitempty"`
	UseBuildCache    bool   `json:"use_build_cache"`
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func capFirst(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func PlanBuild(p Project, req BuildRequest) (BuildPlan, error) {
	target := strings.ToLower(strings.TrimSpace(req.Target))
	for name, val := range map[string]string{
		"flavor": req.Flavor, "scheme": req.Scheme, "alias": req.Alias,
		"api_key_id": req.APIKeyID, "issuer_id": req.IssuerID,
	} {
		if val != "" && !safeArgRe.MatchString(val) {
			return BuildPlan{}, fmt.Errorf("invalid %s %q", name, val)
		}
	}
	switch target {
	case "apk", "aab":
		return planAndroidBuild(p, req, target)
	case "ipa", "ipad":
		return planIOSBuild(p, req, target)
	default:
		return BuildPlan{}, fmt.Errorf("unsupported build target %q: use apk, aab, ipa or ipad", req.Target)
	}
}

func planAndroidBuild(p Project, req BuildRequest, target string) (BuildPlan, error) {
	if !p.HasAndroid {
		return BuildPlan{}, errors.New("no Android project detected in repository")
	}
	dir := p.AndroidDir
	if dir == "" {
		dir = "android"
	}
	task, glob := "assemble"+capFirst(req.Flavor)+"Release", "*.apk"
	if target == "aab" {
		task, glob = "bundle"+capFirst(req.Flavor)+"Release", "*.aab"
	}
	gradle := fmt.Sprintf("cd %s && ./gradlew %s --no-daemon --build-cache -Pandroid.builder.sdkDownload=false --max-workers=\"${TENTMAKER_JOBS:-4}\"", shQuote(dir), task)
	compile := gradle
	switch p.Stack {
	case StackFlutter:
		sub := "apk"
		if target == "aab" {
			sub = "appbundle"
		}
		compile = fmt.Sprintf("flutter pub get && flutter build %s --release", sub)
	case StackReactNative:
		compile = "npm ci && " + gradle
	case StackExpo:
		compile = "npm ci && npx expo prebuild --platform android --no-install && " + gradle
	case StackCapacitor:
		compile = "npm ci && npm run build && npx cap sync android && " + gradle
	}
	unsignedName := "app-unsigned." + target
	unsignedPath := DistDir + "/" + unsignedName
	buildScript := fmt.Sprintf(`set -eu
mkdir -p %s
(%s)
ART="$(find . -path './%s' -prune -o -type f -name %s -print | grep -v androidTest | head -n 1)"
if [ -z "$ART" ]; then echo "tentmaker: no %s produced" >&2; exit 1; fi
cp "$ART" %s`, DistDir, compile, DistDir, shQuote(glob), target, unsignedPath)

	signed := req.SignMode == "keystore"
	plan := BuildPlan{
		Target: target, TargetOS: "linux", Stack: p.Stack, Signed: signed,
		DistDir: DistDir, UnsignedArtifact: unsignedPath, ArtifactName: unsignedName,
		BuildScript: buildScript, UseBuildCache: !signed,
	}
	if signed {
		if req.Alias == "" {
			return BuildPlan{}, errors.New("Android keystore signing requires alias")
		}
		signedName := "app-signed." + target
		signCmd := fmt.Sprintf(`APKSIGNER="$(command -v apksigner || ls -1d "${ANDROID_HOME:-/var/lib/tentmaker/tools/android}"/build-tools/*/apksigner 2>/dev/null | sort -V | tail -n 1)"
"$APKSIGNER" sign --ks "$TMPD/ks.jks" --ks-pass "file:$TMPD/sp" $KP_ARG --ks-key-alias %s --out %s/%s %s`, shQuote(req.Alias), DistDir, signedName, unsignedPath)
		kpFlag := "--key-pass file:$TMPD/kp"
		if target == "aab" {
			signCmd = fmt.Sprintf(`jarsigner -keystore "$TMPD/ks.jks" -storepass:file "$TMPD/sp" $KP_ARG -signedjar %s/%s %s %s`, DistDir, signedName, unsignedPath, shQuote(req.Alias))
			kpFlag = "-keypass:file $TMPD/kp"
		}
		plan.ArtifactName = signedName
		plan.SignScript = fmt.Sprintf(`set -eu
mkdir -p %s
TMPD="$(mktemp -d)"
trap 'rm -rf "$TMPD"' EXIT
chmod 700 "$TMPD"
IFS= read -r KS_B64
IFS= read -r SP_B64
IFS= read -r KP_B64 || true
printf '%%s' "$KS_B64" | base64 -d > "$TMPD/ks.jks" && chmod 600 "$TMPD/ks.jks"
printf '%%s' "$SP_B64" | base64 -d > "$TMPD/sp" && chmod 600 "$TMPD/sp"
KP_ARG=""
if [ -n "$KP_B64" ]; then
  printf '%%s' "$KP_B64" | base64 -d > "$TMPD/kp" && chmod 600 "$TMPD/kp"
  KP_ARG="%s"
fi
%s`, DistDir, kpFlag, signCmd)
	}
	return plan, nil
}

func planIOSBuild(p Project, req BuildRequest, target string) (BuildPlan, error) {
	if !p.HasIOS {
		return BuildPlan{}, errors.New("no iOS/iPadOS project detected in repository")
	}
	fam := req.DeviceFamily
	if target == "ipad" {
		fam = "ipad"
	}
	devFam := "1,2"
	switch strings.ToLower(strings.TrimSpace(fam)) {
	case "", "universal":
		fam, devFam = "universal", "1,2"
	case "iphone":
		fam, devFam = "iphone", "1"
	case "ipad":
		fam, devFam = "ipad", "2"
	default:
		return BuildPlan{}, fmt.Errorf("device family %q must be universal, iphone or ipad", fam)
	}
	scheme := req.Scheme
	if scheme == "" {
		scheme = p.Scheme
	}
	if scheme == "" {
		scheme = "App"
	}
	container := "-workspace " + shQuote(p.IOSWorkspace)
	if p.IOSWorkspace == "" {
		if p.IOSProject != "" {
			container = "-project " + shQuote(p.IOSProject)
		} else {
			container = "-workspace 'ios/App.xcworkspace'"
		}
	}
	signed := req.SignMode == "api-key" || req.SignMode == "p12"
	xcodeFlags := `-parallelizeTargets -jobs "${TENTMAKER_JOBS:-4}" -derivedDataPath "${TENTMAKER_DERIVED_DATA:-.tentmaker-build/DerivedData}" -clonedSourcePackagesDirPath "${TENTMAKER_SPM_CLONED_PACKAGES:-.tentmaker-build/spm-checkouts}" CLANG_MODULE_CACHE_PATH="${CLANG_MODULE_CACHE_PATH:-.tentmaker-build/clang-modules}"`
	if signed {
		xcodeFlags = `-parallelizeTargets -jobs "${TENTMAKER_JOBS:-4}" -derivedDataPath .tentmaker-build/DerivedData -clonedSourcePackagesDirPath .tentmaker-build/spm-checkouts CLANG_MODULE_CACHE_PATH=.tentmaker-build/clang-modules`
	}
	archiveCmd := fmt.Sprintf(`xcodebuild archive %s -scheme %s -configuration Release -sdk iphoneos -destination 'generic/platform=iOS' TARGETED_DEVICE_FAMILY=%s %s -archivePath .tentmaker-build/App.xcarchive CODE_SIGNING_ALLOWED=NO`, container, shQuote(scheme), devFam, xcodeFlags)
	switch p.Stack {
	case StackFlutter:
		archiveCmd = "flutter pub get && flutter build ios --release --no-codesign\n" + archiveCmd
	case StackReactNative:
		archiveCmd = "npm ci && (cd ios && pod install)\n" + archiveCmd
	case StackExpo:
		archiveCmd = fmt.Sprintf(`npm ci && npx expo prebuild --platform ios --no-install && (cd ios && pod install)
WS="$(find ios -maxdepth 1 -name '*.xcworkspace' ! -name 'project.xcworkspace' | head -n 1)"
SCH="$(basename "$WS" .xcworkspace)"
xcodebuild archive -workspace "$WS" -scheme "$SCH" -configuration Release -sdk iphoneos -destination 'generic/platform=iOS' TARGETED_DEVICE_FAMILY=%s %s -archivePath .tentmaker-build/App.xcarchive CODE_SIGNING_ALLOWED=NO`, devFam, xcodeFlags)
	case StackCapacitor:
		archiveCmd = "npm ci && npm run build && npx cap sync ios\n" + archiveCmd
	}

	plan := BuildPlan{
		Target: target, TargetOS: "macos", Stack: p.Stack, DeviceFamily: fam,
		Signed: signed, DistDir: DistDir, UseBuildCache: !signed,
	}
	if !signed {
		plan.UnsignedArtifact = DistDir + "/app-unsigned.ipa"
		plan.ArtifactName = "app-unsigned.ipa"
		plan.BuildScript = fmt.Sprintf(`set -eu
mkdir -p .tentmaker-build %s
%s
APP="$(find .tentmaker-build/App.xcarchive/Products/Applications -maxdepth 1 -name '*.app' | head -n 1)"
if [ -z "$APP" ]; then echo "tentmaker: no .app bundle in archive" >&2; exit 1; fi
rm -rf .tentmaker-build/Payload && mkdir -p .tentmaker-build/Payload && cp -R "$APP" .tentmaker-build/Payload/
(cd .tentmaker-build && zip -qry "../%s/app-unsigned.ipa" Payload)`, DistDir, archiveCmd, DistDir)
		return plan, nil
	}

	// Signed iOS/iPadOS build outputs App.xcarchive to copy into a fresh clean signing sandbox.
	plan.UnsignedArtifact = ".tentmaker-build/App.xcarchive"
	plan.ArtifactName = "app-signed.ipa"
	plan.BuildScript = fmt.Sprintf("set -eu\nmkdir -p .tentmaker-build %s\n%s", DistDir, archiveCmd)

	if req.SignMode == "api-key" {
		if req.APIKeyID == "" || req.IssuerID == "" {
			return BuildPlan{}, errors.New("iOS api-key signing requires api_key_id and issuer_id")
		}
		plan.SignScript = fmt.Sprintf(`set -eu
mkdir -p %s
TMPD="$(mktemp -d)"
trap 'rm -rf "$TMPD"' EXIT
chmod 700 "$TMPD"
IFS= read -r P8_B64
IFS= read -r PLIST_B64
printf '%%s' "$P8_B64" | base64 -d > "$TMPD/AuthKey.p8" && chmod 600 "$TMPD/AuthKey.p8"
printf '%%s' "$PLIST_B64" | base64 -d > "$TMPD/ExportOptions.plist"
xcodebuild -exportArchive -archivePath .tentmaker-build/App.xcarchive -exportPath "$TMPD/out" -exportOptionsPlist "$TMPD/ExportOptions.plist" -allowProvisioningUpdates -authenticationKeyPath "$TMPD/AuthKey.p8" -authenticationKeyID %s -authenticationKeyIssuerID %s
IPA="$(find "$TMPD/out" -maxdepth 2 -name '*.ipa' | head -n 1)"
cp "$IPA" %s/app-signed.ipa`, DistDir, shQuote(req.APIKeyID), shQuote(req.IssuerID), DistDir)
	} else {
		// P12 mode uses `security -i < 0600 file` (zero passwords in argv),
		// installs `<UUID>.mobileprovision`, populates provisioningProfiles in
		// ExportOptions.plist, and restores keychains + deletes profile on EXIT.
		plan.SignScript = fmt.Sprintf(`set -eu
mkdir -p %s
TMPD="$(mktemp -d)"; KC="$TMPD/tm.keychain-db"; UUID=""
ORIG_KC="$(security list-keychains -d user | tr -d '"' | tr '\n' ' ')"
trap 'security list-keychains -d user -s $ORIG_KC 2>/dev/null || true; security delete-keychain "$KC" 2>/dev/null || true; [ -n "$UUID" ] && rm -f "$HOME/Library/MobileDevice/Provisioning Profiles/$UUID.mobileprovision"; rm -rf "$TMPD"' EXIT
chmod 700 "$TMPD"
IFS= read -r P12_B64
IFS= read -r PASS_B64
IFS= read -r PROF_B64 || true
IFS= read -r PLIST_B64
printf '%%s' "$P12_B64" | base64 -d > "$TMPD/cert.p12" && chmod 600 "$TMPD/cert.p12"
printf '%%s' "$PLIST_B64" | base64 -d > "$TMPD/ExportOptions.plist"
KPASS="$(openssl rand -hex 24)"
P12PASS="$(printf '%%s' "$PASS_B64" | base64 -d)"
{ printf 'create-keychain -p "%%s" "%%s"\nunlock-keychain -p "%%s" "%%s"\nimport "%%s" -k "%%s" -P "%%s" -T /usr/bin/codesign -T /usr/bin/xcodebuild\nset-key-partition-list -S apple-tool:,apple: -s -k "%%s" "%%s"\n' "$KPASS" "$KC" "$KPASS" "$KC" "$TMPD/cert.p12" "$KC" "$P12PASS" "$KPASS" "$KC"; } > "$TMPD/sec.cmd"
chmod 600 "$TMPD/sec.cmd" && security -i < "$TMPD/sec.cmd" && security list-keychains -d user -s "$KC"
if [ -n "$PROF_B64" ]; then
  printf '%%s' "$PROF_B64" | base64 -d > "$TMPD/prof.mobileprovision" && chmod 600 "$TMPD/prof.mobileprovision"
  security cms -D -i "$TMPD/prof.mobileprovision" > "$TMPD/prof.plist"
  UUID="$(/usr/libexec/PlistBuddy -c 'Print :UUID' "$TMPD/prof.plist")"
  APPID="$(/usr/libexec/PlistBuddy -c 'Print :Entitlements:application-identifier' "$TMPD/prof.plist")"
  BUNDLE="${APPID#*.}"
  mkdir -p "$HOME/Library/MobileDevice/Provisioning Profiles"
  cp "$TMPD/prof.mobileprovision" "$HOME/Library/MobileDevice/Provisioning Profiles/$UUID.mobileprovision"
  /usr/libexec/PlistBuddy -c "Add :provisioningProfiles dict" "$TMPD/ExportOptions.plist" 2>/dev/null || true
  /usr/libexec/PlistBuddy -c "Add :provisioningProfiles:$BUNDLE string $UUID" "$TMPD/ExportOptions.plist"
fi
xcodebuild -exportArchive -archivePath .tentmaker-build/App.xcarchive -exportPath "$TMPD/out" -exportOptionsPlist "$TMPD/ExportOptions.plist"
IPA="$(find "$TMPD/out" -maxdepth 2 -name '*.ipa' | head -n 1)"
cp "$IPA" %s/app-signed.ipa`, DistDir, DistDir)
	}
	return plan, nil
}
