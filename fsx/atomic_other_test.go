//go:build !unix

package fsx

import "errors"

var wantSyncDirErr = errors.ErrUnsupported
