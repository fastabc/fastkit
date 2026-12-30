package daemon

import (
	"os"
	"path/filepath"
	"strings"
)

// CredentialPath joins a single credential name to the absolute
// CREDENTIALS_DIRECTORY on any platform. It does not check file existence,
// permissions or symlinks. The caller is responsible for opening the file.
func CredentialPath(name string) (string, bool) {
	return resolveCredentialPath(os.Getenv("CREDENTIALS_DIRECTORY"), name)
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
