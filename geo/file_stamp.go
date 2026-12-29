package geo

import "os"

// fileStamp captures metadata and file identity observed together. On Windows
// os.Stat returns lazy path-based identity; all retained stamps there must
// originate from File.Stat on an open descriptor.
type fileStamp struct {
	info os.FileInfo
}

func (s fileStamp) matches(other fileStamp) bool {
	return s.info != nil && other.info != nil &&
		s.info.Size() == other.info.Size() &&
		s.info.ModTime().Equal(other.info.ModTime()) &&
		os.SameFile(s.info, other.info)
}
