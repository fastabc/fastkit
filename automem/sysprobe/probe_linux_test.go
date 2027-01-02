//go:build linux

package sysprobe

import (
	"os"
	"testing"

	"github.com/fastabc/fastkit/automem"
)

func TestLinuxSampleFiles(t *testing.T) {
	t.Run("proc", func(t *testing.T) {
		for _, path := range []string{"/proc/self/statm", "/proc/meminfo"} {
			if _, err := os.Stat(path); err != nil {
				t.Skip(err)
			}
		}
		priv, total := newPlatformOSUsageReader(automem.Quota{})()
		if priv > total || total == 0 {
			t.Fatalf("invalid RSS: %d/%d", priv, total)
		}
		if _, ok := newPlatformHostAvailReader(automem.Quota{})(); !ok {
			t.Fatal("unavailable host sample")
		}
	})
	t.Run("cgroup", func(t *testing.T) {
		q := automem.Quota{Source: automem.SourceCgroupV2, UsageFile: "/sys/fs/cgroup/memory.current", StatFile: "/sys/fs/cgroup/memory.stat"}
		for _, path := range []string{q.UsageFile, q.StatFile} {
			if _, err := os.Stat(path); err != nil {
				t.Skip(err)
			}
		}
		ws, total := newPlatformOSUsageReader(q)()
		if ws > total || total == 0 {
			t.Fatalf("invalid working set: %d/%d", ws, total)
		}
	})
}

func TestHeapDumpRelativePathOnRAM(t *testing.T) {
	if !isRAMBackedDir("/dev/shm") {
		t.Skip("requires a writable tmpfs at /dev/shm")
	}
	dir, err := os.MkdirTemp("/dev/shm", "fastkit-sysprobe-")
	if err != nil {
		t.Skipf("no writable tmpfs fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) })
	t.Chdir(dir)
	for _, path := range []string{".", "future/dump"} {
		if !isRAMBackedDir(path) {
			t.Errorf("missed tmpfs for %q", path)
		}
	}
}
