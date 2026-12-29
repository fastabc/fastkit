//go:build unix

package geo

import (
	"os"
	"syscall"
)

type fileStamp struct {
	modTimeUnixNano int64
	size            int64
	dev             uint64
	ino             uint64
}

func statFileStamp(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	st := fileStamp{
		modTimeUnixNano: info.ModTime().UnixNano(),
		size:            info.Size(),
	}
	if raw, ok := info.Sys().(*syscall.Stat_t); ok && raw != nil {
		st.dev = uint64(raw.Dev)
		st.ino = uint64(raw.Ino)
	}
	return st, nil
}
