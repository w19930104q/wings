package filesystem

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"emperror.dev/errors"
)

const rollbackJournalDir = ".restore-journal"
const rollbackLogName = "journal"
const rollbackFilesDir = "files"

// RollbackJournal is a persistent, on-disk journal that enables atomic
// (all-or-nothing) backup restoration. Before any file, directory, or
// symlink is written during restore the original state is recorded here.
// If the restore fails the journal is replayed in reverse to return the
// filesystem to its pre-restore state. If the restore succeeds the journal
// is simply discarded.
//
// The journal lives at <server_root>/.restore-journal/ and is made up of:
//
//   - journal        line-based log of every action
//   - files/         original files moved out of the way
//
// Because the journal is on disk it survives crashes and can be recovered
// the next time the server is initialized (see server/manager.go).
type RollbackJournal struct {
	fs   *Filesystem
	root string // absolute path to the journal directory

	mu      sync.Mutex
	logFile *os.File
	wr      *bufio.Writer

	// totalOverhead tracks the sum of oldSizes of moved files so the
	// quota can be adjusted correctly on commit or rollback.
	totalOverhead int64
}

// NewRollbackJournal creates a fresh rollback journal rooted inside the
// server's data directory. An error is returned if a journal already
// exists (left over from a previous crash), in which case the caller
// should roll it back first.
func NewRollbackJournal(fsys *Filesystem) (*RollbackJournal, error) {
	root := filepath.Join(fsys.Path(), rollbackJournalDir)
	if _, err := os.Stat(root); err == nil {
		return nil, fmt.Errorf("filesystem: rollback journal already exists at %s — run recovery first", root)
	}
	if err := os.MkdirAll(filepath.Join(root, rollbackFilesDir), 0o700); err != nil {
		return nil, errors.Wrap(err, "filesystem: cannot create rollback journal")
	}

	logPath := filepath.Join(root, rollbackLogName)
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, errors.Wrap(err, "filesystem: cannot open rollback journal log")
	}
	if _, err := f.WriteString("V 1\n"); err != nil {
		f.Close()
		return nil, errors.Wrap(err, "filesystem: cannot write rollback journal header")
	}

	return &RollbackJournal{
		fs:      fsys,
		root:    root,
		logFile: f,
		wr:      bufio.NewWriter(f),
	}, nil
}

// RecoverRollbackJournal opens an existing journal (left by a crash or
// failed restore) so it can be rolled back. Returns nil if no journal
// exists.
func RecoverRollbackJournal(fsys *Filesystem) (*RollbackJournal, error) {
	root := filepath.Join(fsys.Path(), rollbackJournalDir)
	if _, err := os.Stat(root); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errors.Wrap(err, "filesystem: cannot stat rollback journal")
	}
	logPath := filepath.Join(root, rollbackLogName)
	if _, err := os.Stat(logPath); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errors.Wrap(err, "filesystem: cannot stat rollback journal log")
	}
	return &RollbackJournal{
		fs:   fsys,
		root: root,
	}, nil
}

// RollbackJournalExists returns true when a rollback journal directory is
// present on disk.
func RollbackJournalExists(fsys *Filesystem) bool {
	_, err := os.Stat(filepath.Join(fsys.Path(), rollbackJournalDir))
	return err == nil
}

// BeforeWrite must be called immediately before a regular file is written
// during restore. If the target path already exists the existing file is
// moved into the journal (preserving its metadata) so it can be restored
// on rollback. If the path does not exist a "create" entry is logged.
//
// newSize is the expected size of the file about to be written; it is
// recorded so the quota can be unwound correctly.
func (j *RollbackJournal) BeforeWrite(relPath string, newMode fs.FileMode, newSize int64) error {
	j.mu.Lock()
	defer j.mu.Unlock()

	absPath := filepath.Join(j.fs.Path(), relPath)
	info, err := os.Lstat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return j.log("C %s %d\n", relPath, newSize)
		}
		return errors.Wrap(err, "filesystem: rollback lstat before write")
	}

	backupName := filepath.Join(rollbackFilesDir, relPath)
	backupAbs := filepath.Join(j.root, backupName)
	if err := os.MkdirAll(filepath.Dir(backupAbs), 0o700); err != nil {
		return errors.Wrap(err, "filesystem: rollback mkdir for backup")
	}
	if err := os.Rename(absPath, backupAbs); err != nil {
		return errors.Wrap(err, "filesystem: rollback rename to journal")
	}

	oldSize := info.Size()
	oldMode := info.Mode()
	oldMtime := info.ModTime().UnixNano()

	j.totalOverhead += oldSize

	return j.log("M %s %s %d %d %d %d\n",
		relPath, backupName, oldSize, int64(oldMode), oldMtime, newSize)
}

// BeforeDir must be called immediately before a directory is created during
// restore. If the directory already exists nothing is logged.
func (j *RollbackJournal) BeforeDir(relPath string) error {
	j.mu.Lock()
	defer j.mu.Unlock()

	absPath := filepath.Join(j.fs.Path(), relPath)
	if _, err := os.Lstat(absPath); err == nil {
		return nil
	}
	return j.log("D %s\n", relPath)
}

// BeforeSymlink must be called immediately before a symlink is created. If
// something already exists at the path it is moved into the journal.
func (j *RollbackJournal) BeforeSymlink(relPath string) error {
	j.mu.Lock()
	defer j.mu.Unlock()

	absPath := filepath.Join(j.fs.Path(), relPath)
	info, err := os.Lstat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return j.log("S %s\n", relPath)
		}
		return errors.Wrap(err, "filesystem: rollback lstat before symlink")
	}

	backupName := filepath.Join(rollbackFilesDir, relPath)
	backupAbs := filepath.Join(j.root, backupName)
	if err := os.MkdirAll(filepath.Dir(backupAbs), 0o700); err != nil {
		return errors.Wrap(err, "filesystem: rollback mkdir for backup")
	}
	if err := os.Rename(absPath, backupAbs); err != nil {
		return errors.Wrap(err, "filesystem: rollback rename to journal")
	}

	oldSize := info.Size()
	oldMode := info.Mode()
	oldMtime := info.ModTime().UnixNano()

	j.totalOverhead += oldSize

	return j.log("M %s %s %d %d %d 0\n",
		relPath, backupName, oldSize, int64(oldMode), oldMtime)
}

// Commit removes the journal entirely. Call this after a successful restore.
func (j *RollbackJournal) Commit() error {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.logFile != nil {
		j.wr.Flush()
		j.logFile.Close()
		j.logFile = nil
	}

	// Adjust quota: the old files we moved to the journal are being
	// discarded, so subtract their sizes from the tracked usage.
	if j.totalOverhead > 0 {
		j.fs.unixFS.Add(-j.totalOverhead)
	}

	return os.RemoveAll(j.root)
}

// Rollback replays the journal in reverse to restore the filesystem to its
// pre-restore state. After a successful rollback the journal is deleted.
func (j *RollbackJournal) Rollback() error {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.logFile != nil {
		j.wr.Flush()
		j.logFile.Close()
		j.logFile = nil
	}

	entries, err := j.readEntries()
	if err != nil {
		return err
	}

	var rollbackErr error
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		switch e.action {
		case "M":
			rollbackErr = j.rollbackMove(e)
		case "C":
			rollbackErr = j.rollbackCreate(e)
		case "D":
			rollbackErr = j.rollbackDir(e)
		case "S":
			rollbackErr = j.rollbackSymlink(e)
		}
		if rollbackErr != nil {
			break
		}
	}

	_ = os.RemoveAll(j.root)

	return rollbackErr
}

type journalEntry struct {
	action   string
	path     string
	backup   string
	oldSize  int64
	oldMode  int64
	oldMtime int64
	newSize  int64
}

func (j *RollbackJournal) readEntries() ([]journalEntry, error) {
	logPath := filepath.Join(j.root, rollbackLogName)
	f, err := os.Open(logPath)
	if err != nil {
		return nil, errors.Wrap(err, "filesystem: cannot open rollback journal for reading")
	}
	defer f.Close()

	var entries []journalEntry
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || line == "V 1" {
			continue
		}
		e, err := parseJournalLine(line)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	if err := scanner.Err(); err != nil {
		return nil, errors.Wrap(err, "filesystem: error reading rollback journal")
	}
	return entries, nil
}

func parseJournalLine(line string) (journalEntry, error) {
	parts := strings.SplitN(line, " ", 8)
	if len(parts) < 2 {
		return journalEntry{}, fmt.Errorf("filesystem: malformed rollback journal line: %s", line)
	}
	e := journalEntry{action: parts[0], path: parts[1]}

	switch e.action {
	case "M":
		if len(parts) != 8 {
			return journalEntry{}, fmt.Errorf("filesystem: malformed M entry: %s", line)
		}
		e.backup = parts[2]
		e.oldSize, _ = strconv.ParseInt(parts[3], 10, 64)
		e.oldMode, _ = strconv.ParseInt(parts[4], 10, 64)
		e.oldMtime, _ = strconv.ParseInt(parts[5], 10, 64)
		e.newSize, _ = strconv.ParseInt(parts[6], 10, 64)
	case "C":
		if len(parts) < 3 {
			return journalEntry{}, fmt.Errorf("filesystem: malformed C entry: %s", line)
		}
		e.newSize, _ = strconv.ParseInt(parts[2], 10, 64)
	case "D", "S":
	default:
		return journalEntry{}, fmt.Errorf("filesystem: unknown rollback action: %s", e.action)
	}
	return e, nil
}

func (j *RollbackJournal) rollbackMove(e journalEntry) error {
	absPath := filepath.Join(j.fs.Path(), e.path)
	backupAbs := filepath.Join(j.root, e.backup)

	_ = os.Remove(absPath)

	if err := os.Rename(backupAbs, absPath); err != nil {
		return errors.Wrap(err, "filesystem: rollback restore file")
	}

	_ = os.Chtimes(absPath, timeFromNano(e.oldMtime), timeFromNano(e.oldMtime))

	j.fs.unixFS.Add(-e.newSize)

	j.cleanupBackupParents(e.backup)

	return nil
}

func (j *RollbackJournal) rollbackCreate(e journalEntry) error {
	absPath := filepath.Join(j.fs.Path(), e.path)
	if err := os.Remove(absPath); err != nil && !os.IsNotExist(err) {
		return errors.Wrap(err, "filesystem: rollback remove created file")
	}
	j.fs.unixFS.Add(-e.newSize)
	return nil
}

func (j *RollbackJournal) rollbackDir(e journalEntry) error {
	absPath := filepath.Join(j.fs.Path(), e.path)
	if err := os.Remove(absPath); err != nil && !os.IsNotExist(err) {
		return errors.Wrap(err, "filesystem: rollback remove created dir")
	}
	return nil
}

func (j *RollbackJournal) rollbackSymlink(e journalEntry) error {
	absPath := filepath.Join(j.fs.Path(), e.path)
	if err := os.Remove(absPath); err != nil && !os.IsNotExist(err) {
		return errors.Wrap(err, "filesystem: rollback remove created symlink")
	}
	return nil
}

func (j *RollbackJournal) cleanupBackupParents(backupRel string) {
	dir := filepath.Dir(filepath.Join(j.root, backupRel))
	for dir != j.root && dir != filepath.Join(j.root, rollbackFilesDir) {
		if err := os.Remove(dir); err != nil {
			break
		}
		dir = filepath.Dir(dir)
	}
}

func (j *RollbackJournal) log(format string, args ...interface{}) error {
	_, err := fmt.Fprintf(j.wr, format, args...)
	return err
}

func timeFromNano(n int64) time.Time {
	return time.Unix(0, n)
}
