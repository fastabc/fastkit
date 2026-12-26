// Package file provides a durable single-node objstore backend combining an
// atomic binary checkpoint snapshot (snapshot.fks) with an append-only CRC32C
// fastkit/wal delta log, plus non-locking OpenReadOnly and HasState inspection.
//
// Each write persists only its O(mutation) delta frame to the WAL, avoiding
// full-snapshot rewrite amplification; compaction rewrites snapshot.fks
// atomically and reclaims covered WAL segments when configured thresholds are
// reached or on graceful Close.
package file
