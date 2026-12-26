package cryptox

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDecodeAndParseKey32Formats(t *testing.T) {
	var want [32]byte
	for i := range want {
		want[i] = byte(i + 1)
	}

	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "raw32", raw: want[:]},
		{name: "hex", raw: []byte("  " + hex.EncodeToString(want[:]) + "\n")},
		{name: "std-b64", raw: []byte(base64.StdEncoding.EncodeToString(want[:]) + "\r\n")},
		{name: "url-b64", raw: []byte(base64.URLEncoding.EncodeToString(want[:]))},
		{name: "raw-url-b64", raw: []byte(base64.RawURLEncoding.EncodeToString(want[:]))},
		{name: "raw-std-b64", raw: []byte(base64.RawStdEncoding.EncodeToString(want[:]))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeKey32(tc.raw)
			if err != nil {
				t.Fatalf("DecodeKey32(%s): %v", tc.name, err)
			}
			if got != want {
				t.Fatalf("DecodeKey32(%s) mismatch", tc.name)
			}
		})
	}

	if got, err := ParseKey32String(" " + hex.EncodeToString(want[:]) + " "); err != nil || got != want {
		t.Fatalf("ParseKey32String(hex) = (%x, %v)", got, err)
	}
	if got, err := ParseKey32String(base64.RawURLEncoding.EncodeToString(want[:])); err != nil || got != want {
		t.Fatalf("ParseKey32String(rawurl) = (%x, %v)", got, err)
	}

	// Reject all-zero keys and malformed lengths without leaking input in errors.
	zeros := make([]byte, 32)
	if _, err := DecodeKey32(zeros); !errors.Is(err, ErrInvalidKeyMaterial) {
		t.Fatalf("DecodeKey32(all-zero raw) = %v, want ErrInvalidKeyMaterial", err)
	}
	if _, err := ParseKey32String(hex.EncodeToString(zeros)); !errors.Is(err, ErrInvalidKeyMaterial) {
		t.Fatalf("ParseKey32String(all-zero hex) = %v, want ErrInvalidKeyMaterial", err)
	}
	badSecret := "super-secret-bad-key-material-value"
	_, err := ParseKey32String(badSecret)
	if !errors.Is(err, ErrInvalidKeyMaterial) {
		t.Fatalf("ParseKey32String(bad) = %v, want ErrInvalidKeyMaterial", err)
	}
	if strings.Contains(err.Error(), badSecret) {
		t.Fatalf("error leaked secret input: %v", err)
	}
	if _, err := DecodeKey32(bytes.Repeat([]byte{'a'}, 31)); !errors.Is(err, ErrInvalidKeyMaterial) {
		t.Fatalf("DecodeKey32(31 bytes) = %v, want ErrInvalidKeyMaterial", err)
	}
}

func TestReadKey32FilePermissionsAndSymlink(t *testing.T) {
	var want [32]byte
	for i := range want {
		want[i] = byte(255 - i)
	}
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "master.key")
	if err := os.WriteFile(keyPath, []byte(base64.StdEncoding.EncodeToString(want[:])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadKey32File(keyPath)
	if err != nil {
		t.Fatalf("ReadKey32File: %v", err)
	}
	if got != want {
		t.Fatalf("ReadKey32File mismatch")
	}

	if runtime.GOOS != "windows" {
		badPermPath := filepath.Join(dir, "loose.key")
		if err := os.WriteFile(badPermPath, want[:], 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadKey32File(badPermPath); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("ReadKey32File(0644) = %v, want ErrPermission", err)
		}
		linkPath := filepath.Join(dir, "link.key")
		if err := os.Symlink(keyPath, linkPath); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadKey32File(linkPath); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("ReadKey32File(symlink) = %v, want ErrPermission", err)
		}
	}
}
