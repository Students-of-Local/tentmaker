package signing

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/secrets"
)

type memSecrets struct{ m map[string][]byte }

func (s *memSecrets) Get(name string) ([]byte, error) {
	b, ok := s.m[name]
	if !ok {
		return nil, secrets.ErrNotFound
	}
	return append([]byte(nil), b...), nil
}
func (s *memSecrets) Set(name string, v []byte) error {
	if s.m == nil {
		s.m = map[string][]byte{}
	}
	s.m[name] = append([]byte(nil), v...)
	return nil
}
func (s *memSecrets) Delete(name string) error { delete(s.m, name); return nil }

func TestStoreSeparatesMetadataAndSecrets(t *testing.T) {
	t.Parallel()
	sec := &memSecrets{}
	st := NewStore(t.TempDir(), sec)
	const canary = "SUPER-SECRET-P8-KEY-CANARY"
	p := Profile{
		Name: "prod", Platform: PlatformIOS, Mode: ModeAPIKey,
		TeamID: "TEAM123456", APIKeyID: "KEY123", IssuerID: "ISSUER-UUID",
		ExportMethod: "app-store", DeviceFamily: "universal",
		AllowedRepos: []string{"example-org/app"},
		ExpiresAt:    time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC),
	}
	if err := st.Save(p, SecretPayload{APIKeyPEM: canary}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if rawMeta, err := os.ReadFile(st.metaPath()); err != nil || strings.Contains(string(rawMeta), canary) {
		t.Fatalf("profiles.json err=%v or leaked secret", err)
	}
	if got, err := st.LoadSecret(PlatformIOS, "prod"); err != nil || got.APIKeyPEM != canary {
		t.Fatalf("LoadSecret = %+v, %v", got, err)
	}
	if got, err := st.Get(PlatformIOS, "prod"); err != nil || !got.AllowedForRepo("example-org/app") || got.AllowedForRepo("other/repo") {
		t.Fatalf("Get/AllowedForRepo: %+v, %v", got, err)
	}
	if exp, err := st.ExpiringSoon(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), 15*24*time.Hour); err != nil || len(exp) != 1 {
		t.Fatalf("ExpiringSoon = %+v, %v", exp, err)
	}
	if err := st.Delete(PlatformIOS, "prod"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if list, err := st.List(); err != nil || len(list) != 0 || sec.m["signing-ios-prod"] != nil {
		t.Fatalf("post-delete state invalid: %+v, %v", list, err)
	}
}

func TestTargetDeviceFamilyAndValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{{"", "1,2"}, {"universal", "1,2"}, {"iphone", "1"}, {"ipad", "2"}} {
		if got, err := TargetDeviceFamily(tc.in); err != nil || got != tc.want {
			t.Errorf("TargetDeviceFamily(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := TargetDeviceFamily("watch"); err == nil {
		t.Fatal("accepted invalid device family")
	}
	if _, err := SecretKey("ios", "../bad"); err == nil {
		t.Fatal("accepted path traversal profile name")
	}
}
