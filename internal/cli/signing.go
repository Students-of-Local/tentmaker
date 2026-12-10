package cli

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/signing"
)

const usageSigning = `tentmaker signing list [--json]
tentmaker signing show ios|android NAME [--json]
sudo tentmaker signing add ios --name NAME --team-id TEAM [--api-key-id ID --issuer-id ISS --secret-stdin | --p12-file FILE [--profile-file FILE] [--secret-stdin]] [--export METHOD] [--device-family universal|iphone|ipad] [--allow-repo OWNER/REPO,...] [--expires YYYY-MM-DD] [--json]
sudo tentmaker signing add android --name NAME --keystore-file FILE --alias ALIAS --secret-stdin [--secret-json] [--allow-repo OWNER/REPO,...] [--expires YYYY-MM-DD] [--json]
sudo tentmaker signing rm ios|android NAME [--json]

Manage named iOS/iPadOS and Android signing profiles. Secrets live in the
host secret store; list and show print metadata only.`

type signingView struct {
	OK       bool              `json:"ok"`
	Platform string            `json:"platform,omitempty"`
	Name     string            `json:"name,omitempty"`
	Profile  *signing.Profile  `json:"profile,omitempty"`
	Profiles []signing.Profile `json:"profiles,omitempty"`
}

func (a *app) signingStore() *signing.Store {
	stateDir := a.env.Paths.State
	if cfg, exists, err := a.loadConfig(); err == nil && exists {
		stateDir = a.resolved(cfg).StateDir
	}
	return signing.NewStore(stateDir, a.env.Secrets)
}

func (a *app) cmdSigning(args []string) (any, error) {
	if len(args) == 0 {
		return nil, usage("run `tentmaker signing --help`", "signing needs list, show, add or rm")
	}
	switch args[0] {
	case "-h", "--help":
		fmt.Fprintln(a.env.Stdout, usageSigning)
		return nil, nil
	case "list", "ls":
		if _, err := a.parse(a.flags("signing list", usageSigning), args[1:]); err != nil {
			return nil, err
		}
		ps, err := a.signingStore().List()
		if err != nil {
			return nil, fail("check "+a.env.Paths.State, "%v", err)
		}
		if !a.json {
			if len(ps) == 0 {
				a.out("no signing profiles configured\n")
			} else {
				tw := tabwriter.NewWriter(a.env.Stdout, 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "PLATFORM\tNAME\tMODE\tDETAILS")
				for _, p := range ps {
					detail := p.TeamID
					if p.Platform == signing.PlatformAndroid {
						detail = "alias=" + p.Alias
					} else if p.ExportMethod != "" {
						detail += " (" + p.ExportMethod + ")"
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", p.Platform, p.Name, p.Mode, detail)
				}
				tw.Flush()
			}
		}
		return signingView{OK: true, Profiles: ps}, nil
	case "show":
		pos, err := a.parse(a.flags("signing show", usageSigning), args[1:])
		if err != nil {
			return nil, err
		}
		if len(pos) != 2 {
			return nil, usage("tentmaker signing show ios|android NAME", "signing show needs PLATFORM and NAME")
		}
		p, err := a.signingStore().Get(pos[0], pos[1])
		if err != nil {
			return nil, fail("run `tentmaker signing list`", "%v", err)
		}
		if !a.json {
			a.out("%s/%s (%s) team=%s alias=%s\n", p.Platform, p.Name, p.Mode, p.TeamID, p.Alias)
		}
		return signingView{OK: true, Profile: &p}, nil
	case "add":
		if err := a.needRoot(); err != nil {
			return nil, err
		}
		if len(args) < 2 {
			return nil, usage("tentmaker signing add ios|android ...", "signing add needs ios or android")
		}
		if args[1] == signing.PlatformIOS {
			return a.cmdSigningAddIOS(args[2:])
		}
		if args[1] == signing.PlatformAndroid {
			return a.cmdSigningAddAndroid(args[2:])
		}
		return nil, usage("use ios or android", "unknown signing platform %q", args[1])
	case "rm", "remove":
		if err := a.needRoot(); err != nil {
			return nil, err
		}
		pos, err := a.parse(a.flags("signing rm", usageSigning), args[1:])
		if err != nil {
			return nil, err
		}
		if len(pos) != 2 {
			return nil, usage("sudo tentmaker signing rm ios|android NAME", "signing rm needs PLATFORM and NAME")
		}
		if err := a.signingStore().Delete(pos[0], pos[1]); err != nil {
			return nil, fail("check permissions", "%v", err)
		}
		a.out("removed signing profile %s/%s\n", pos[0], pos[1])
		return signingView{OK: true, Platform: pos[0], Name: pos[1]}, nil
	default:
		return nil, usage("run `tentmaker signing --help`", "unknown signing subcommand %q", args[0])
	}
}

func (a *app) readSigningSecretStdin(useStdin bool) (string, error) {
	if useStdin {
		b, err := io.ReadAll(io.LimitReader(a.env.Stdin, 1<<20))
		return strings.TrimRight(string(b), "\r\n"), err
	}
	if a.env.StdinTTY && a.env.ReadSecret != nil {
		b, err := a.env.ReadSecret()
		return strings.TrimRight(string(b), "\r\n"), err
	}
	return "", usage("pass --secret-stdin to pipe secrets safely", "secret input requires --secret-stdin when stdin is not a terminal")
}

func parseSigningExpiry(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, usage("use YYYY-MM-DD for --expires", "invalid --expires %q", s)
	}
	return t.UTC(), nil
}

func (a *app) cmdSigningAddIOS(args []string) (any, error) {
	f := a.flags("signing add ios", usageSigning)
	name := f.String("name", "", "profile name")
	teamID := f.String("team-id", "", "Apple Developer Team ID")
	keyID := f.String("api-key-id", "", "App Store Connect API Key ID")
	issuerID := f.String("issuer-id", "", "App Store Connect Issuer ID")
	p12File := f.String("p12-file", "", "path to .p12 certificate")
	profFile := f.String("profile-file", "", "path to .mobileprovision")
	exportMethod := f.String("export", "ad-hoc", "export method")
	deviceFamily := f.String("device-family", "universal", "universal, iphone or ipad")
	allowRepo := f.String("allow-repo", "", "comma-separated repo allowlist")
	expires := f.String("expires", "", "optional expiry YYYY-MM-DD")
	secretStdin := f.Bool("secret-stdin", false, "read .p8 key or .p12 password from stdin")
	if _, err := a.parse(f, args); err != nil {
		return nil, err
	}
	exp, err := parseSigningExpiry(*expires)
	if err != nil {
		return nil, err
	}
	p := signing.Profile{
		Name: *name, Platform: signing.PlatformIOS, TeamID: *teamID, APIKeyID: *keyID,
		IssuerID: *issuerID, ExportMethod: *exportMethod, DeviceFamily: *deviceFamily,
		AllowedRepos: splitList(*allowRepo), ExpiresAt: exp,
	}
	var sec signing.SecretPayload
	if *p12File != "" {
		p.Mode = signing.ModeP12
		b, err := os.ReadFile(*p12File)
		if err != nil {
			return nil, fail("check --p12-file path", "read p12: %v", err)
		}
		sec.P12Base64 = base64.StdEncoding.EncodeToString(b)
		if *profFile != "" {
			pb, err := os.ReadFile(*profFile)
			if err != nil {
				return nil, fail("check --profile-file path", "read profile: %v", err)
			}
			sec.ProfileBase64 = base64.StdEncoding.EncodeToString(pb)
		}
		if *secretStdin {
			if sec.P12Password, err = a.readSigningSecretStdin(true); err != nil {
				return nil, err
			}
		}
	} else {
		p.Mode = signing.ModeAPIKey
		if sec.APIKeyPEM, err = a.readSigningSecretStdin(*secretStdin); err != nil {
			return nil, err
		}
	}
	if err := a.signingStore().Save(p, sec); err != nil {
		return nil, fail("check required iOS signing flags", "%v", err)
	}
	a.out("saved iOS signing profile %s (%s)\n", p.Name, p.Mode)
	return signingView{OK: true, Profile: &p}, nil
}

func (a *app) cmdSigningAddAndroid(args []string) (any, error) {
	f := a.flags("signing add android", usageSigning)
	name := f.String("name", "", "profile name")
	ksFile := f.String("keystore-file", "", "path to .jks/.p12 keystore")
	alias := f.String("alias", "", "key alias")
	allowRepo := f.String("allow-repo", "", "comma-separated repo allowlist")
	expires := f.String("expires", "", "optional expiry YYYY-MM-DD")
	secretStdin := f.Bool("secret-stdin", false, "read keystore credential from stdin")
	secretJSON := f.Bool("secret-json", false, "parse stdin as JSON")
	if _, err := a.parse(f, args); err != nil {
		return nil, err
	}
	if *ksFile == "" {
		return nil, usage("pass --keystore-file PATH", "Android signing add requires --keystore-file")
	}
	ksBytes, err := os.ReadFile(*ksFile)
	if err != nil {
		return nil, fail("check --keystore-file path", "read keystore: %v", err)
	}
	v, err := a.readSigningSecretStdin(*secretStdin)
	if err != nil {
		return nil, err
	}
	exp, err := parseSigningExpiry(*expires)
	if err != nil {
		return nil, err
	}
	var sec signing.SecretPayload
	if *secretJSON {
		if json.Unmarshal([]byte(v), &sec) != nil {
			return nil, usage("pass JSON with store and key fields", "secret stdin is not valid JSON")
		}
	} else {
		sec.StorePassword = v
	}
	sec.KeystoreBase64 = base64.StdEncoding.EncodeToString(ksBytes)
	p := signing.Profile{
		Name: *name, Platform: signing.PlatformAndroid, Mode: signing.ModeKeystore,
		Alias: *alias, AllowedRepos: splitList(*allowRepo), ExpiresAt: exp,
	}
	if err := a.signingStore().Save(p, sec); err != nil {
		return nil, fail("check required Android signing flags", "%v", err)
	}
	a.out("saved Android signing profile %s (alias %s)\n", p.Name, p.Alias)
	return signingView{OK: true, Profile: &p}, nil
}
