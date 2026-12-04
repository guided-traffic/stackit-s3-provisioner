package stackit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// accountPaths returns the two SA key files at the repo root, skipping the test
// if they are absent (e.g. in CI without secrets).
func accountPaths(t *testing.T) (string, string) {
	t.Helper()
	a1 := envOr("STACKIT_ACCOUNT_1", filepath.Join("..", "account-1.json"))
	a2 := envOr("STACKIT_ACCOUNT_2", filepath.Join("..", "account-2.json"))
	for _, p := range []string{a1, a2} {
		if _, err := os.Stat(p); err != nil {
			t.Skipf("SA key file %s not present: %v", p, err)
		}
	}
	return a1, a2
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// TestLoadAccount verifies the SA key files parse and carry the data we depend
// on: a non-empty projectId and issuer, and that the two accounts are distinct
// projects (the basis of the isolation property). Offline — no API calls.
func TestLoadAccount(t *testing.T) {
	p1, p2 := accountPaths(t)

	a1, err := LoadAccount(p1, "")
	if err != nil {
		t.Fatalf("LoadAccount(%s): %v", p1, err)
	}
	a2, err := LoadAccount(p2, "")
	if err != nil {
		t.Fatalf("LoadAccount(%s): %v", p2, err)
	}

	if a1.ProjectID == "" || a2.ProjectID == "" {
		t.Fatalf("empty projectId: a1=%q a2=%q", a1.ProjectID, a2.ProjectID)
	}
	if a1.Issuer == "" || a2.Issuer == "" {
		t.Fatalf("empty issuer: a1=%q a2=%q", a1.Issuer, a2.Issuer)
	}
	if a1.ProjectID == a2.ProjectID {
		t.Fatalf("both accounts share project %s — isolation test would be meaningless", a1.ProjectID)
	}
	t.Logf("account-1: project=%s sa=%s", a1.ProjectID, a1.Issuer)
	t.Logf("account-2: project=%s sa=%s", a2.ProjectID, a2.Issuer)
}

func TestLoadAccountErrors(t *testing.T) {
	if _, err := LoadAccount(filepath.Join(t.TempDir(), "missing.json"), ""); err == nil {
		t.Fatal("expected error for missing file")
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"credentials":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAccount(bad, ""); err == nil {
		t.Fatal("expected error for key file without projectId")
	}
	empty := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The operator has to reject an empty key itself. Handing empty content to
	// the SDK does not fail cleanly: it falls through to the SDK's own
	// credential search (environment variables, a credentials file in the home
	// directory), so the outcome would depend on ambient state rather than on
	// the key that was actually supplied.
	if _, err := LoadAccount(empty, ""); err == nil {
		t.Fatal("expected error for an empty key file")
	}
}

// TestLoadAccountProjectBinding pins where the project comes from: the
// configured id when there is one, the key's own projectId otherwise, and a
// refusal when the two disagree or neither exists (ADR 0005 D1, D7).
func TestLoadAccountProjectBinding(t *testing.T) {
	const configured = "11111111-1111-1111-1111-111111111111"
	cases := []struct {
		name    string
		opts    []saKeyOption
		project string
		want    string
		wantErr []string
	}{
		{name: "key only", project: "", want: fakeProject},
		{name: "configured, key carries none", opts: []saKeyOption{withoutProjectID()}, project: configured, want: configured},
		{name: "configured, key agrees", project: fakeProject, want: fakeProject},
		{name: "configured, key disagrees", project: configured, wantErr: []string{fakeProject, configured}},
		{name: "neither", opts: []saKeyOption{withoutProjectID()}, project: "", wantErr: []string{"STACKIT_PROJECT_ID"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newKeyFile(t, buildSAKey(t, tc.opts...))
			acc, err := LoadAccount(f.path, tc.project)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("LoadAccount succeeded with project %q, want an error", acc.ProjectID)
				}
				for _, sub := range tc.wantErr {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("error %q does not name %q", err, sub)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadAccount: %v", err)
			}
			if acc.ProjectID != tc.want {
				t.Errorf("ProjectID = %q, want %q", acc.ProjectID, tc.want)
			}
		})
	}
}

// TestLoadAccountValidUntil pins both shapes of the expiry field. The absent
// one is not a fallback: neither e2e key file carries validUntil, so it is what
// the offline and cloud suites actually run on.
func TestLoadAccountValidUntil(t *testing.T) {
	want := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)

	withExpiry := newKeyFile(t, buildSAKey(t, withValidUntil(want)))
	acc, err := LoadAccount(withExpiry.path, "")
	if err != nil {
		t.Fatalf("LoadAccount: %v", err)
	}
	if acc.ValidUntil == nil {
		t.Fatalf("ValidUntil = nil, want %s", want)
	}
	if !acc.ValidUntil.Equal(want) {
		t.Errorf("ValidUntil = %s, want %s", acc.ValidUntil, want)
	}

	withoutExpiry := newKeyFile(t, buildSAKey(t))
	acc, err = LoadAccount(withoutExpiry.path, "")
	if err != nil {
		t.Fatalf("LoadAccount: %v", err)
	}
	if acc.ValidUntil != nil {
		t.Errorf("ValidUntil = %s, want nil for a key file that carries none", acc.ValidUntil)
	}
}
