package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
)

func TestNewRunContext_StandardTimeoutPreservesSpanAndParent(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()

	baseCtx, runSpan := tp.Tracer("test").Start(context.Background(), "agent.run")
	defer runSpan.End()

	const budget = 150 * time.Millisecond
	before := time.Now()
	runCtx, cancel := newRunContext(baseCtx, budget, false)
	defer cancel()

	deadline, ok := runCtx.Deadline()
	if !ok {
		t.Fatal("expected runCtx to have a deadline when gateInPlace is false")
	}
	remaining := time.Until(deadline)
	if remaining < budget/2 || deadline.Before(before.Add(budget/2)) {
		t.Fatalf("expected deadline near full %s budget, got remaining=%s", budget, remaining)
	}

	gotSC := oteltrace.SpanContextFromContext(runCtx)
	wantSC := runSpan.SpanContext()
	if gotSC.TraceID() != wantSC.TraceID() || gotSC.SpanID() != wantSC.SpanID() {
		t.Fatalf("runCtx span context = (%s, %s), want (%s, %s)",
			gotSC.TraceID(), gotSC.SpanID(), wantSC.TraceID(), wantSC.SpanID())
	}

	cancel()
	if !errors.Is(runCtx.Err(), context.Canceled) {
		t.Fatalf("runCtx.Err() = %v, want context.Canceled", runCtx.Err())
	}
	if baseCtx.Err() != nil {
		t.Fatalf("cancelling runCtx must not cancel baseCtx, got %v", baseCtx.Err())
	}
}

func TestNewRunContext_GateInPlaceOmitsOuterDeadline(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()

	baseCtx, runSpan := tp.Tracer("test").Start(context.Background(), "agent.run")
	defer runSpan.End()

	runCtx, cancel := newRunContext(baseCtx, 50*time.Millisecond, true)
	defer cancel()

	if deadline, ok := runCtx.Deadline(); ok {
		t.Fatalf("expected no outer deadline when gateInPlace is true, got %s", deadline)
	}

	gotSC := oteltrace.SpanContextFromContext(runCtx)
	wantSC := runSpan.SpanContext()
	if gotSC.TraceID() != wantSC.TraceID() || gotSC.SpanID() != wantSC.SpanID() {
		t.Fatalf("runCtx span context = (%s, %s), want (%s, %s)",
			gotSC.TraceID(), gotSC.SpanID(), wantSC.TraceID(), wantSC.SpanID())
	}

	cancel()
	if !errors.Is(runCtx.Err(), context.Canceled) {
		t.Fatalf("runCtx.Err() = %v, want context.Canceled", runCtx.Err())
	}
	if baseCtx.Err() != nil {
		t.Fatalf("cancelling gate-in-place runCtx must not cancel baseCtx, got %v", baseCtx.Err())
	}
}

// TestNewRunContext_PreflightTracingDoesNotConsumeBudget verifies the ordering
// fixed for #252: pre-flight memory queries run on the trace-bearing baseCtx
// (carrying W3C traceparent under the run span) before the LLM run timeout
// starts, and post-run auto-store on baseCtx still succeeds with the same
// trace after runCtx expires.
func TestNewRunContext_PreflightTracingDoesNotConsumeBudget(t *testing.T) {
	prevProp := otel.GetTextMapPropagator()
	prevTP := otel.GetTracerProvider()
	tp := sdktrace.NewTracerProvider()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTextMapPropagator(prevProp)
		otel.SetTracerProvider(prevTP)
		_ = tp.Shutdown(context.Background())
	})

	const (
		preflightDelay = 150 * time.Millisecond
		llmBudget      = 200 * time.Millisecond
	)

	var (
		mu             sync.Mutex
		searchTrace    string
		storeTrace     string
		storeSucceeded bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			time.Sleep(preflightDelay)
			mu.Lock()
			searchTrace = r.Header.Get("traceparent")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"content": []map[string]any{
					{"id": 1, "content": "prior diagnosis", "tags": []string{"test"}, "created_at": "2026-12-05T00:00:00Z"},
				},
			})
		case "/store":
			mu.Lock()
			storeTrace = r.Header.Get("traceparent")
			storeSucceeded = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldURL, oldTok := memoryServerURL, memoryWriterToken
	memoryServerURL, memoryWriterToken = srv.URL, ""
	t.Cleanup(func() {
		memoryServerURL, memoryWriterToken = oldURL, oldTok
	})
	t.Setenv("MEMORY_AUTO_STORE", "")

	baseCtx, runSpan := tp.Tracer("test").Start(context.Background(), "agent.run")
	defer runSpan.End()
	wantTraceID := runSpan.SpanContext().TraceID().String()

	// 1. Pre-flight memory lookup runs on baseCtx before the run timeout starts.
	memCtx := queryMemoryContext(baseCtx, "check pod restarts", 3)
	if !strings.Contains(memCtx, "prior diagnosis") {
		t.Fatalf("expected pre-flight memory context, got %q", memCtx)
	}
	mu.Lock()
	gotSearchTrace := searchTrace
	mu.Unlock()
	if !strings.Contains(gotSearchTrace, wantTraceID) {
		t.Fatalf("pre-flight /search traceparent = %q, want trace ID %s", gotSearchTrace, wantTraceID)
	}

	// 2. Start the LLM execution timeout AFTER pre-flight finishes.
	// If the 200ms timeout had started before the 150ms pre-flight, at most
	// ~50ms would remain; instead the LLM receives the full 200ms budget.
	runCtx, cancel := newRunContext(baseCtx, llmBudget, false)
	defer cancel()

	deadline, ok := runCtx.Deadline()
	if !ok {
		t.Fatal("expected runCtx deadline")
	}
	if rem := time.Until(deadline); rem < 100*time.Millisecond {
		t.Fatalf("pre-flight consumed LLM budget: remaining=%s, want >= 100ms of %s", rem, llmBudget)
	}
	if got := oteltrace.SpanContextFromContext(runCtx).TraceID().String(); got != wantTraceID {
		t.Fatalf("runCtx trace ID = %s, want %s", got, wantTraceID)
	}

	// 3. Even after runCtx hits its deadline, baseCtx stays live for post-run
	// auto-store and carries the same run trace.
	<-runCtx.Done()
	if !errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		t.Fatalf("runCtx.Err() = %v, want context.DeadlineExceeded", runCtx.Err())
	}
	if baseCtx.Err() != nil {
		t.Fatalf("baseCtx expired when runCtx timed out: %v", baseCtx.Err())
	}

	autoStoreMemory(baseCtx, "check pod restarts", "resolved")
	mu.Lock()
	gotStoreTrace := storeTrace
	gotStored := storeSucceeded
	mu.Unlock()
	if !gotStored {
		t.Fatal("expected post-run autoStoreMemory on baseCtx to succeed after runCtx expired")
	}
	if !strings.Contains(gotStoreTrace, wantTraceID) {
		t.Fatalf("post-run /store traceparent = %q, want trace ID %s", gotStoreTrace, wantTraceID)
	}
}
