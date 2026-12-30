package file_test

import (
	"reflect"
	"testing"

	"github.com/fastabc/fastkit/objstore/file"
	"github.com/fastabc/fastkit/objstore/memory"
)

// In addition to required public store/lease/watch capabilities tested by the
// common external conformance suite, v0.3.7 promoted maintenance methods via
// the embedded engine. Do not accidentally remove them when refactoring. The
// signed release's apidiff gate checks compatible *types*, not just names.
func TestPublishedPromotedMaintenanceMethods(t *testing.T) {
	for _, st := range []any{(*file.Store)(nil), (*memory.Store)(nil)} {
		typ := reflect.TypeOf(st)
		for _, name := range []string{"Lock", "Unlock", "ClosedLocked", "Load", "SnapshotLocked", "StageBatch", "CommitBatch", "DroppedWatchEvents"} {
			if _, ok := typ.MethodByName(name); !ok {
				t.Errorf("%v missing %s", typ, name)
			}
		}
	}
}
