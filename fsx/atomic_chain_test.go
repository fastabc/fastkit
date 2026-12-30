package fsx

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// StagedFile was comparable in v0.3.7 and must remain a valid map key.
var _ map[StagedFile]struct{}

func TestStagedParentChain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		existing bool
		fail     int
		fileSync bool
	}{
		{"existing", true, 0, true}, {"new", false, 0, true}, {"sync-failure", false, 2, true}, {"without-file-sync", false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			a := filepath.Join(root, "a")
			b := filepath.Join(a, "b")
			target := filepath.Join(b, "state")
			if tc.existing {
				if err := os.MkdirAll(b, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			staged, err := StageFileAtomic(target, []byte("new"), WriteOptions{SyncDir: true, SyncFile: tc.fileSync})
			if err != nil {
				t.Fatal(err)
			}
			defer staged.Discard()
			var calls []string
			boom := errors.New("injected sync failure")
			res, err := staged.commitWithSync(func(d string) error {
				calls = append(calls, d)
				if len(calls) == tc.fail {
					return boom
				}
				return nil
			})
			want := []string{b, a, root}
			if tc.existing {
				want = want[:1]
			}
			if tc.fail != 0 {
				want = want[:tc.fail]
			}
			if !slices.Equal(calls, want) || !res.Renamed || res.Durable != (tc.fileSync && tc.fail == 0) || errors.Is(err, boom) != (tc.fail != 0) || (tc.fail == 0 && err != nil) {
				t.Fatalf("calls=%v res=%+v err=%v", calls, res, err)
			}
			if p, err := os.ReadFile(target); err != nil || string(p) != "new" {
				t.Fatal(string(p), err)
			}
		})
	}
}
