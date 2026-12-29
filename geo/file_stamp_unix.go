//go:build unix

package geo

import "os"

func statFileStamp(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	return fileStamp{info: info}, err
}
