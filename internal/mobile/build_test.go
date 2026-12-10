package mobile

import (
	"strings"
	"testing"
)

func TestPlanBuildAndroidIOSIPadAndStacks(t *testing.T) {
	t.Parallel()
	proj := Project{
		Stack: StackReactNative, HasAndroid: true, HasIOS: true,
		AndroidDir: "android", IOSWorkspace: "ios/Demo.xcworkspace", Scheme: "Demo",
	}

	// Signed APK disables build cache, resolves apksigner via ANDROID_HOME, and runs npm ci.
	apk, err := PlanBuild(proj, BuildRequest{Target: "apk", SignMode: "keystore", Alias: "release"})
	if err != nil || apk.TargetOS != "linux" || !apk.Signed || apk.UseBuildCache {
		t.Fatalf("PlanBuild apk = %+v, %v", apk, err)
	}
	if !strings.Contains(apk.BuildScript, "npm ci") || !strings.Contains(apk.SignScript, "ANDROID_HOME") || !strings.Contains(apk.SignScript, `--ks-pass "file:$TMPD/sp"`) {
		t.Fatalf("apk scripts invalid:\n%s\n---\n%s", apk.BuildScript, apk.SignScript)
	}

	// Signed AAB uses jarsigner -storepass:file.
	if aab, err := PlanBuild(proj, BuildRequest{Target: "aab", SignMode: "keystore", Alias: "release"}); err != nil || !strings.Contains(aab.SignScript, `-storepass:file "$TMPD/sp"`) {
		t.Fatalf("PlanBuild aab = %+v, %v", aab, err)
	}

	// iPad target forces TARGETED_DEVICE_FAMILY=2, runs pod install for React Native, and uses fast parallel/cached xcodebuild flags.
	ipad, err := PlanBuild(proj, BuildRequest{Target: "ipad"})
	if err != nil || ipad.TargetOS != "macos" || ipad.DeviceFamily != "ipad" || !strings.Contains(ipad.BuildScript, "pod install") || !strings.Contains(ipad.BuildScript, "TARGETED_DEVICE_FAMILY=2") || !strings.Contains(ipad.BuildScript, "-clonedSourcePackagesDirPath") || !strings.Contains(ipad.BuildScript, "-parallelizeTargets") {
		t.Fatalf("PlanBuild ipad = %+v, %v", ipad, err)
	}

	// P12 signing uses stdin `security -i`, never argv passwords, installs `<UUID>.mobileprovision`, and never uses shared cache env vars.
	p12, err := PlanBuild(proj, BuildRequest{Target: "ipa", SignMode: "p12"})
	if err != nil || p12.UseBuildCache || p12.UnsignedArtifact != ".tentmaker-build/App.xcarchive" || strings.Contains(p12.BuildScript, "TENTMAKER_SPM_CLONED_PACKAGES") {
		t.Fatalf("PlanBuild p12 = %+v, %v", p12, err)
	}
	if !strings.Contains(p12.SignScript, "security -i <") || !strings.Contains(p12.SignScript, "$UUID.mobileprovision") || strings.Contains(p12.SignScript, "security create-keychain -p") {
		t.Fatalf("p12 SignScript unsafe:\n%s", p12.SignScript)
	}

	// Managed Expo resolves workspace dynamically.
	expo := Project{Stack: StackExpo, HasAndroid: true, HasIOS: true}
	if ep, err := PlanBuild(expo, BuildRequest{Target: "ipa"}); err != nil || !strings.Contains(ep.BuildScript, "expo prebuild") || !strings.Contains(ep.BuildScript, `find ios -maxdepth 1 -name '*.xcworkspace'`) {
		t.Fatalf("PlanBuild expo = %+v, %v", ep, err)
	}

	if _, err := PlanBuild(proj, BuildRequest{Target: "ipa", Scheme: "App;rm -rf /"}); err == nil {
		t.Fatal("accepted unsafe scheme")
	}
}
