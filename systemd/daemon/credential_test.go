package daemon

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeCredentialFixture(t *testing.T, dir, name string, data []byte, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0600) })
	return p
}

func TestReadCredentialOrEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	t.Setenv("FASTKIT_TEST_CRED_ENV", "from-env")
	writeCredentialFixture(t, dir, "value", []byte("  hello-secret\n"), 0400)
	writeCredentialFixture(t, dir, "blank", []byte("  \n\t "), 0400)
	for _, tc := range []struct {
		name, cred, env, want string
		wantErr               error
	}{
		{"both_empty", "  ", " ", "", nil},
		{"env_fallback", "", "FASTKIT_TEST_CRED_ENV", "from-env", nil},
		{"credential_takes_priority", " value ", "FASTKIT_TEST_CRED_ENV", "hello-secret", nil},
		{"blank_fails_closed", "blank", "FASTKIT_TEST_CRED_ENV", "", ErrEmptyCredential},
		{"missing_fails_closed", "missing", "FASTKIT_TEST_CRED_ENV", "", os.ErrNotExist},
		{"unset_dir_fails_closed", "value", "FASTKIT_TEST_CRED_ENV", "", ErrCredentialsUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantErr == ErrCredentialsUnavailable {
				t.Setenv("CREDENTIALS_DIRECTORY", "")
			}
			got, err := ReadCredentialOrEnv(tc.cred, tc.env, 1024)
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Errorf("got %q, %v; want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestResolveCredentialPath(t *testing.T) {
	dir := t.TempDir()
	if got, ok := resolveCredentialPath(dir, "redis_url"); !ok || got != filepath.Join(dir, "redis_url") {
		t.Fatalf("valid credential = (%q, %v)", got, ok)
	}
	for _, tc := range []struct {
		dir, name string
	}{
		{"", "redis_url"},
		{"relative/dir", "redis_url"},
		{dir, ""},
		{dir, "."},
		{dir, ".."},
		{dir, "../secret"},
		{dir, "a/b"},
		{dir, `a\b`},
		{dir, "bad\nname"},
	} {
		if got, ok := resolveCredentialPath(tc.dir, tc.name); ok || got != "" {
			t.Errorf("resolveCredentialPath(%q, %q) = (%q, %v), want (\"\", false)", tc.dir, tc.name, got, ok)
		}
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	if got, ok := CredentialPath("db_url"); !ok || got != filepath.Join(dir, "db_url") {
		t.Fatalf("CredentialPath = (%q, %v)", got, ok)
	}
}

func TestReadCredential(t *testing.T) {
	t.Run("unavailable_unset_or_relative", func(t *testing.T) {
		t.Setenv("CREDENTIALS_DIRECTORY", "")
		if _, err := ReadCredential("token", 1024); !errors.Is(err, ErrCredentialsUnavailable) {
			t.Fatalf("unset err = %v, want ErrCredentialsUnavailable", err)
		}
		t.Setenv("CREDENTIALS_DIRECTORY", "relative/path")
		if _, err := ReadCredential("token", 1024); !errors.Is(err, ErrCredentialsUnavailable) {
			t.Fatalf("relative err = %v, want ErrCredentialsUnavailable", err)
		}
	})

	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", dir)

	t.Run("valid_modes_preserve_raw_bytes", func(t *testing.T) {
		want := []byte("  secret-token-value\n")
		for _, tc := range []struct {
			name string
			mode os.FileMode
		}{
			{"mode_0400", 0o400},
			{"mode_0440", 0o440},
		} {
			t.Run(tc.name, func(t *testing.T) {
				writeCredentialFixture(t, dir, tc.name, want, tc.mode)
				got, err := ReadCredential(tc.name, 0)
				if err != nil {
					t.Fatalf("ReadCredential(%q) error = %v", tc.name, err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("ReadCredential(%q) = %q, want %q", tc.name, got, want)
				}
			})
		}
	})

	t.Run("invalid_names_rejected", func(t *testing.T) {
		for _, name := range []string{"", ".", "..", "../escape", "a/b", `a\b`, "bad\nname"} {
			if _, err := ReadCredential(name, 1024); err == nil || errors.Is(err, ErrCredentialsUnavailable) {
				t.Errorf("ReadCredential(%q) err = %v, want invalid name error", name, err)
			}
		}
	})

	t.Run("oversized_rejected", func(t *testing.T) {
		writeCredentialFixture(t, dir, "big", bytes.Repeat([]byte("a"), 32), 0400)
		if _, err := ReadCredential("big", 16); err == nil {
			t.Fatal("expected oversized credential to fail")
		}
	})

	t.Run("symlink_rejected", func(t *testing.T) {
		target := writeCredentialFixture(t, dir, "real_secret", []byte("secret"), 0400)
		link := filepath.Join(dir, "sym_secret")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		if _, err := ReadCredential("sym_secret", 1024); err == nil {
			t.Fatal("expected symlink credential to be rejected")
		}
	})

	t.Run("unsafe_permissions_rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix mode bits")
		}
		for _, tc := range []struct {
			name string
			mode os.FileMode
		}{
			{"world_readable", 0o644},
			{"world_writable", 0o666},
			{"group_writable", 0o660},
		} {
			writeCredentialFixture(t, dir, tc.name, []byte("secret"), tc.mode)
			if _, err := ReadCredential(tc.name, 1024); err == nil {
				t.Errorf("ReadCredential(%q, mode=%#o) succeeded, want error", tc.name, tc.mode)
			}
		}
	})
}
