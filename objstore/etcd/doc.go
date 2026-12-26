// Package etcd implements objstore.Store, objstore.MetaLister,
// objstore.TransactionLimiter, and objstore.LeaseStore on top of etcd v3.
//
// It lives in an independent optional submodule so the core github.com/fastabc/fastkit
// root module keeps Go 1.25.0 and zero third-party dependencies.
package etcd
