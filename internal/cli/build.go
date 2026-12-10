package cli

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/mobile"
	"github.com/Students-of-Local/tentmaker/internal/sandbox"
	"github.com/Students-of-Local/tentmaker/internal/signing"
)

const usageBuild = `tentmaker build apk|aab|ipa|ipad [PATH] [--out DIR] [--sign PROFILE] [--unsigned] [--export METHOD] [--device-family universal|iphone|ipad] [--scheme SCHEME] [--flavor FLAVOR] [--device PEER] [--dry-run] [--json]`

type buildOpts struct {
	Target, Path, OutDir, SignProfile, ExportMethod, DeviceFamily, Scheme, Flavor, Device string
	DryRun                                                                                bool
}

type buildView struct {
	OK           bool             `json:"ok"`
	Plan         mobile.BuildPlan `json:"plan"`
	SandboxID    string           `json:"sandbox_id,omitempty"`
	Device       string           `json:"device,omitempty"`
	ArtifactPath string           `json:"artifact_path,omitempty"`
	DryRun       bool             `json:"dry_run,omitempty"`
}

func (a *app) cmdBuild(args []string) (any, error) {
	if len(args) == 0 {
		return nil, usage("tentmaker build apk|aab|ipa|ipad [PATH]", "build needs a target: apk, aab, ipa or ipad")
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(a.env.Stdout, usageBuild)
		return nil, nil
	}
	f := a.flags("build", usageBuild)
	var o buildOpts
	o.Target = args[0]
	f.StringVar(&o.OutDir, "out", "dist", "local output folder")
	f.StringVar(&o.SignProfile, "sign", "", "named signing profile")
	unsigned := f.Bool("unsigned", false, "build unsigned artifact")
	f.StringVar(&o.ExportMethod, "export", "", "iOS export method")
	f.StringVar(&o.DeviceFamily, "device-family", "", "universal, iphone or ipad")
	f.StringVar(&o.Scheme, "scheme", "", "Xcode scheme")
	f.StringVar(&o.Flavor, "flavor", "", "Android Gradle flavor")
	f.StringVar(&o.Device, "device", "", "pool peer")
	f.BoolVar(&o.DryRun, "dry-run", false, "print plan without running a sandbox")
	pos, err := a.parse(f, args[1:])
	if err != nil {
		return nil, err
	}
	if *unsigned && o.SignProfile != "" {
		return nil, usage("use either --sign PROFILE or --unsigned", "cannot combine --sign and --unsigned")
	}
	if len(pos) > 0 {
		o.Path = pos[0]
	} else if wd, err := a.env.Getwd(); err == nil {
		o.Path = wd
	}
	return a.runMobileBuild(a.ctx, o)
}

func (a *app) runMobileBuild(ctx context.Context, o buildOpts) (buildView, error) {
	proj := mobile.Detect(o.Path)
	req := mobile.BuildRequest{
		Target: o.Target, DeviceFamily: o.DeviceFamily, Scheme: o.Scheme, Flavor: o.Flavor,
	}
	var prof signing.Profile
	var sec signing.SecretPayload
	if o.SignProfile != "" {
		plat := signing.PlatformAndroid
		if strings.EqualFold(o.Target, "ipa") || strings.EqualFold(o.Target, "ipad") {
			plat = signing.PlatformIOS
		}
		st := a.signingStore()
		var err error
		if prof, err = st.Get(plat, o.SignProfile); err != nil {
			return buildView{}, fail("run `tentmaker signing list` to see configured profiles", "%v", err)
		}
		now := time.Now
		if a.env.Now != nil {
			now = a.env.Now
		}
		if !prof.ExpiresAt.IsZero() && now().After(prof.ExpiresAt) {
			return buildView{}, fail("rotate the expired signing profile with `sudo tentmaker signing add`", "signing profile %s/%s expired on %s", prof.Platform, prof.Name, prof.ExpiresAt.Format("2006-01-02"))
		}
		if len(prof.AllowedRepos) > 0 {
			repo := repoOriginInDir(o.Path)
			if repo == "" || !prof.AllowedForRepo(repo) {
				return buildView{}, fail("add this repo via --allow-repo or choose an allowed signing profile", "signing profile %s/%s is not allowed for repo %q", prof.Platform, prof.Name, repo)
			}
		}
		if !o.DryRun {
			if sec, err = st.LoadSecret(plat, o.SignProfile); err != nil {
				return buildView{}, fail("run with sudo if signing secrets require root access", "%v", err)
			}
		}
		req.SignMode = prof.Mode
		req.Alias, req.APIKeyID, req.IssuerID = prof.Alias, prof.APIKeyID, prof.IssuerID
		if req.DeviceFamily == "" {
			req.DeviceFamily = prof.DeviceFamily
		}
	}
	plan, err := mobile.PlanBuild(proj, req)
	if err != nil {
		return buildView{}, fail("check project structure and flags", "%v", err)
	}
	if o.DryRun {
		a.out("dry-run %s (%s) on %s sandbox -> %s/%s\n", plan.Target, plan.Stack, plan.TargetOS, o.OutDir, plan.ArtifactName)
		return buildView{OK: true, Plan: plan, DryRun: true}, nil
	}
	if plan.TargetOS == "macos" && a.env.GOOS != "darwin" {
		return buildView{}, fail("run `tentmaker build "+plan.Target+"` on your Apple silicon Mac or use `tentmaker init mobile --write`", "iOS/iPadOS local sandbox builds require Apple silicon macOS (this host is %s)", a.env.GOOS)
	}
	outDir := o.OutDir
	if outDir == "" {
		outDir = "dist"
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return buildView{}, fail("check --out directory permissions", "create %s: %v", outDir, err)
	}
	sbx, err := a.sandboxCreate(ctx, sandboxOpts{OS: plan.TargetOS, Device: o.Device, TTL: "45m", Copy: o.Path})
	if err != nil {
		return buildView{}, err
	}
	cleanupBuild := func() { _, _ = a.sandboxRemove(context.WithoutCancel(ctx), []string{sbx.ID}) }
	if err := a.execBuildStep(ctx, sbx.ID, plan.BuildScript, nil, 2400, "mobile build"); err != nil {
		cleanupBuild()
		return buildView{}, err
	}
	if !plan.Signed {
		defer cleanupBuild()
		if _, err := a.sandboxCopy(ctx, sbx.ID+":"+plan.DistDir+"/"+plan.ArtifactName, outDir); err != nil {
			return buildView{}, err
		}
		artPath := filepath.Join(outDir, plan.ArtifactName)
		a.out("built %s on %s (%s)\n", artPath, sbx.Device, plan.TargetOS)
		return buildView{OK: true, Plan: plan, SandboxID: sbx.ID, Device: sbx.Device, ArtifactPath: artPath}, nil
	}
	stageDir, err := os.MkdirTemp("", "tentmaker-sign-stage-")
	if err != nil {
		cleanupBuild()
		return buildView{}, err
	}
	defer os.RemoveAll(stageDir)
	_ = os.Chmod(stageDir, 0o700)
	if _, err := a.sandboxCopy(ctx, sbx.ID+":"+plan.UnsignedArtifact, stageDir); err != nil {
		cleanupBuild()
		return buildView{}, err
	}
	if _, err := a.sandboxRemove(context.WithoutCancel(ctx), []string{sbx.ID}); err != nil {
		return buildView{}, fail("stop the build sandbox before retrying", "destroy build sandbox %s before signing: %v", sbx.ID, err)
	}
	signSbx, err := a.sandboxCreate(ctx, sandboxOpts{OS: plan.TargetOS, Device: o.Device, TTL: "15m"})
	if err != nil {
		return buildView{}, err
	}
	defer func() { _, _ = a.sandboxRemove(context.WithoutCancel(ctx), []string{signSbx.ID}) }()
	if _, err := a.sandboxCopy(ctx, filepath.Join(stageDir, filepath.Base(plan.UnsignedArtifact)), signSbx.ID+":"+filepath.Dir(plan.UnsignedArtifact)); err != nil {
		return buildView{}, err
	}
	stdinData, err := buildSigningStdin(prof, sec, o.ExportMethod)
	if err != nil {
		return buildView{}, fail("check signing profile configuration", "%v", err)
	}
	if err := a.execBuildStep(ctx, signSbx.ID, plan.SignScript, strings.NewReader(stdinData), 600, "post-build signing"); err != nil {
		return buildView{}, err
	}
	if _, err := a.sandboxCopy(ctx, signSbx.ID+":"+plan.DistDir+"/"+plan.ArtifactName, outDir); err != nil {
		return buildView{}, err
	}
	artPath := filepath.Join(outDir, plan.ArtifactName)
	a.out("built %s on %s (%s)\n", artPath, signSbx.Device, plan.TargetOS)
	return buildView{OK: true, Plan: plan, SandboxID: signSbx.ID, Device: signSbx.Device, ArtifactPath: artPath}, nil
}

func (a *app) execBuildStep(ctx context.Context, id, script string, stdin io.Reader, timeoutS int64, label string) error {
	var stdout, stderr io.Writer = a.env.Stdout, a.env.Stderr
	var outBuf, errBuf capWriter
	if a.json {
		stdout, stderr = &outBuf, &errBuf
	}
	ex, err := a.sandboxExec(ctx, id, sandbox.ExecRequest{Argv: []string{"sh", "-c", script}, TimeoutS: timeoutS}, stdin, stdout, stderr)
	if err != nil {
		return err
	}
	if ex.ExitCode == 0 {
		return nil
	}
	if a.json {
		tail := strings.TrimSpace(errBuf.b.String())
		if tail == "" {
			tail = strings.TrimSpace(outBuf.b.String())
		}
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
		if tail != "" {
			return fail("inspect the failure tail", "%s failed (exit %d): %s", label, ex.ExitCode, tail)
		}
	}
	return fail("inspect the build log above", "%s failed with exit code %d", label, ex.ExitCode)
}

func repoOriginInDir(dir string) string {
	for cur, i := dir, 0; i < 20; i++ {
		if b, ok := readGitConfig(cur); ok {
			orig := strings.TrimSuffix(strings.TrimSpace(gitOrigin(string(b))), ".git")
			if r := repoFromOrigin(orig, "github.com"); r != "" {
				return r
			}
			if idx := strings.Index(orig, "://"); idx >= 0 {
				if _, rest, ok := strings.Cut(orig[idx+3:], "/"); ok {
					return strings.Trim(rest, "/")
				}
			}
			if _, rest, ok := strings.Cut(orig, ":"); ok {
				return strings.Trim(rest, "/")
			}
			return ""
		}
		if parent := filepath.Dir(cur); parent == cur {
			break
		} else {
			cur = parent
		}
	}
	return ""
}

func buildSigningStdin(p signing.Profile, sec signing.SecretPayload, exportOverride string) (string, error) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	if p.Platform == signing.PlatformAndroid {
		return sec.KeystoreBase64 + "\n" + b64(sec.StorePassword) + "\n" + b64(sec.KeyPassword) + "\n", nil
	}
	if p.Platform != signing.PlatformIOS {
		return "", fmt.Errorf("unsupported signing platform %q", p.Platform)
	}
	method, style := exportOverride, "automatic"
	if method == "" {
		method = p.ExportMethod
	}
	if p.Mode == signing.ModeP12 {
		style = "manual"
	}
	plist, err := signing.ExportOptionsPlist(signing.ExportOpts{Method: method, TeamID: p.TeamID, SigningStyle: style})
	if err != nil {
		return "", err
	}
	if p.Mode == signing.ModeAPIKey {
		return b64(sec.APIKeyPEM) + "\n" + b64(plist) + "\n", nil
	}
	return sec.P12Base64 + "\n" + b64(sec.P12Password) + "\n" + sec.ProfileBase64 + "\n" + b64(plist) + "\n", nil
}
