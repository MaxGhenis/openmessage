//go:build unix

package cmd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/maxghenis/openmessage/internal/db"
)

// noFollowDir is a directory held open by descriptor. openTrustedDir reaches
// it from the filesystem root one component at a time with
// openat(O_NOFOLLOW|O_DIRECTORY), so no symlink anywhere on its path was
// followed.
type noFollowDir struct {
	fd   int
	path string
	stat unix.Stat_t
}

func (d *noFollowDir) Close() error {
	if d == nil || d.fd < 0 {
		return nil
	}
	err := unix.Close(d.fd)
	d.fd = -1
	return err
}

// The calls on raw descriptors below retry on EINTR, as the os package does:
// on FUSE and network filesystems a signal can interrupt them even though Go
// installs its signal handlers with SA_RESTART.
func ignoringEINTR(call func() error) error {
	for {
		if err := call(); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func openatIgnoringEINTR(dirfd int, name string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flags, mode)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

func openDirNoFollowAt(dirfd int, name string) (int, error) {
	return openatIgnoringEINTR(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// errCreateBackupPath marks a failure to create a directory or file for the
// backup, as opposed to a refusal of the destination.
var errCreateBackupPath = errors.New("create")

// openTrustedDir opens path, which must be absolute and clean, without
// following any symlink, and checks each directory from the root down with
// checkTrusted before it opens or creates anything inside it. With create, it
// makes each missing component (mode 0700) through its already-checked
// parent, then opens and checks that component the same way, so a
// destination under an untrusted ancestor is refused before anything is
// created below that ancestor. Each directory is opened for reading, so a
// path through a directory the user may search but not list fails closed.
func openTrustedDir(path string, create bool) (*noFollowDir, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, fmt.Errorf("backup directory %s is not an absolute clean path", path)
	}
	euid := uint32(os.Geteuid())
	fd, err := openatIgnoringEINTR(unix.AT_FDCWD, "/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open backup ancestor directory /: %w", err)
	}
	cur := &noFollowDir{fd: fd, path: "/"}
	if err := cur.checkTrusted(euid); err != nil {
		cur.Close()
		return nil, err
	}
	for _, elem := range strings.Split(path, string(filepath.Separator)) {
		if elem == "" {
			continue
		}
		next := filepath.Join(cur.path, elem)
		childFd, err := openDirNoFollowAt(cur.fd, elem)
		if errors.Is(err, unix.ENOENT) && create {
			if mkErr := ignoringEINTR(func() error { return unix.Mkdirat(cur.fd, elem, 0o700) }); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				cur.Close()
				return nil, fmt.Errorf("%w backup parent directory %s: %w", errCreateBackupPath, next, mkErr)
			}
			childFd, err = openDirNoFollowAt(cur.fd, elem)
		}
		cur.Close()
		if err != nil {
			return nil, fmt.Errorf("open backup ancestor directory %s without following symlinks: %w", next, err)
		}
		cur = &noFollowDir{fd: childFd, path: next}
		if err := cur.checkTrusted(euid); err != nil {
			cur.Close()
			return nil, err
		}
	}
	return cur, nil
}

// checkTrusted refuses a directory that another user could change: one that
// is group- or other-writable without the sticky bit, or owned by anyone but
// the current user or root. Even with the sticky bit, a foreign non-root
// owner could rename or replace entries inside it. It reads the mode bits
// and owner only: on macOS an access control list can let another user
// write to a directory whose mode bits say otherwise, and compact does not
// read ACLs.
func (d *noFollowDir) checkTrusted(euid uint32) error {
	if err := ignoringEINTR(func() error { return unix.Fstat(d.fd, &d.stat) }); err != nil {
		return fmt.Errorf("stat backup ancestor directory %s: %w", d.path, err)
	}
	mode := uint32(d.stat.Mode)
	if mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("backup ancestor path %s is not a directory", d.path)
	}
	if mode&0o022 != 0 && mode&unix.S_ISVTX == 0 {
		return fmt.Errorf("backup ancestor directory %s is writable by group or others without sticky bit (mode %04o); choose a private --backup-dir", d.path, mode&0o777)
	}
	if d.stat.Uid != euid && d.stat.Uid != 0 {
		return fmt.Errorf("backup ancestor directory %s is owned by another user (uid %d); choose a private --backup-dir", d.path, d.stat.Uid)
	}
	return nil
}

// backupDestination is the directory compact makes for one backup and the
// empty file it makes in it for VACUUM INTO, both held open by descriptor.
// SQLite reaches the file only by path. Every directory on that path is a
// real directory, not a symlink, that only the current user or root can
// change, so no other user can redirect the path; verify repeats the
// no-follow walk around each SQLite step to confirm that the path still leads
// to these two descriptors.
type backupDestination struct {
	dir      *noFollowDir
	fileFd   int
	fileStat unix.Stat_t
	filePath string
}

var errBackupDirExists = errors.New("backup directory already exists")

// createBackupDestination makes backupDir (mode 0700) inside its checked
// parent, refusing one that already exists, and makes an empty backup file
// (mode 0600) inside it with O_EXCL|O_NOFOLLOW. VACUUM INTO accepts an
// existing empty file and writes into that same inode.
func createBackupDestination(backupDir string) (*backupDestination, error) {
	parent, err := openTrustedDir(filepath.Dir(backupDir), true)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	base := filepath.Base(backupDir)
	if err := ignoringEINTR(func() error { return unix.Mkdirat(parent.fd, base, 0o700) }); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return nil, errBackupDirExists
		}
		return nil, fmt.Errorf("%w backup directory %s: %w", errCreateBackupPath, backupDir, err)
	}
	fd, err := openDirNoFollowAt(parent.fd, base)
	if err != nil {
		return nil, fmt.Errorf("%w backup directory %s: open: %w", errCreateBackupPath, backupDir, err)
	}
	dest := &backupDestination{dir: &noFollowDir{fd: fd, path: backupDir}, fileFd: -1, filePath: filepath.Join(backupDir, legacyDatabaseName)}
	if err := ignoringEINTR(func() error { return unix.Fchmod(fd, 0o700) }); err != nil {
		dest.Close()
		return nil, fmt.Errorf("%w backup directory %s: secure: %w", errCreateBackupPath, backupDir, err)
	}
	if err := dest.dir.checkTrusted(uint32(os.Geteuid())); err != nil {
		dest.Close()
		return nil, err
	}
	fileFd, err := openatIgnoringEINTR(fd, legacyDatabaseName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		dest.Close()
		return nil, fmt.Errorf("%w backup file %s: %w", errCreateBackupPath, dest.filePath, err)
	}
	dest.fileFd = fileFd
	if err := ignoringEINTR(func() error { return unix.Fchmod(fileFd, 0o600) }); err != nil {
		dest.Close()
		return nil, fmt.Errorf("%w backup file %s: secure: %w", errCreateBackupPath, dest.filePath, err)
	}
	if err := ignoringEINTR(func() error { return unix.Fstat(fileFd, &dest.fileStat) }); err != nil {
		dest.Close()
		return nil, fmt.Errorf("%w backup file %s: stat: %w", errCreateBackupPath, dest.filePath, err)
	}
	return dest, nil
}

func (d *backupDestination) Close() error {
	var err error
	if d.fileFd >= 0 {
		err = unix.Close(d.fileFd)
		d.fileFd = -1
	}
	return errors.Join(err, d.dir.Close())
}

// verify walks the backup file's path again without following symlinks and
// checks that it still leads to the directory and file compact created.
func (d *backupDestination) verify() error {
	dir, err := openTrustedDir(d.dir.path, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	if dir.stat.Dev != d.dir.stat.Dev || dir.stat.Ino != d.dir.stat.Ino {
		return fmt.Errorf("%s was replaced during compaction", d.dir.path)
	}
	fd, err := openatIgnoringEINTR(dir.fd, legacyDatabaseName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s without following symlinks: %w", d.filePath, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Fstat(fd, &st) }); err != nil {
		return fmt.Errorf("stat %s: %w", d.filePath, err)
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG || st.Dev != d.fileStat.Dev || st.Ino != d.fileStat.Ino {
		return fmt.Errorf("%s was replaced during compaction", d.filePath)
	}
	return nil
}

// verifyWritten is verify plus a check, through the descriptor compact holds,
// that VACUUM INTO wrote the backup into the file compact created.
func (d *backupDestination) verifyWritten() error {
	if err := d.verify(); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Fstat(d.fileFd, &st) }); err != nil {
		return fmt.Errorf("stat %s: %w", d.filePath, err)
	}
	if st.Size == 0 {
		return fmt.Errorf("VACUUM INTO left %s empty", d.filePath)
	}
	return nil
}

// sqliteHeaderStats reads the page size, page count, freelist count and
// auto-vacuum mode from a database's 100-byte header the way SQLite does when
// the store has no WAL (https://www.sqlite.org/fileformat2.html#the_database_header):
// the page count at offset 28 holds only while the change counter at offset
// 24 matches the version-valid-for number at offset 92; otherwise, as for
// SQLite, it is the file's size in pages.
func sqliteHeaderStats(header []byte, fileSize int64) (db.StorageStats, error) {
	if len(header) < 100 || string(header[:16]) != "SQLite format 3\x00" {
		return db.StorageStats{}, fmt.Errorf("not a SQLite database")
	}
	pageSize := int64(binary.BigEndian.Uint16(header[16:18]))
	if pageSize == 1 {
		pageSize = 65536
	}
	if pageSize < 512 || pageSize > 65536 || pageSize&(pageSize-1) != 0 {
		return db.StorageStats{}, fmt.Errorf("database header has invalid page size %d", pageSize)
	}
	filePages := (fileSize + pageSize - 1) / pageSize
	pages := int64(binary.BigEndian.Uint32(header[28:32]))
	if pages == 0 || !bytes.Equal(header[24:28], header[92:96]) {
		pages = filePages
	}
	if pages > filePages {
		return db.StorageStats{}, fmt.Errorf("database header counts %d pages but the file holds %d", pages, filePages)
	}
	mode := db.AutoVacuumNone
	if binary.BigEndian.Uint32(header[52:56]) != 0 {
		mode = db.AutoVacuumFull
		if binary.BigEndian.Uint32(header[64:68]) != 0 {
			mode = db.AutoVacuumIncremental
		}
	}
	return db.StorageStats{
		PageSize:   pageSize,
		PageCount:  pages,
		FreePages:  int64(binary.BigEndian.Uint32(header[36:40])),
		AutoVacuum: mode,
	}, nil
}

// readStableHeaderFiles reads compactFiles from the main file's header for a
// store whose WAL is absent or empty, so that every committed page is in the
// main file. It reports stable=false if the WAL gained frames, a hot rollback
// journal appeared, or the main file changed (inode, size or modification
// time) while it read, as a writer or a checkpoint would leave it; the caller
// then reads again. afterRead runs between the read and the second look;
// tests change the store there.
func readStableHeaderFiles(path string, afterRead func()) (files compactFiles, stable bool, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return compactFiles{}, false, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return compactFiles{}, false, err
	}
	// A header that fails to read or parse may only mean a checkpoint grew
	// the file after the size above was taken, so the error waits until the
	// checks below have ruled out a change.
	var header [100]byte
	var stats db.StorageStats
	_, headerErr := io.ReadFull(f, header[:])
	if headerErr != nil {
		headerErr = fmt.Errorf("read database header: %w", headerErr)
	} else {
		stats, headerErr = sqliteHeaderStats(header[:], before.Size())
	}
	if afterRead != nil {
		afterRead()
	}
	if _, walBytes, err := sidecarFile(path + "-wal"); err != nil || walBytes != 0 {
		return compactFiles{}, false, err
	}
	if hot, err := hotRollbackJournal(path); err != nil || hot {
		return compactFiles{}, false, err
	}
	after, err := os.Lstat(path)
	if err != nil {
		return compactFiles{}, false, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return compactFiles{}, false, nil
	}
	if headerErr != nil {
		return compactFiles{}, false, headerErr
	}
	return compactFiles{
		FileBytes:  before.Size(),
		PageSize:   stats.PageSize,
		Pages:      stats.PageCount,
		FreePages:  stats.FreePages,
		FreeBytes:  stats.FreeBytes(),
		AutoVacuum: stats.AutoVacuum.String(),
	}, true, nil
}

// hotRollbackJournal reports whether path-journal holds a transaction that
// SQLite would roll back before reading the store: like SQLite's own test, a
// journal that is missing, empty or starts with a zero byte is not hot, and
// SQLite leaves such a file alone. It opens the journal without following a
// symlink or blocking on a FIFO, and refuses anything but a regular file.
func hotRollbackJournal(path string) (bool, error) {
	f, err := os.OpenFile(path+"-journal", os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s-journal is not a regular file", path)
	}
	var first [1]byte
	n, err := f.Read(first[:])
	if n == 0 {
		if err == nil || errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, err
	}
	return first[0] != 0, nil
}

// sidecarFile reports whether a -wal or -shm file exists and its size. It
// refuses anything but a regular file, because SQLite opens the sidecars by
// name, and its open of a FIFO blocks until a writer appears.
func sidecarFile(path string) (exists bool, size int64, err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	if !info.Mode().IsRegular() {
		return false, 0, fmt.Errorf("%s is not a regular file", path)
	}
	return true, info.Size(), nil
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}
