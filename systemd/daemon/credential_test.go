package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReadCredentialOrEnv(t *testing.T) {
	t.Run("both_empty", func(t *testing.T) {
		got, err := ReadCredentialOrEnv("  ", " ", 1024)
		if err != nil || got != "" {
			t.Fatalf("got (%q, %v), want (\"\", nil)", got, err)
		}
	})

	t.Run("env_fallback", func(t *testing.T) {
		t.Setenv("FASTKIT_TEST_CRED_ENV", "from-env")
		got, err := ReadCredentialOrEnv("", "FASTKIT_TEST_CRED_ENV", 1024)
		if err != nil || got != "from-env" {
			t.Fatalf("got (%q, %v), want (\"from-env\", nil)", got, err)
		}
	})

	t.Run("unset_dir_fails_closed", func(t *testing.T) {
		t.Setenv("CREDENTIALS_DIRECTORY", "")
		if _, err := ReadCredentialOrEnv("secret_tok", "FASTKIT_TEST_CRED_ENV", 1024); !errors.Is(err, ErrCredentialsUnavailable) {
			t.Fatalf("err = %v, want ErrCredentialsUnavailable", err)
		}
	})

	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", dir)

	t.Run("trims_credential", func(t *testing.T) {
		p := filepath.Join(dir, "api_tok")
		if err := os.WriteFile(p, []byte("  hello-secret\n"), 0o400); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
		got, err := ReadCredentialOrEnv(" api_tok ", "IGNORED_ENV", 1024)
		if err != nil || got != "hello-secret" {
			t.Fatalf("got (%q, %v), want (\"hello-secret\", nil)", got, err)
		}
	})

	t.Run("empty_credential_fails_closed", func(t *testing.T) {
		p := filepath.Join(dir, "blank_tok")
		if err := os.WriteFile(p, []byte("   \n\t "), 0o400); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
		if _, err := ReadCredentialOrEnv("blank_tok", "", 1024); !errors.Is(err, ErrEmptyCredential) {
			t.Fatalf("err = %v, want ErrEmptyCredential", err)
		}
	})
}
