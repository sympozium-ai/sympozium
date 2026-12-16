package ipc

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/sympozium-ai/sympozium/internal/eventbus"
)

type recordingEventBus struct {
	mu      sync.Mutex
	events  []testPublishedEvent
	publish chan testPublishedEvent
}

func newRecordingEventBus() *recordingEventBus {
	return &recordingEventBus{
		publish: make(chan testPublishedEvent, 16),
	}
}

func (b *recordingEventBus) Publish(_ context.Context, topic string, event *eventbus.Event) error {
	ev := testPublishedEvent{topic: topic, event: event}
	b.mu.Lock()
	b.events = append(b.events, ev)
	b.mu.Unlock()
	select {
	case b.publish <- ev:
	default:
	}
	return nil
}

func (b *recordingEventBus) Subscribe(_ context.Context, _ string) (<-chan *eventbus.Event, error) {
	return nil, nil
}

func (b *recordingEventBus) Close() error { return nil }

func TestWaitForBridgeReady_ReturnsImmediatelyWhenPresent(t *testing.T) {
	readyPath := filepath.Join(t.TempDir(), BridgeReadyFile)
	if err := writeReadyMarker(readyPath); err != nil {
		t.Fatalf("writeReadyMarker: %v", err)
	}

	start := time.Now()
	if !WaitForBridgeReady(context.Background(), readyPath, 2*time.Second) {
		t.Fatal("expected WaitForBridgeReady to return true when marker exists")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("expected immediate return, took %s", elapsed)
	}
}

func TestWaitForBridgeReady_WakesWhenMarkerAppears(t *testing.T) {
	readyPath := filepath.Join(t.TempDir(), BridgeReadyFile)

	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = writeReadyMarker(readyPath)
	}()

	start := time.Now()
	if !WaitForBridgeReady(context.Background(), readyPath, 3*time.Second) {
		t.Fatal("expected WaitForBridgeReady to wake when marker is created")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("expected prompt wakeup after marker creation, took %s", elapsed)
	}
}

func TestWaitForBridgeReady_DirectoryCreatedLater(t *testing.T) {
	nestedDir := filepath.Join(t.TempDir(), "nested-ipc")
	readyPath := filepath.Join(nestedDir, BridgeReadyFile)

	go func() {
		time.Sleep(40 * time.Millisecond)
		if err := os.MkdirAll(nestedDir, 0o750); err != nil {
			return
		}
		_ = writeReadyMarker(readyPath)
	}()

	if !WaitForBridgeReady(context.Background(), readyPath, 2*time.Second) {
		t.Fatal("expected WaitForBridgeReady to detect marker after parent directory appears")
	}
}

func TestWaitForBridgeReady_TimeoutAndCancel(t *testing.T) {
	readyPath := filepath.Join(t.TempDir(), BridgeReadyFile)

	if WaitForBridgeReady(context.Background(), readyPath, 60*time.Millisecond) {
		t.Fatal("expected WaitForBridgeReady to return false on timeout")
	}
	if WaitForBridgeReady(context.Background(), readyPath, 0) {
		t.Fatal("expected WaitForBridgeReady to return false for zero timeout when absent")
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if WaitForBridgeReady(ctx, readyPath, 3*time.Second) {
		t.Fatal("expected WaitForBridgeReady to return false when context is cancelled")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("expected cancellation to unblock promptly, took %s", elapsed)
	}

	// Pre-cancelled context must return false even if the marker is on disk.
	if err := writeReadyMarker(readyPath); err != nil {
		t.Fatalf("writeReadyMarker: %v", err)
	}
	if WaitForBridgeReady(ctx, readyPath, time.Second) {
		t.Fatal("expected WaitForBridgeReady to respect an already-cancelled context")
	}
}

func TestBridgeStart_SignalsReadyAndDeliversSkippedResult(t *testing.T) {
	basePath := t.TempDir()
	readyPath := filepath.Join(basePath, BridgeReadyFile)

	// Pre-populate a stale marker to verify Bridge.Start refreshes it atomically.
	if err := os.WriteFile(readyPath, []byte("stale\n"), 0o644); err != nil {
		t.Fatalf("write stale marker: %v", err)
	}

	bus := newRecordingEventBus()
	bridge := NewBridge(basePath, "run-skip-1", "agent-alpha", bus, logr.Discard(), "default")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- bridge.Start(ctx)
	}()

	// Wait until Bridge.Start replaces the stale marker with a fresh one.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if !WaitForBridgeReady(ctx, readyPath, time.Until(deadline)) {
			t.Fatal("timed out waiting for bridge readiness marker")
		}
		data, err := os.ReadFile(readyPath)
		if err == nil && string(data) == "ready\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("readiness marker was not refreshed; got %q (err=%v)", string(data), err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Immediately emit a skipped result (no fixed sleep) and verify the bridge
	// captures and publishes it.
	resultBytes, err := json.Marshal(AgentResult{
		Status:   ResultStatusSkipped,
		Response: "no pending items",
	})
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	resultPath := filepath.Join(basePath, DirOutput, "result.json")
	if err := os.WriteFile(resultPath, resultBytes, 0o644); err != nil {
		t.Fatalf("write result.json: %v", err)
	}

	select {
	case published := <-bus.publish:
		if published.topic != eventbus.TopicAgentRunCompleted {
			t.Fatalf("published topic = %q, want %q", published.topic, eventbus.TopicAgentRunCompleted)
		}
		var got AgentResult
		if err := json.Unmarshal(published.event.Data, &got); err != nil {
			t.Fatalf("unmarshal published result: %v", err)
		}
		if got.Status != ResultStatusSkipped || got.Response != "no pending items" {
			t.Fatalf("published result = %+v, want skipped / %q", got, "no pending items")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for bridge to publish skipped result")
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Bridge.Start returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Bridge.Start to exit")
	}

	if _, err := os.Stat(readyPath); !os.IsNotExist(err) {
		t.Fatalf("expected readiness marker to be removed on bridge shutdown, got err=%v", err)
	}
}
