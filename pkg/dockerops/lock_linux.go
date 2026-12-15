// Package dockerops coordinates Docker operations across NimoOS services on
// Linux. Application operations hold a shared lock until all background work
// ends. A runtime switch closes admission before waiting for an exclusive
// lock and holds it through recovery. The lock itself gives writers no priority.
//
// Each call opens /run/nimoos/docker-ops.lock independently, even in one
// process. Shared acquisitions coexist and each needs its own release.
// Exclusive acquisitions conflict with every other holder, including the
// caller's own locks. There is no recursion, upgrade or downgrade.
// Never remove or replace the lock file: flock follows the open file, not
// its name. Closing the last reference (including at process exit) releases
// that acquisition. Descriptors are closed on exec.
package dockerops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	lockPath      = "/run/nimoos/docker-ops.lock"
	retryInterval = 20 * time.Millisecond
)

// ErrBusy means a conflicting lock could not be acquired within the budget.
var ErrBusy = errors.New("docker operations busy")

// TryShared acquires a shared lock without waiting. It returns ErrBusy if
// an exclusive lock is held. On success call the returned function to release.
func TryShared() (release func(), err error) {
	return acquire(context.Background(), lockPath, syscall.LOCK_SH, 0)
}

// LockExclusive waits at most maxWait for exclusive access. A nonpositive
// maxWait makes one immediate attempt. Contention at timeout returns ErrBusy.
// Context cancellation returns context.Canceled. A context deadline matches
// both context.DeadlineExceeded and ErrBusy via errors.Is.
// On success the caller must release the lock even if ctx is later canceled.
func LockExclusive(ctx context.Context, maxWait time.Duration) (release func(), err error) {
	return acquire(ctx, lockPath, syscall.LOCK_EX, maxWait)
}

func acquire(ctx context.Context, path string, mode int, maxWait time.Duration) (func(), error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	release := sync.OnceFunc(func() { _ = f.Close() })
	info, err := f.Stat()
	if err != nil {
		release()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		release()
		return nil, fmt.Errorf("dockerops: %s is not a regular file", path)
	}
	if err := wait(ctx, int(f.Fd()), mode, maxWait); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func contextError(ctx context.Context) error {
	err := ctx.Err()
	if err == context.DeadlineExceeded {
		return errors.Join(ErrBusy, err)
	}
	return err
}

// Use nonblocking attempts so a canceled waiter cannot acquire a lock later.
func wait(ctx context.Context, fd, mode int, maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	var timer *time.Timer
	for first := true; ; first = false {
		if err := contextError(ctx); err != nil {
			return err
		}
		if !first && maxWait > 0 && !time.Now().Before(deadline) {
			return ErrBusy
		}
		err := syscall.Flock(fd, mode|syscall.LOCK_NB)
		switch err {
		case nil:
			return contextError(ctx)
		case syscall.EINTR:
			continue
		case syscall.EWOULDBLOCK:
			// Retry only while the caller still has time left.
		default:
			return os.NewSyscallError("flock", err)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ErrBusy
		}
		// Leave room for retries even when the whole budget is shorter
		// than a normal polling interval, without spinning at the deadline.
		delay := min(retryInterval, remaining, max(time.Millisecond, remaining/4))
		if timer == nil {
			timer = time.NewTimer(delay)
		} else {
			timer.Reset(delay) // The previous tick was consumed below.
		}
		select {
		case <-ctx.Done():
			timer.Stop()
			return contextError(ctx)
		case <-timer.C:
		}
	}
}
