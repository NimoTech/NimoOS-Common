package dockerops

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"
)

func testPath(t *testing.T) string {
	return filepath.Join(t.TempDir(), "nimoos", "docker-ops.lock")
}

func hold(t *testing.T, path string, mode int) func() {
	t.Helper()
	release, err := acquire(context.Background(), path, mode, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return release
}

func busy(t *testing.T, path string, mode int) {
	t.Helper()
	release, err := acquire(context.Background(), path, mode, 0)
	if release != nil || err != ErrBusy {
		if release != nil {
			release()
		}
		t.Fatalf("expected no release and ErrBusy, got release=%t err=%v", release != nil, err)
	}
}

func TestIndependentLocks(t *testing.T) {
	path := testPath(t)
	first := hold(t, path, syscall.LOCK_SH)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	second := hold(t, path, syscall.LOCK_SH)
	busy(t, path, syscall.LOCK_EX)
	first()
	busy(t, path, syscall.LOCK_EX)
	second()

	writer := hold(t, path, syscall.LOCK_EX)
	busy(t, path, syscall.LOCK_SH)
	busy(t, path, syscall.LOCK_EX)
	writer()
	hold(t, path, syscall.LOCK_SH)()
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("lock file removed or replaced: %v", err)
	}
}

func TestExclusiveTimeout(t *testing.T) {
	path := testPath(t)
	reader := hold(t, path, syscall.LOCK_SH)
	const budget = 60 * time.Millisecond
	start := time.Now()
	release, err := acquire(context.Background(), path, syscall.LOCK_EX, budget)
	if elapsed := time.Since(start); err != ErrBusy || release != nil || elapsed < budget || elapsed > 2*time.Second {
		t.Fatalf("timeout after %s: release=%t err=%v", elapsed, release != nil, err)
	}
	reader()
	hold(t, path, syscall.LOCK_EX)
}

func TestExclusiveContext(t *testing.T) {
	path := testPath(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if release, err := acquire(canceled, path, syscall.LOCK_EX, time.Minute); err != context.Canceled || release != nil {
		t.Fatalf("pre-canceled: release=%t err=%v", release != nil, err)
	}

	reader := hold(t, path, syscall.LOCK_SH)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timer := time.AfterFunc(30*time.Millisecond, cancel)
	defer timer.Stop()
	if release, err := acquire(ctx, path, syscall.LOCK_EX, 3*time.Second); err != context.Canceled || release != nil {
		t.Fatalf("canceled: release=%t err=%v", release != nil, err)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	release, err := acquire(ctx, path, syscall.LOCK_EX, 3*time.Second)
	if release != nil || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrBusy) {
		t.Fatalf("context deadline: release=%t err=%v", release != nil, err)
	}
	reader()
	hold(t, path, syscall.LOCK_EX)
}

func TestExclusiveWaitAndRelease(t *testing.T) {
	path := testPath(t)
	reader := hold(t, path, syscall.LOCK_SH)
	timer := time.AfterFunc(50*time.Millisecond, reader)
	defer timer.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release, err := acquire(ctx, path, syscall.LOCK_EX, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cancel() // Canceling after acquisition must not drop a running job's lock.
	busy(t, path, syscall.LOCK_SH)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release()
		}()
	}
	wg.Wait()
	hold(t, path, syscall.LOCK_EX)
}

func TestOpenFailureIsNotContention(t *testing.T) {
	path := testPath(t)
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	release, err := acquire(context.Background(), path, syscall.LOCK_EX, time.Minute)
	if release != nil || err == nil || errors.Is(err, ErrBusy) {
		t.Fatalf("lock path is a directory: release=%t err=%v", release != nil, err)
	}
}

// The helper signals after acquisition, then exits without calling release.
// With no path it simply stays alive while the parent checks close-on-exec.
func TestLockHelper(t *testing.T) {
	path, child := os.LookupEnv("NIMO_TEST_DOCKEROPS_CHILD_PATH")
	if !child {
		return
	}
	var release func()
	if path != "" {
		var err error
		release, err = acquire(context.Background(), path, syscall.LOCK_EX, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stdout.WriteString("!"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(release)
}

func withChild(t *testing.T, path string, whileRunning func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLockHelper$")
	cmd.Env = append(os.Environ(), "NIMO_TEST_DOCKEROPS_CHILD_PATH="+path)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	var ready [1]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil || ready[0] != '!' {
		t.Fatalf("child not ready: %v", err)
	}
	whileRunning()
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessExit(t *testing.T) {
	path := testPath(t)
	withChild(t, path, func() {
		busy(t, path, syscall.LOCK_SH)
		busy(t, path, syscall.LOCK_EX)
	})
	hold(t, path, syscall.LOCK_EX)
}

func TestCloseOnExec(t *testing.T) {
	path := testPath(t)
	writer := hold(t, path, syscall.LOCK_EX)
	withChild(t, "", func() {
		writer()
		// An inherited descriptor would still keep the first lock alive.
		hold(t, path, syscall.LOCK_EX)
	})
}
