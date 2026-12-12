package storetest

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TempDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if runtime.GOOS == "windows" {
		t.Cleanup(func() {
			// SQLite's sidecar files can still be pending deletion when Stop returns.
			deadline := time.Now().Add(2 * time.Second)
			for {
				err := os.RemoveAll(dir)
				if err == nil {
					return
				}
				if time.Now().After(deadline) {
					t.Errorf("remove SQLite test data: %v", err)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
	return dir
}
