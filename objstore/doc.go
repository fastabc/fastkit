// Package objstore defines versioned atomic object and lease contracts.
// Memory, file (snapshot and WAL), bbolt and etcd provide storage. The
// encrypted package wraps a Store. The bbolt and etcd drivers are separate
// Go modules. Optional capabilities include metadata listing, resumable
// observation and named leases for leader fencing.
package objstore
