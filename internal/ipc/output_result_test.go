package ipc

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/sympozium-ai/sympozium/internal/eventbus"
)

func TestHandleOutputFile_RetriesIncompleteResultJSON(t *testing.T) {
	base := t.TempDir()
	outputDir := filepath.Join(base, DirOutput)
	if err := os.MkdirAll(outputDir, 0o750); err != nil {
		t.Fatalf("mkdir output: %v", err)
	}

	resultPath := filepath.Join(outputDir, "result.json")
	if err := os.WriteFile(resultPath, nil, 0o644); err != nil {
		t.Fatalf("create empty result.json: %v", err)
	}

	wantBytes, err := json.Marshal(AgentResult{
		Status:   ResultStatusSkipped,
		Response: "no pending items",
	})
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}

	bus := newRecordingEventBus()
	bridge := NewBridge(base, "run-retry-1", "agent-alpha", bus, logr.Discard(), "default")

	writerDone := make(chan error, 1)
	go func() {
		time.Sleep(15 * time.Millisecond)
		if err := os.WriteFile(resultPath, wantBytes[:len(wantBytes)/2], 0o644); err != nil {
			writerDone <- err
			return
		}
		time.Sleep(15 * time.Millisecond)
		writerDone <- os.WriteFile(resultPath, wantBytes, 0o644)
	}()

	bridge.handleOutputFile(context.Background(), FileEvent{Path: resultPath, Op: "create"})
	if err := <-writerDone; err != nil {
		t.Fatalf("writer failed: %v", err)
	}

	// Trailing fsnotify.Write for the same file must not deliver a duplicate completion.
	bridge.handleOutputFile(context.Background(), FileEvent{Path: resultPath, Op: "write"})

	bus.mu.Lock()
	gotEvents := append([]testPublishedEvent(nil), bus.events...)
	bus.mu.Unlock()

	if len(gotEvents) != 1 {
		t.Fatalf("published %d completion events, want 1", len(gotEvents))
	}
	if gotEvents[0].topic != eventbus.TopicAgentRunCompleted {
		t.Fatalf("topic = %q, want %q", gotEvents[0].topic, eventbus.TopicAgentRunCompleted)
	}
	if gotEvents[0].event == nil {
		t.Fatal("published nil completion event (swallowed NewEvent error)")
	}
	var got AgentResult
	if err := json.Unmarshal(gotEvents[0].event.Data, &got); err != nil {
		t.Fatalf("unmarshal published result: %v", err)
	}
	if got.Status != ResultStatusSkipped || got.Response != "no pending items" {
		t.Fatalf("published result = %+v, want skipped / %q", got, "no pending items")
	}

	select {
	case <-bridge.agentDone:
	default:
		t.Fatal("expected agentDone to be signalled after valid result.json")
	}
}

func TestHandleOutputFile_InvalidJSONAllowsLaterRetryWithoutDuplicate(t *testing.T) {
	base := t.TempDir()
	outputDir := filepath.Join(base, DirOutput)
	if err := os.MkdirAll(outputDir, 0o750); err != nil {
		t.Fatalf("mkdir output: %v", err)
	}

	resultPath := filepath.Join(outputDir, "result.json")
	if err := os.WriteFile(resultPath, []byte(`{"status":"skipped"`), 0o644); err != nil {
		t.Fatalf("write truncated result.json: %v", err)
	}

	bus := newRecordingEventBus()
	bridge := NewBridge(base, "run-retry-2", "agent-alpha", bus, logr.Discard(), "default")
	bridge.outputJSONRetryInterval = 5 * time.Millisecond
	bridge.outputJSONRetryTimeout = 25 * time.Millisecond

	// First attempt sees persistently truncated JSON and must fail cleanly without
	// publishing a nil event or signalling agentDone.
	bridge.handleOutputFile(context.Background(), FileEvent{Path: resultPath, Op: "create"})

	bus.mu.Lock()
	countAfterBad := len(bus.events)
	bus.mu.Unlock()
	if countAfterBad != 0 {
		t.Fatalf("published %d events for invalid JSON, want 0", countAfterBad)
	}
	select {
	case <-bridge.agentDone:
		t.Fatal("agentDone was signalled for invalid result.json")
	default:
	}

	// Once the writer finishes and a write event arrives, the bridge must recover
	// and publish exactly one valid completion.
	wantBytes, err := json.Marshal(AgentResult{Status: "success", Response: "ok"})
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if err := os.WriteFile(resultPath, wantBytes, 0o644); err != nil {
		t.Fatalf("write valid result.json: %v", err)
	}

	bridge.handleOutputFile(context.Background(), FileEvent{Path: resultPath, Op: "write"})
	bridge.handleOutputFile(context.Background(), FileEvent{Path: resultPath, Op: "write"})

	bus.mu.Lock()
	gotEvents := append([]testPublishedEvent(nil), bus.events...)
	bus.mu.Unlock()
	if len(gotEvents) != 1 {
		t.Fatalf("published %d events after recovery, want 1", len(gotEvents))
	}
	if gotEvents[0].event == nil {
		t.Fatal("published nil completion event after recovery")
	}
	var got AgentResult
	if err := json.Unmarshal(gotEvents[0].event.Data, &got); err != nil {
		t.Fatalf("unmarshal recovered result: %v", err)
	}
	if got.Status != "success" || got.Response != "ok" {
		t.Fatalf("recovered result = %+v, want success / ok", got)
	}
	select {
	case <-bridge.agentDone:
	default:
		t.Fatal("expected agentDone to be signalled after valid result.json")
	}
}

func TestHandleOutputFile_IgnoresHiddenTempAndBadStatusStreamJSON(t *testing.T) {
	base := t.TempDir()
	outputDir := filepath.Join(base, DirOutput)
	if err := os.MkdirAll(outputDir, 0o750); err != nil {
		t.Fatalf("mkdir output: %v", err)
	}

	bus := newRecordingEventBus()
	bridge := NewBridge(base, "run-retry-3", "agent-alpha", bus, logr.Discard(), "default")
	bridge.outputJSONRetryInterval = 5 * time.Millisecond
	bridge.outputJSONRetryTimeout = 25 * time.Millisecond

	// Hidden temp file (already renamed away) must be ignored without storing in processedFiles.
	tmpPath := filepath.Join(outputDir, ".result.json.tmp-12345")
	bridge.handleOutputFile(context.Background(), FileEvent{Path: tmpPath, Op: "create"})
	if _, loaded := bridge.processedFiles.Load(tmpPath); loaded {
		t.Fatalf("expected hidden temp file %s not to be recorded in processedFiles", tmpPath)
	}

	// Truncated status.json and stream-0.json must not publish nil events.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	for _, name := range []string{"status.json", "stream-0.json"} {
		p := filepath.Join(outputDir, name)
		if err := os.WriteFile(p, []byte(`{"partial":`), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		bridge.handleOutputFile(ctx, FileEvent{Path: p, Op: "create"})
	}

	bus.mu.Lock()
	gotCount := len(bus.events)
	bus.mu.Unlock()
	if gotCount != 0 {
		t.Fatalf("published %d events for invalid status/stream files, want 0", gotCount)
	}
}

func TestBridgeStart_DeliversResultWrittenAfterCreate(t *testing.T) {
	basePath := t.TempDir()
	readyPath := filepath.Join(basePath, BridgeReadyFile)

	bus := newRecordingEventBus()
	bridge := NewBridge(basePath, "run-race-repro", "agent-alpha", bus, logr.Discard(), "default")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- bridge.Start(ctx)
	}()

	if !WaitForBridgeReady(ctx, readyPath, 3*time.Second) {
		t.Fatal("timed out waiting for bridge readiness marker")
	}

	// Deterministically trigger the Create-before-Write race: create a 0-byte
	// result.json so fsnotify fires Create while empty, then write the payload
	// after the bridge has observed the Create event.
	resultPath := filepath.Join(basePath, DirOutput, "result.json")
	f, err := os.OpenFile(resultPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("open result.json: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	wantBytes, err := json.Marshal(AgentResult{
		Status:   ResultStatusSkipped,
		Response: "no pending items",
	})
	if err != nil {
		_ = f.Close()
		t.Fatalf("marshal result: %v", err)
	}
	if _, err := f.Write(wantBytes); err != nil {
		_ = f.Close()
		t.Fatalf("write result.json: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close result.json: %v", err)
	}

	select {
	case published := <-bus.publish:
		if published.topic != eventbus.TopicAgentRunCompleted {
			t.Fatalf("published topic = %q, want %q", published.topic, eventbus.TopicAgentRunCompleted)
		}
		if published.event == nil {
			t.Fatal("published nil completion event on Create-before-Write race")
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

	// Ensure no duplicate completion arrives on the trailing Write event.
	select {
	case dup := <-bus.publish:
		t.Fatalf("received unexpected duplicate event: %+v", dup)
	case <-time.After(80 * time.Millisecond):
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
}

func TestBridgeStart_DeliversAtomicallyRenamedResult(t *testing.T) {
	basePath := t.TempDir()
	readyPath := filepath.Join(basePath, BridgeReadyFile)

	bus := newRecordingEventBus()
	bridge := NewBridge(basePath, "run-atomic-rename", "agent-alpha", bus, logr.Discard(), "default")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- bridge.Start(ctx)
	}()

	if !WaitForBridgeReady(ctx, readyPath, 3*time.Second) {
		t.Fatal("timed out waiting for bridge readiness marker")
	}

	outputDir := filepath.Join(basePath, DirOutput)
	wantBytes, err := json.Marshal(AgentResult{
		Status:   ResultStatusSkipped,
		Response: "atomic rename ok",
	})
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}

	tmp, err := os.CreateTemp(outputDir, ".result.json.tmp-*")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(wantBytes); err != nil {
		_ = tmp.Close()
		t.Fatalf("write temp: %v", err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatalf("close temp: %v", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(outputDir, "result.json")); err != nil {
		t.Fatalf("rename temp to result.json: %v", err)
	}

	select {
	case published := <-bus.publish:
		if published.topic != eventbus.TopicAgentRunCompleted {
			t.Fatalf("published topic = %q, want %q", published.topic, eventbus.TopicAgentRunCompleted)
		}
		if published.event == nil {
			t.Fatal("published nil completion event")
		}
		var got AgentResult
		if err := json.Unmarshal(published.event.Data, &got); err != nil {
			t.Fatalf("unmarshal published result: %v", err)
		}
		if got.Status != ResultStatusSkipped || got.Response != "atomic rename ok" {
			t.Fatalf("published result = %+v, want skipped / %q", got, "atomic rename ok")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for bridge to publish atomically renamed result")
	}

	select {
	case dup := <-bus.publish:
		t.Fatalf("received unexpected duplicate event: %+v", dup)
	case <-time.After(80 * time.Millisecond):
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
}

func TestHandleOutputFile_ContextCancelAbortsRetryPromptly(t *testing.T) {
	base := t.TempDir()
	outputDir := filepath.Join(base, DirOutput)
	if err := os.MkdirAll(outputDir, 0o750); err != nil {
		t.Fatalf("mkdir output: %v", err)
	}
	resultPath := filepath.Join(outputDir, "result.json")
	if err := os.WriteFile(resultPath, []byte(`{"incomplete"`), 0o644); err != nil {
		t.Fatalf("write incomplete result.json: %v", err)
	}

	bus := newRecordingEventBus()
	bridge := NewBridge(base, "run-cancel", "agent-alpha", bus, logr.Discard(), "default")
	bridge.outputJSONRetryInterval = 20 * time.Millisecond
	bridge.outputJSONRetryTimeout = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	bridge.handleOutputFile(ctx, FileEvent{Path: resultPath, Op: "create"})
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("handleOutputFile did not abort promptly on cancel: %s", elapsed)
	}
	bus.mu.Lock()
	gotCount := len(bus.events)
	bus.mu.Unlock()
	if gotCount != 0 {
		t.Fatalf("published %d events on cancelled retry, want 0", gotCount)
	}
}
