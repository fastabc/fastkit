package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fastabc/fastkit/fsx"
)

// DefaultMaxCredentialBytes bounds ReadCredential when maxBytes <= 0.
const DefaultMaxCredentialBytes = 1 << 20

// ErrCredentialsUnavailable reports that CREDENTIALS_DIRECTORY is not
// configured as an absolute directory in the current process environment.
var ErrCredentialsUnavailable = errors.New("daemon: CREDENTIALS_DIRECTORY is not configured")

// ErrEmptyCredential reports that a credential file contained only whitespace.
var ErrEmptyCredential = errors.New("daemon: empty credential")

// ReadCredentialOrEnv loads a secret from a systemd LoadCredential file (when
// credName is non-empty, trimming whitespace and clearing the temporary buffer)
// or falls back to the environment variable named by envName.
// Empty credential files fail closed with ErrEmptyCredential.
func ReadCredentialOrEnv(credName, envName string, maxBytes int64) (string, error) {
	if name := strings.TrimSpace(credName); name != "" {
		raw, err := ReadCredential(name, maxBytes)
		if err != nil {
			return "", err
		}
		val := strings.TrimSpace(string(raw))
		clear(raw)
		if val == "" {
			return "", fmt.Errorf("%w %q", ErrEmptyCredential, name)
		}
		return val, nil
	}
	if env := strings.TrimSpace(envName); env != "" {
		return os.Getenv(env), nil
	}
	return "", nil
}

// CredentialPath joins a single credential name to the absolute
// CREDENTIALS_DIRECTORY on any platform. It does not check file existence,
// permissions or symlinks. The caller is responsible for opening the file.
func CredentialPath(name string) (string, bool) {
	return resolveCredentialPath(os.Getenv("CREDENTIALS_DIRECTORY"), name)
}

// ReadCredential resolves name under CREDENTIALS_DIRECTORY and reads it through
// fastkit/fsx protected-file checks (rejecting symlinks, FIFOs, unsafe modes,
// untrusted owners, and oversized payloads).
func ReadCredential(name string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxCredentialBytes
	}
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if _, ok := resolveCredentialPath(dir, "probe"); !ok {
		return nil, ErrCredentialsUnavailable
	}
	p, ok := resolveCredentialPath(dir, name)
	if !ok {
		return nil, fmt.Errorf("daemon: invalid credential name %q", name)
	}
	data, err := fsx.ReadProtectedFile(p, fsx.ReadPolicy{
		MaxBytes:    maxBytes,
		Permissions: fsx.GroupReadable,
		Owner:       fsx.OwnerCurrentUserOrRoot,
	})
	if err != nil {
		return nil, fmt.Errorf("daemon: read credential %q: %w", name, err)
	}
	return data, nil
}

func resolveCredentialPath(dir, name string) (string, bool) {
	trimmedDir := strings.TrimSpace(dir)
	if trimmedDir == "" || !filepath.IsAbs(trimmedDir) {
		return "", false
	}
	if name == "." || !filepath.IsLocal(name) {
		return "", false
	}
	for i := range len(name) {
		ch := name[i]
		if ch < 0x20 || ch == 0x7f || ch == '/' || ch == '\\' {
			return "", false
		}
	}
	return filepath.Join(filepath.Clean(trimmedDir), name), true
}
