package ipc

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

const bridgeReadyPollInterval = 25 * time.Millisecond

// writeReadyMarker atomically creates path so waiters never observe a
// partially written readiness file.
func writeReadyMarker(path string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".bridge.ready-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.WriteString("ready\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// WaitForBridgeReady blocks until the ipc-bridge readiness marker exists at
// readyPath, timeout elapses, or ctx is cancelled. It returns true once the
// marker is observed on disk and false on timeout or cancellation.
func WaitForBridgeReady(ctx context.Context, readyPath string, timeout time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}

	target := filepath.Clean(readyPath)
	if _, err := os.Stat(target); err == nil {
		return true
	}
	if timeout <= 0 {
		return false
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dir := filepath.Dir(target)
	targetBase := filepath.Base(target)

	var (
		events <-chan fsnotify.Event
		errors <-chan error
	)
	if fsw, err := fsnotify.NewWatcher(); err == nil {
		if err := fsw.Add(dir); err == nil {
			defer fsw.Close()
			events = fsw.Events
			errors = fsw.Errors
		} else {
			_ = fsw.Close()
		}
	}

	// Re-check after installing the watch so a marker created between the
	// initial stat and Add() is never missed.
	if _, err := os.Stat(target); err == nil {
		return true
	}

	ticker := time.NewTicker(bridgeReadyPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-waitCtx.Done():
			return false
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if filepath.Base(ev.Name) == targetBase &&
				(ev.Has(fsnotify.Create) || ev.Has(fsnotify.Write) || ev.Has(fsnotify.Rename)) {
				if _, err := os.Stat(target); err == nil {
					return true
				}
			}
		case _, ok := <-errors:
			if !ok {
				errors = nil
			}
		case <-ticker.C:
			if _, err := os.Stat(target); err == nil {
				return true
			}
		}
	}
}
