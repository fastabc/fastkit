// Package etcd implements objstore.Store, objstore.MetaLister,
// objstore.TransactionLimiter, and objstore.LeaseStore on top of etcd v3.
//
// Named lease ownership and expiry follow the native etcd lease, not client
// wall clocks. RenewLease refreshes the originally granted native TTL;
// unchanged metadata does not mutate the lease KV. GetLease returns a
// conservative ExpiresAt/UpdatedAt estimate from a fresh native TTL sample
// at whole-second resolution (network latency can increase rounding loss).
// Times are diagnostic, never fencing credentials; use the returned token
// and a backend-native fenced operation to authorize writes.
//
// Open and New own their client. For shared clients, NewBorrowed returns a
// wrapper whose Close affects only its own requests and watches. List and View
// scan bounded pages at one MVCC revision. With a result limit, at most that
// many logical matches are kept (in addition to one page); the full physical
// prefix may still be read. KeysOnly omits values from the network request
// unless the same View shares that prefix with a full-data projection.
//
// It lives in an independent optional submodule so the core github.com/fastabc/fastkit
// root module keeps Go 1.25.0 and zero third-party dependencies.
package etcd
