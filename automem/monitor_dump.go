package automem

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func (m *Monitor) maybeWriteHeapProfile(pct int) string {
	m.dumpMu.Lock()
	defer m.dumpMu.Unlock()

	if m.isRAMDir != nil && m.isRAMDir(m.dumpDir) {
		return ""
	}
	now := m.now()
	if !m.lastDumpTime.IsZero() && now.Sub(m.lastDumpTime) < m.dumpCooldown {
		return ""
	}
	if err := os.MkdirAll(m.dumpDir, 0o700); err != nil {
		return ""
	}

	filename := fmt.Sprintf("heap-%s-%dpct.pb.gz", now.UTC().Format("20060102-150405.000"), pct)
	finalPath := filepath.Join(m.dumpDir, filename)

	f, err := os.CreateTemp(m.dumpDir, ".heap-*.pb.gz.tmp")
	if err != nil {
		return ""
	}
	tmpPath := f.Name()
	chmodErr := f.Chmod(0o600)
	var writeErr, syncErr error
	if chmodErr == nil {
		writeErr = m.writeProfile(f)
		if writeErr == nil {
			syncErr = f.Sync()
		}
	}
	closeErr := f.Close()
	if chmodErr != nil || writeErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		return ""
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return ""
	}

	m.lastDumpTime = now
	m.viewMu.Lock()
	m.view.LastHeapDumpPath = finalPath
	m.view.HeapDumpsTotal++
	m.viewMu.Unlock()
	pruneHeapProfiles(m.dumpDir, m.dumpMaxFiles)
	return finalPath
}

func pruneHeapProfiles(dir string, keep int) {
	if keep <= 0 {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, "heap-") && strings.HasSuffix(name, ".pb.gz") {
			names = append(names, name)
		}
	}
	if len(names) <= keep {
		return
	}
	sort.Strings(names)
	for _, old := range names[:len(names)-keep] {
		_ = os.Remove(filepath.Join(dir, old))
	}
}
