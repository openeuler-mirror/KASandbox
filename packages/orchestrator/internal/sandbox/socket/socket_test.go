package socket

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWaitReturnsWhenFileExists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ready.sock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Wait(context.Background(), path); err != nil {
		t.Fatalf("Wait() = %v, want nil", err)
	}
}

func TestWaitStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(50*time.Millisecond, cancel)

	start := time.Now()
	err := Wait(ctx, filepath.Join(t.TempDir(), "missing.sock"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait() = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Wait() returned after %v, want it to stop right after cancellation", elapsed)
	}
}

func TestWaitChecksExistingFileRightAway(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ready.sock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := Wait(context.Background(), path); err != nil {
		t.Fatalf("Wait() = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed >= waitInterval {
		t.Fatalf("Wait() took %v for an existing file, want less than %v", elapsed, waitInterval)
	}
}

func TestWaitNoticesLateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "late.sock")
	time.AfterFunc(5*time.Millisecond, func() { _ = os.WriteFile(path, nil, 0o600) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Wait(ctx, path); err != nil {
		t.Fatalf("Wait() = %v, want nil", err)
	}
}
