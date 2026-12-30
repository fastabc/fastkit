// Package file provides a durable single-node objstore backend combining an
// atomic binary checkpoint snapshot (snapshot.fks) with an append-only CRC32C
// fastkit/wal delta log, plus non-locking OpenReadOnly and HasState inspection.
//
// Each write persists only its O(mutation) delta frame to the WAL, avoiding
// full-snapshot rewrite amplification; compaction rewrites snapshot.fks
// atomically and reclaims covered WAL segments when configured thresholds are
// reached or on graceful Close.
//
// The private directory chain is synced before WAL recovery or writes; the
// enclosing pre-existing non-private ancestor must already be durable.
// Persistent object lease IDs are reserved in blocks. Unused IDs are skipped
// on reopen; an unbound lease itself remains ephemeral. Upgrading old FKS1
// data preserves all live IDs. Older files do not record already retired IDs:
// quiesce old clients and invalidate their outstanding requests before upgrade,
// restore or downgrade. Never alternate writers of different versions on the
// same live store. Restore the entire matching snapshot + WAL backup together.
package file
