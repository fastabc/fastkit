package automem

import (
	"io"
	"os"
)

// readSample reserves the last byte to distinguish an exact fit from a
// truncated token. A short read alone does not establish end of file.
func readSample(path string, buf []byte) (n int, complete bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	return readSampleFile(f, buf)
}

func readSampleFile(f *os.File, buf []byte) (int, bool) {
	n := 0
	for n < len(buf) {
		count, err := f.Read(buf[n:])
		n += count
		if err == io.EOF && n < len(buf) {
			return n, true
		}
		if err != nil || count == 0 {
			return 0, false
		}
	}
	return len(buf) - 1, false
}
