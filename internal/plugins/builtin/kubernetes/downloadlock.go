package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// downloadLockName is the lock file in the cache directory that every cluster
// of the user shares.
const downloadLockName = ".kevin-download.lock"

// downloadLockPoll is how often a waiting download tries the lock again.
const downloadLockPoll = 200 * time.Millisecond

// lockDownload takes the lock that serializes the downloads into the cache at
// cache, and returns the function that lets go. minikube writes the files of
// a download to fixed names in the cache, so two downloads at once, from two
// clusters or two projects, can remove each other's files and fail.
//
// A second download waits, where ADR-0004 would have it fail at once: it
// needs the files that the first is fetching, and they make its own download
// quick. onWait runs once, when the lock is held by another. The wait ends
// with the error of ctx when ctx is done. The lock file is never removed,
// since unlinking it while another download waits would let a third lock a
// fresh file and skip the wait.
func lockDownload(ctx context.Context, cache string, onWait func()) (func(), error) {
	if err := os.MkdirAll(cache, 0o750); err != nil {
		return nil, fmt.Errorf("create the cache directory: %w", err)
	}
	lock, err := os.OpenFile(filepath.Join(cache, downloadLockName), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the path is under the cache that kevin shares with minikube
	if err != nil {
		return nil, fmt.Errorf("open the download lock: %w", err)
	}
	unlock := func() { _ = lock.Close() }

	waited := false
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return unlock, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			unlock()
			return nil, fmt.Errorf("lock the downloads: %w", err)
		}
		if !waited {
			waited = true
			onWait()
		}
		select {
		case <-ctx.Done():
			unlock()
			return nil, fmt.Errorf("wait for another download: %w", ctx.Err())
		case <-time.After(downloadLockPoll):
		}
	}
}
