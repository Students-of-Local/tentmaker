// Package signing manages zero-leak code-signing profiles for iOS/iPadOS
// (.ipa) and Android (.apk/.aab). Secrets live only in internal/secrets under
// signing-ios-<name> and signing-android-<name>; non-secret metadata lives in
// <stateDir>/signing/profiles.json. Android signing runs post-build via file
// password inputs (never argv or Gradle signingConfigs).
package signing

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/config"
	"github.com/Students-of-Local/tentmaker/internal/secrets"
)

const (
	PlatformIOS     = "ios"
	PlatformAndroid = "android"
	ModeAPIKey      = "api-key"
	ModeP12         = "p12"
	ModeKeystore    = "keystore"
)

var profileNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// Profile holds non-secret metadata for one signing profile.
type Profile struct {
	Name         string    `json:"name"`
	Platform     string    `json:"platform"`
	Mode         string    `json:"mode"`
	TeamID       string    `json:"team_id,omitempty"`
	APIKeyID     string    `json:"api_key_id,omitempty"`
	IssuerID     string    `json:"issuer_id,omitempty"`
	ExportMethod string    `json:"export_method,omitempty"`
	DeviceFamily string    `json:"device_family,omitempty"`
	Alias        string    `json:"alias,omitempty"`
	AllowedRepos []string  `json:"allowed_repos,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// SecretPayload holds secret material stored only in internal/secrets.
type SecretPayload struct {
	APIKeyPEM      string `json:"api_key_pem,omitempty"`
	P12Base64      string `json:"p12_base64,omitempty"`
	P12Password    string `json:"p12_password,omitempty"`
	ProfileBase64  string `json:"profile_base64,omitempty"`
	KeystoreBase64 string `json:"keystore_base64,omitempty"`
	StorePassword  string `json:"store_password,omitempty"`
	KeyPassword    string `json:"key_password,omitempty"`
}

// SecretKey returns the internal/secrets key name for (platform, name).
func SecretKey(platform, name string) (string, error) {
	if platform != PlatformIOS && platform != PlatformAndroid {
		return "", fmt.Errorf("signing platform %q must be ios or android", platform)
	}
	if !profileNameRe.MatchString(name) {
		return "", fmt.Errorf("signing profile name %q must be 1 to 32 lowercase letters, digits, '.', '_' or '-'", name)
	}
	return "signing-" + platform + "-" + name, nil
}

// Store persists profile metadata in stateDir and secret bytes in secrets.
type Store struct {
	stateDir string
	secrets  secrets.Store
}

func NewStore(stateDir string, sec secrets.Store) *Store {
	return &Store{stateDir: stateDir, secrets: sec}
}
func (s *Store) metaPath() string         { return filepath.Join(s.stateDir, "signing", "profiles.json") }
func (s *Store) List() ([]Profile, error) { return s.loadAll() }

func (s *Store) loadAll() ([]Profile, error) {
	b, err := os.ReadFile(s.metaPath())
	if errors.Is(err, fs.ErrNotExist) {
		return []Profile{}, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Profile
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("read signing profiles: %w", err)
	}
	return out, nil
}

func (s *Store) saveAll(ps []Profile) error {
	sort.Slice(ps, func(i, j int) bool {
		return ps[i].Platform < ps[j].Platform || (ps[i].Platform == ps[j].Platform && ps[i].Name < ps[j].Name)
	})
	b, err := json.MarshalIndent(ps, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteAtomic(s.metaPath(), b, 0o644)
}

func (s *Store) Save(p Profile, sec SecretPayload) error {
	key, err := SecretKey(p.Platform, p.Name)
	if err != nil {
		return err
	}
	if err := validateProfile(p, sec); err != nil {
		return err
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC()
	}
	rawSec, err := json.Marshal(sec)
	if err != nil {
		return errors.New("encode signing secret failed")
	}
	if err := s.secrets.Set(key, rawSec); err != nil {
		return fmt.Errorf("store signing secret for %s/%s: %w", p.Platform, p.Name, err)
	}
	all, err := s.loadAll()
	if err != nil {
		return err
	}
	for i := range all {
		if all[i].Platform == p.Platform && all[i].Name == p.Name {
			all[i] = p
			return s.saveAll(all)
		}
	}
	return s.saveAll(append(all, p))
}

func (s *Store) Get(platform, name string) (Profile, error) {
	if _, err := SecretKey(platform, name); err != nil {
		return Profile{}, err
	}
	all, err := s.loadAll()
	if err != nil {
		return Profile{}, err
	}
	for _, p := range all {
		if p.Platform == platform && p.Name == name {
			return p, nil
		}
	}
	return Profile{}, fmt.Errorf("signing profile %s/%s not found", platform, name)
}

func (s *Store) LoadSecret(platform, name string) (SecretPayload, error) {
	key, err := SecretKey(platform, name)
	if err != nil {
		return SecretPayload{}, err
	}
	b, err := s.secrets.Get(key)
	if err != nil {
		return SecretPayload{}, fmt.Errorf("signing secret %s/%s unavailable: %w", platform, name, err)
	}
	var sec SecretPayload
	if err := json.Unmarshal(b, &sec); err != nil {
		return SecretPayload{}, fmt.Errorf("signing secret %s/%s is malformed", platform, name)
	}
	return sec, nil
}

func (s *Store) Delete(platform, name string) error {
	key, err := SecretKey(platform, name)
	if err != nil {
		return err
	}
	if err := s.secrets.Delete(key); err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return err
	}
	all, err := s.loadAll()
	if err != nil {
		return err
	}
	kept := all[:0]
	for _, p := range all {
		if p.Platform != platform || p.Name != name {
			kept = append(kept, p)
		}
	}
	return s.saveAll(kept)
}

func (s *Store) ExpiringSoon(now time.Time, within time.Duration) ([]Profile, error) {
	all, err := s.loadAll()
	if err != nil {
		return nil, err
	}
	var out []Profile
	for _, p := range all {
		if !p.ExpiresAt.IsZero() && !p.ExpiresAt.After(now.Add(within)) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (p Profile) AllowedForRepo(repo string) bool {
	if len(p.AllowedRepos) == 0 {
		return true
	}
	for _, r := range p.AllowedRepos {
		if strings.EqualFold(strings.TrimSpace(r), strings.TrimSpace(repo)) {
			return true
		}
	}
	return false
}

func validExportMethod(m string) bool {
	return m == "development" || m == "ad-hoc" || m == "app-store" || m == "app-store-connect" || m == "enterprise"
}

func validateProfile(p Profile, sec SecretPayload) error {
	if p.Platform == PlatformIOS {
		if p.ExportMethod != "" && !validExportMethod(p.ExportMethod) {
			return fmt.Errorf("export method %q must be development, ad-hoc, app-store or enterprise", p.ExportMethod)
		}
		if _, err := TargetDeviceFamily(p.DeviceFamily); err != nil {
			return err
		}
		if p.Mode == ModeAPIKey && p.TeamID != "" && p.APIKeyID != "" && p.IssuerID != "" && strings.TrimSpace(sec.APIKeyPEM) != "" {
			return nil
		}
		if p.Mode == ModeP12 && p.TeamID != "" && sec.P12Base64 != "" {
			return nil
		}
		return fmt.Errorf("invalid iOS %q profile: check required team_id, key, or certificate fields", p.Mode)
	}
	if p.Platform == PlatformAndroid {
		if p.Mode != ModeKeystore || p.Alias == "" || sec.KeystoreBase64 == "" || sec.StorePassword == "" {
			return errors.New("Android keystore profile needs mode=keystore, alias, keystore bytes, and store password")
		}
		return nil
	}
	return fmt.Errorf("signing platform %q must be ios or android", p.Platform)
}

// TargetDeviceFamily maps "iphone", "ipad", or "universal"/empty to Xcode's TARGETED_DEVICE_FAMILY.
func TargetDeviceFamily(family string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(family)) {
	case "", "universal":
		return "1,2", nil
	case "iphone":
		return "1", nil
	case "ipad":
		return "2", nil
	default:
		return "", fmt.Errorf("device family %q must be universal, iphone or ipad", family)
	}
}
