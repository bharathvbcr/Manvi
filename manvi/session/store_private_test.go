//go:build unix

package session

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestSQLiteStoreIsPrivateToItsOwner pins the modes of what a new store puts on
// disk. The database holds the transcripts of every session, so a directory at
// 0755 or a database at the 0644 the SQLite driver creates it with, under the
// usual 022 umask, leaves them readable by every other user of the machine.
func TestSQLiteStoreIsPrivateToItsOwner(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	dir := filepath.Join(t.TempDir(), "sessions")
	store := newTestStore(t, dir)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	log := NewLog()
	if _, err := log.Append(UserMessage, MessageData{Message: user("hello")}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(newID(t), log); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", sqliteDBName, sqliteDBName + "-wal", sqliteDBName + "-shm"} {
		p := filepath.Join(dir, name)
		info, err := os.Stat(p)
		if err != nil {
			if name != "" && os.IsNotExist(err) {
				continue
			}
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is mode %o; group and other must have no access", p, info.Mode().Perm())
		}
	}
}
