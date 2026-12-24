// Package spa is the single canonical Go static/SPA transport host for the
// fast* ecosystem: .gz-only precompressed asset serving with transparent
// streaming gunzip fallback, bounded streaming asset indexing and gzip verification, SHA-256 ETags, immutable asset
// caching, strict /api and static-extension 404 isolation, SharedFS overlay,
// generic HTML IndexRewriter hooks, dynamic module bundle hosting, and
// loopback-only development proxying.
//
// Product-specific shell contracts (such as fastui/go/shell) wrap this package
// without reimplementing HTTP static transport.
package spa
