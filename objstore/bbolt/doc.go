// Package bbolt implements fastkit/objstore on an embedded, single-file bbolt
// B+Tree database anchored inside a private 0700 directory.
//
// Compared to objstore/file (which keeps all live objects in memory and writes
// full checkpoints), objstore/bbolt serves objects directly from mmap-backed
// B+Tree pages with copy-on-write crash safety and a separate metadata bucket
// for zero-payload ListMeta and KeysOnly queries.
//
// This module is an independent optional adapter so the root fastkit module
// retains zero external dependencies and objstore/etcd remains free of bbolt.
package bbolt
