package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSigningCLILifecycleAndNoSecretLeak(t *testing.T) {
	f := newFixture(t)
	f.setUp()
	canaryA := "unit-ios-canary-alpha"
	canaryB := "unit-android-canary-beta"

	// Non-root cannot add.
	f.isRoot.Store(false)
	if c := f.run(canaryA, "signing", "add", "ios", "--name", "prod", "--team-id", "TEAM1", "--api-key-id", "K1", "--issuer-id", "I1", "--secret-stdin"); c != ExitRoot {
		t.Fatalf("non-root signing add: exit %d, want %d", c, ExitRoot)
	}

	// Root adds iOS API-key profile and Android keystore profile.
	f.isRoot.Store(true)
	if c := f.run(canaryA, "signing", "add", "ios", "--name", "prod", "--team-id", "TEAM1", "--api-key-id", "K1", "--issuer-id", "I1", "--device-family", "ipad", "--expires", "2027-01-01", "--secret-stdin", "--json"); c != ExitOK {
		t.Fatalf("add ios failed (%d): %s %s", c, f.stdout, f.stderr)
	}
	ks := filepath.Join(t.TempDir(), "rel.jks")
	if err := os.WriteFile(ks, []byte("fake-keystore-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]string{"store_password": canaryB, "key_password": canaryB})
	if c := f.run(string(payload), "signing", "add", "android", "--name", "play", "--keystore-file", ks, "--alias", "release", "--secret-stdin", "--secret-json", "--json"); c != ExitOK {
		t.Fatalf("add android failed (%d): %s %s", c, f.stdout, f.stderr)
	}
	// Plaintext value starting with '{' must work without --secret-json.
	if c := f.run("{brace-value", "signing", "add", "android", "--name", "brace", "--keystore-file", ks, "--alias", "release", "--secret-stdin", "--json"); c != ExitOK {
		t.Fatalf("add android brace value failed (%d): %s %s", c, f.stdout, f.stderr)
	}

	// Non-root list and show print metadata only, never secrets.
	f.isRoot.Store(false)
	if c := f.run("", "signing", "list", "--json"); c != ExitOK {
		t.Fatalf("list failed (%d): %s %s", c, f.stdout, f.stderr)
	}
	if strings.Contains(f.stdout.String(), canaryA) || strings.Contains(f.stdout.String(), canaryB) {
		t.Fatalf("secret leaked in signing list: %s", f.stdout)
	}
	if c := f.run("", "signing", "show", "ios", "prod", "--json"); c != ExitOK || !strings.Contains(f.stdout.String(), `"team_id":"TEAM1"`) {
		t.Fatalf("show ios failed (%d): %s %s", c, f.stdout, f.stderr)
	}

	// Root deletes profile.
	f.isRoot.Store(true)
	if c := f.run("", "signing", "rm", "ios", "prod", "--json"); c != ExitOK {
		t.Fatalf("rm failed (%d): %s %s", c, f.stdout, f.stderr)
	}
}
