//go:build !unix

package geo

func statFileStamp(path string) (fileStamp, error) {
	f, info, err := openRegularFile(path)
	if err != nil {
		return fileStamp{}, err
	}
	_ = f.Close()
	return fileStamp{info: info}, nil
}
