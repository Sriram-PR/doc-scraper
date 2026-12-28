// Package sitelock keeps two crawls of one site from running at once, across
// processes and inside one. The OS releases a lock when its holder dies.
package sitelock

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/utils"
)

// ErrBusy matches a *BusyError.
var ErrBusy = errors.New("site is already being crawled")

// BusyError reports that another holder, possibly in this process, has the
// site's lock. PID is 0 when the holder's pid could not be read.
type BusyError struct {
	Site string
	PID  int
}

func (e *BusyError) Error() string {
	if e.PID > 0 {
		return fmt.Sprintf("site '%s' is already being crawled (pid %d)", e.Site, e.PID)
	}
	return fmt.Sprintf("site '%s' is already being crawled", e.Site)
}

func (e *BusyError) Is(target error) bool { return target == ErrBusy }

var (
	// ErrLocked means another holder, possibly in this process, has the lock.
	ErrLocked = errors.New("lock held elsewhere")
	// ErrUnsupported means the filesystem cannot lock files.
	ErrUnsupported = errors.New("file locking unsupported")
)

// tryLockFile is swapped by tests.
var tryLockFile = platformTryLock

// Lock is a held site lock. A Lock from a filesystem without lock support
// holds nothing.
type Lock struct {
	site string
	path string
	mu   sync.Mutex
	f    *os.File
}

// TryLockFile takes the lock at path without waiting and writes this
// process's pid into it. It returns ErrLocked when another holder has it,
// including one in this process, and ErrUnsupported when the filesystem
// cannot lock.
func TryLockFile(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := tryLockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := writePID(f); err != nil {
		_ = platformUnlock(f)
		_ = f.Close()
		return nil, err
	}
	return &Lock{path: path, f: f}, nil
}

// TryLock takes siteKey's crawl lock without waiting. It returns a *BusyError
// when another holder has it, including one in this process.
func TryLock(stateDir, siteKey string, log *slog.Logger) (*Lock, error) {
	if log == nil {
		log = slog.Default()
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating state dir for site '%s' lock: %w", siteKey, err)
	}
	path := filepath.Join(stateDir, utils.SanitizeFilename(siteKey)+".lock")
	l, err := TryLockFile(path)
	switch {
	case err == nil:
		l.site = siteKey
		return l, nil
	case errors.Is(err, ErrLocked):
		return nil, &BusyError{Site: siteKey, PID: readPIDFile(path)}
	case errors.Is(err, ErrUnsupported):
		log.Warn(fmt.Sprintf("file locking is not supported on %s; concurrent crawls of site '%s' are not prevented", stateDir, siteKey))
		return &Lock{site: siteKey}, nil
	default:
		return nil, fmt.Errorf("locking crawl lock for site '%s': %w", siteKey, err)
	}
}

func (l *Lock) Site() string { return l.site }

// Unlock releases the lock. The lock file stays on disk: removing it would
// race a process that has it open and is about to lock it.
func (l *Lock) Unlock() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := platformUnlock(l.f)
	if cerr := l.f.Close(); err == nil {
		err = cerr
	}
	l.f = nil
	return err
}

// Remove releases the lock and deletes its file. Only for locks whose owner is
// gone for good; site locks are never removed (see Unlock).
func (l *Lock) Remove() error {
	if err := l.Unlock(); err != nil {
		return err
	}
	if l.path == "" {
		return nil
	}
	if err := os.Remove(l.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func writePID(f *os.File) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err := f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	return err
}

func readPIDFile(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 32)
	n, _ := f.ReadAt(buf, 0)
	pid, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}
