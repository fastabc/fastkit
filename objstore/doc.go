// Package objstore defines a domain-neutral, versioned, atomic object and lease
// storage contract shared across single-node (memory, file/WAL) and distributed
// (etcd) backends, along with optional zero-decryption metadata listing,
// leader-fenced transactions, and transparent AES-256-GCM encryption wrappers.
package objstore
