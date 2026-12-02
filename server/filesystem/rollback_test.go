package filesystem

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
)

func newRollbackTestFS(t *testing.T) *Filesystem {
	t.Helper()

	cfg := &config.Configuration{
		AuthenticationToken: "abc",
		System: config.SystemConfiguration{
			DiskCheckInterval: 150,
		},
	}
	config.Set(cfg)

	root := t.TempDir()
	fs, err := New(root, 0, nil)
	require.NoError(t, err)
	fs.isTest = true
	return fs
}

// A fresh journal can be created, committed, and rolled back.
func TestRollbackJournalCreateCommit(t *testing.T) {
	fs := newRollbackTestFS(t)
	j, err := NewRollbackJournal(fs)
	require.NoError(t, err)
	require.NotNil(t, j)

	require.NoError(t, j.Commit())
	_, err = os.Stat(filepath.Join(fs.Path(), rollbackJournalDir))
	assert.True(t, os.IsNotExist(err))
}

// Rolling back an empty journal is a no-op that cleans up.
func TestRollbackJournalEmptyRollback(t *testing.T) {
	fs := newRollbackTestFS(t)
	j, err := NewRollbackJournal(fs)
	require.NoError(t, err)

	require.NoError(t, j.Rollback())
	_, err = os.Stat(filepath.Join(fs.Path(), rollbackJournalDir))
	assert.True(t, os.IsNotExist(err))
}

// A file that existed before restore is moved to the journal and restored
// on rollback with its original content, size, and modification time.
func TestRollbackJournalBeforeWriteExistingFile(t *testing.T) {
	fs := newRollbackTestFS(t)
	root := fs.Path()

	// Create an original file with known size and timestamp.
	filePath := filepath.Join(root, "data.txt")
	origContent := []byte("original content here")
	origTime := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)
	require.NoError(t, os.WriteFile(filePath, origContent, 0o644))
	require.NoError(t, os.Chtimes(filePath, origTime, origTime))

	// Record original disk usage.
	origUsage := fs.unixFS.Usage()

	j, err := NewRollbackJournal(fs)
	require.NoError(t, err)

	// Simulate BeforeWrite for a file that will be overwritten.
	newSize := int64(5)
	require.NoError(t, j.BeforeWrite("data.txt", 0o644, newSize))

	// The original file should now be in the journal, not at the path.
	_, err = os.Stat(filePath)
	assert.True(t, os.IsNotExist(err), "original file should be moved to journal")

	// Simulate writing the new file (as the restore would do).
	require.NoError(t, os.WriteFile(filePath, []byte("new__"), 0o644))

	// Rollback should restore the original.
	require.NoError(t, j.Rollback())

	// Verify original file is back.
	data, err := os.ReadFile(filePath)
	require.NoError(t, err)
	assert.Equal(t, origContent, data, "original content should be restored")

	info, err := os.Stat(filePath)
	require.NoError(t, err)
	assert.Equal(t, int64(len(origContent)), info.Size(), "original size should be restored")
	assert.Equal(t, origTime, info.ModTime(), "original mtime should be restored")

	// Disk usage should be back to original.
	assert.Equal(t, origUsage, fs.unixFS.Usage())

	// Journal directory should be gone.
	_, err = os.Stat(filepath.Join(root, rollbackJournalDir))
	assert.True(t, os.IsNotExist(err))
}

// A file that did not exist before restore is removed on rollback.
func TestRollbackJournalBeforeWriteNewFile(t *testing.T) {
	fs := newRollbackTestFS(t)
	root := fs.Path()
	origUsage := fs.unixFS.Usage()

	j, err := NewRollbackJournal(fs)
	require.NoError(t, err)

	// Simulate BeforeWrite for a brand-new file.
	require.NoError(t, j.BeforeWrite("newfile.txt", 0o644, 10))

	// Simulate writing the file.
	filePath := filepath.Join(root, "newfile.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("newcontent"), 0o644))

	// Rollback should delete it.
	require.NoError(t, j.Rollback())

	_, err = os.Stat(filePath)
	assert.True(t, os.IsNotExist(err))

	assert.Equal(t, origUsage, fs.unixFS.Usage())
}

// A directory created during restore is removed on rollback.
func TestRollbackJournalBeforeDir(t *testing.T) {
	fs := newRollbackTestFS(t)
	root := fs.Path()

	j, err := NewRollbackJournal(fs)
	require.NoError(t, err)

	require.NoError(t, j.BeforeDir("mydir"))
	require.NoError(t, os.Mkdir(filepath.Join(root, "mydir"), 0o755))

	require.NoError(t, j.Rollback())

	_, err = os.Stat(filepath.Join(root, "mydir"))
	assert.True(t, os.IsNotExist(err))
}

// A directory that already exists is not recorded or removed.
func TestRollbackJournalBeforeDirExisting(t *testing.T) {
	fs := newRollbackTestFS(t)
	root := fs.Path()
	require.NoError(t, os.Mkdir(filepath.Join(root, "existing"), 0o755))

	j, err := NewRollbackJournal(fs)
	require.NoError(t, err)

	// Should be a no-op.
	require.NoError(t, j.BeforeDir("existing"))

	require.NoError(t, j.Rollback())

	// The pre-existing directory should remain.
	_, err = os.Stat(filepath.Join(root, "existing"))
	assert.NoError(t, err)
}

// A symlink created during restore is removed on rollback.
func TestRollbackJournalBeforeSymlink(t *testing.T) {
	fs := newRollbackTestFS(t)
	root := fs.Path()

	require.NoError(t, os.WriteFile(filepath.Join(root, "target.txt"), []byte("target"), 0o644))

	j, err := NewRollbackJournal(fs)
	require.NoError(t, err)

	require.NoError(t, j.BeforeSymlink("link.txt"))
	require.NoError(t, os.Symlink(filepath.Join(root, "target.txt"), filepath.Join(root, "link.txt")))

	require.NoError(t, j.Rollback())

	_, err = os.Lstat(filepath.Join(root, "link.txt"))
	assert.True(t, os.IsNotExist(err))

	// Target should be unaffected.
	_, err = os.Stat(filepath.Join(root, "target.txt"))
	assert.NoError(t, err)
}

// A symlink that replaced an existing file is restored on rollback.
func TestRollbackJournalBeforeSymlinkReplacesFile(t *testing.T) {
	fs := newRollbackTestFS(t)
	root := fs.Path()

	origContent := []byte("i was a file")
	origPath := filepath.Join(root, "entry")
	require.NoError(t, os.WriteFile(origPath, origContent, 0o644))

	j, err := NewRollbackJournal(fs)
	require.NoError(t, err)

	require.NoError(t, j.BeforeSymlink("entry"))
	require.NoError(t, os.Symlink("/somewhere/else", origPath))

	require.NoError(t, j.Rollback())

	data, err := os.ReadFile(origPath)
	require.NoError(t, err)
	assert.Equal(t, origContent, data)
}

// Commit cleans up the journal and adjusts quota correctly.
func TestRollbackJournalCommitAdjustsQuota(t *testing.T) {
	fs := newRollbackTestFS(t)
	root := fs.Path()

	origContent := []byte("original file content here")
	require.NoError(t, os.WriteFile(filepath.Join(root, "keep.txt"), origContent, 0o644))
	origUsage := fs.unixFS.Usage()

	j, err := NewRollbackJournal(fs)
	require.NoError(t, err)

	// Move the original out of the way.
	require.NoError(t, j.BeforeWrite("keep.txt", 0o644, 5))

	// Write the new file.
	require.NoError(t, os.WriteFile(filepath.Join(root, "keep.txt"), []byte("new__"), 0o644))

	// Commit should delete the backed-up original and adjust quota.
	require.NoError(t, j.Commit())

	// The new file should remain.
	data, err := os.ReadFile(filepath.Join(root, "keep.txt"))
	require.NoError(t, err)
	assert.Equal(t, "new__", string(data))

	// Journal should be gone.
	_, err = os.Stat(filepath.Join(root, rollbackJournalDir))
	assert.True(t, os.IsNotExist(err))

	// Quota should reflect only the new file (origSize was subtracted).
	assert.Equal(t, origUsage-int64(len(origContent))+5, fs.unixFS.Usage())
}

// The journal survives being closed and re-opened (crash simulation).
func TestRollbackJournalSurvivesReopen(t *testing.T) {
	fs := newRollbackTestFS(t)
	root := fs.Path()

	origContent := []byte("survive crash test content")
	origTime := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, os.WriteFile(filepath.Join(root, "data.bin"), origContent, 0o644))
	require.NoError(t, os.Chtimes(filepath.Join(root, "data.bin"), origTime, origTime))

	j, err := NewRollbackJournal(fs)
	require.NoError(t, err)

	require.NoError(t, j.BeforeWrite("data.bin", 0o644, 3))
	require.NoError(t, os.WriteFile(filepath.Join(root, "data.bin"), []byte("BAD"), 0o644))

	// Simulate a crash: close the journal without committing or rolling back.
	// The journal directory remains on disk.
	j.mu.Lock()
	if j.logFile != nil {
		j.wr.Flush()
		j.logFile.Close()
	}
	j.mu.Unlock()

	// Recover and roll back.
	recovered, err := RecoverRollbackJournal(fs)
	require.NoError(t, err)
	require.NotNil(t, recovered)

	require.NoError(t, recovered.Rollback())

	data, err := os.ReadFile(filepath.Join(root, "data.bin"))
	require.NoError(t, err)
	assert.Equal(t, origContent, data)

	info, err := os.Stat(filepath.Join(root, "data.bin"))
	require.NoError(t, err)
	assert.Equal(t, origTime, info.ModTime())

	_, err = os.Stat(filepath.Join(root, rollbackJournalDir))
	assert.True(t, os.IsNotExist(err))
}

// RollbackJournalExists reports false when no journal is present.
func TestRollbackJournalExistsNegative(t *testing.T) {
	fs := newRollbackTestFS(t)
	assert.False(t, RollbackJournalExists(fs))
}

// RollbackJournalExists reports true when a journal directory is present.
func TestRollbackJournalExistsPositive(t *testing.T) {
	fs := newRollbackTestFS(t)
	require.NoError(t, os.MkdirAll(filepath.Join(fs.Path(), rollbackJournalDir, rollbackFilesDir), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(fs.Path(), rollbackJournalDir, rollbackLogName), []byte("V 1\n"), 0o600))
	assert.True(t, RollbackJournalExists(fs))
}
