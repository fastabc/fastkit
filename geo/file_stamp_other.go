//go:build !unix

package geo

import "os"

type fileStamp struct {
	modTimeUnixNano int64
	size            int64
}

func statFileStamp(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{
		modTimeUnixNano: info.ModTime().UnixNano(),
		size:            info.Size(),
	}, nil
}
