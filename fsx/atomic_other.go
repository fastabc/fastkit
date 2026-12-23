//go:build !unix

package fsx

import "errors"

func syncDir(string) error {
	return errors.ErrUnsupported
}
