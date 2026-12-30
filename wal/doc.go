// Package wal provides a crash-safe, exclusive-locked, rolling CRC32C
// write-ahead log with automatic leader-follower Group Commit.
//
// Each segment file (<016x-firstSeq>.wal) starts with a 16-byte header
// ("FKWL" magic, format version 1, flags, reserved, CRC32C) followed by
// sequential 24-byte-header framed records (payload length, flags, reserved,
// batch count, monotonic sequence, CRC32C over header+payload, payload).
//
// Recovery truncates only incomplete trailing writes (fewer bytes than the
// declared frame length at EOF of the active tail segment). Header corruption,
// checksum mismatches on complete frames, sequence regressions, or non-tail
// truncations fail closed with ErrCorrupt. BatchCount is record metadata, not
// a cross-frame transaction marker: a crash may leave a complete prefix of a
// multi-record AppendBatch. Use a single bounded record for a logical atomic unit.
package wal
