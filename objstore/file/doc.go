// Package file provides a durable single-node objstore backend combining an
// atomic JSON checkpoint snapshot with an append-only CRC32C fastkit/wal log.
//
// Each write persists only its O(mutation) delta frame to the WAL, avoiding
// full-snapshot rewrite amplification; compaction rewrites snapshot.json
// atomically and resets the WAL when configured thresholds are reached or on
// graceful Close.
package file
