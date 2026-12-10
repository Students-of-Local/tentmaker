package signing

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// ExportOpts configures ExportOptions.plist for xcodebuild -exportArchive.
type ExportOpts struct {
	Method, TeamID, SigningStyle string
	ProvisioningProfiles         map[string]string
}

// ExportOptionsPlist renders a valid Apple XML ExportOptions.plist.
func ExportOptionsPlist(o ExportOpts) (string, error) {
	method, style := o.Method, o.SigningStyle
	if method == "" {
		method = "ad-hoc"
	}
	if !validExportMethod(method) {
		return "", fmt.Errorf("export method %q must be development, ad-hoc, app-store or enterprise", method)
	}
	if strings.TrimSpace(o.TeamID) == "" {
		return "", errors.New("ExportOptions.plist requires a non-empty team_id")
	}
	if style == "" {
		style = "automatic"
	}
	var b bytes.Buffer
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\">\n<dict>\n")
	writeKV(&b, "  ", "method", method)
	writeKV(&b, "  ", "teamID", o.TeamID)
	writeKV(&b, "  ", "signingStyle", style)
	if len(o.ProvisioningProfiles) > 0 {
		b.WriteString("  <key>provisioningProfiles</key>\n  <dict>\n")
		keys := make([]string, 0, len(o.ProvisioningProfiles))
		for k := range o.ProvisioningProfiles {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			writeKV(&b, "    ", k, o.ProvisioningProfiles[k])
		}
		b.WriteString("  </dict>\n")
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.String(), nil
}

func writeKV(b *bytes.Buffer, indent, k, v string) {
	b.WriteString(indent + "<key>")
	_ = xml.EscapeText(b, []byte(k))
	b.WriteString("</key>\n" + indent + "<string>")
	_ = xml.EscapeText(b, []byte(v))
	b.WriteString("</string>\n")
}
func AndroidPostBuildSignArgs(artifactPath, outPath, keystorePath, storePassFile, keyPassFile, alias string) (string, []string, error) {
	if artifactPath == "" || outPath == "" || keystorePath == "" || storePassFile == "" || alias == "" {
		return "", nil, errors.New("Android signing requires artifact, output, keystore, password file, and alias")
	}
	switch strings.ToLower(filepath.Ext(artifactPath)) {
	case ".apk":
		sp, kp := "file:"+storePassFile, "file:"+keyPassFile
		args := []string{"sign", "--ks", keystorePath, "--ks-pass", sp, "--ks-key-alias", alias}
		if keyPassFile != "" {
			args = append(args, "--key-pass", kp)
		}
		return "apksigner", append(args, "--out", outPath, artifactPath), nil
	case ".aab":
		args := []string{"-keystore", keystorePath, "-storepass:file", storePassFile}
		if keyPassFile != "" {
			args = append(args, "-keypass:file", keyPassFile)
		}
		return "jarsigner", append(args, "-signedjar", outPath, artifactPath, alias), nil
	}
	return "", nil, fmt.Errorf("unsupported Android artifact %q: expected .apk or .aab", filepath.Base(artifactPath))
}
