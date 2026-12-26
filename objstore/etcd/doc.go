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
// It lives in an independent optional submodule so the core github.com/fastabc/fastkit
// root module keeps Go 1.25.0 and zero third-party dependencies.
package etcd
