package webproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
	"github.com/sympozium-ai/sympozium/internal/eventbus"
	"github.com/sympozium-ai/sympozium/internal/ipc"
)

type memEventBus struct {
	mu   sync.Mutex
	subs map[string][]chan *eventbus.Event
}

func newMemEventBus() *memEventBus {
	return &memEventBus{subs: make(map[string][]chan *eventbus.Event)}
}

func (b *memEventBus) Publish(_ context.Context, topic string, event *eventbus.Event) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ch := range b.subs[topic] {
		ch <- event
	}
	return nil
}

func (b *memEventBus) Subscribe(_ context.Context, topic string) (<-chan *eventbus.Event, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan *eventbus.Event, 8)
	b.subs[topic] = append(b.subs[topic], ch)
	return ch, nil
}

func (b *memEventBus) Close() error { return nil }

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := sympoziumv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func completedEvent(t *testing.T, runID, status, response string) *eventbus.Event {
	t.Helper()
	ev, err := eventbus.NewEvent(
		eventbus.TopicAgentRunCompleted,
		map[string]string{"agentRunID": runID},
		map[string]string{"status": status, "response": response},
	)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestBlockingResponse_SkippedRun(t *testing.T) {
	scheme := newTestScheme(t)
	run := &sympoziumv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-web-1", Namespace: "default"},
	}

	tests := []struct {
		name    string
		reason  string
		wantMsg string
	}{
		{
			name:    "empty skip reason",
			reason:  "",
			wantMsg: "agent run skipped",
		},
		{
			name:    "explicit skip reason",
			reason:  "  no pending items in queue  ",
			wantMsg: "agent run skipped: no pending items in queue",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bus := newMemEventBus()
			proxy := &Proxy{
				eventBus: bus,
				k8s:      fake.NewClientBuilder().WithScheme(scheme).WithObjects(run).Build(),
				log:      testr.New(t),
			}

			completedCh := make(chan *eventbus.Event, 1)
			failedCh := make(chan *eventbus.Event, 1)
			completedCh <- completedEvent(t, run.Name, ipc.ResultStatusSkipped, tt.reason)

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			proxy.blockingResponse(rec, req, run, "gpt-4o", completedCh, failedCh)

			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusUnprocessableEntity, rec.Body.String())
			}
			var body struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode error body: %v (raw=%s)", err, rec.Body.String())
			}
			if body.Error.Message != tt.wantMsg {
				t.Errorf("error.message = %q, want %q", body.Error.Message, tt.wantMsg)
			}
			if body.Error.Type != "error" {
				t.Errorf("error.type = %q, want %q", body.Error.Type, "error")
			}
		})
	}
}

func TestBlockingResponse_SkippedSuccessorAndSuccessUnchanged(t *testing.T) {
	scheme := newTestScheme(t)
	first := &sympoziumv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-web-1", Namespace: "default"},
	}
	second := &sympoziumv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-web-1-retry-2", Namespace: "default"},
		Status:     sympoziumv1alpha1.AgentRunStatus{RetryOf: first.Name},
	}

	t.Run("skipped retry successor returns 422", func(t *testing.T) {
		proxy := &Proxy{
			eventBus: newMemEventBus(),
			k8s:      fake.NewClientBuilder().WithScheme(scheme).WithObjects(first, second).Build(),
			log:      testr.New(t),
		}
		completedCh := make(chan *eventbus.Event, 1)
		failedCh := make(chan *eventbus.Event, 1)
		completedCh <- completedEvent(t, second.Name, ipc.ResultStatusSkipped, "nothing to do")

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		proxy.blockingResponse(rec, req, first, "gpt-4o", completedCh, failedCh)

		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusUnprocessableEntity, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "agent run skipped: nothing to do") {
			t.Errorf("unexpected body: %s", rec.Body.String())
		}
	})

	t.Run("normal success still returns 200 completion", func(t *testing.T) {
		proxy := &Proxy{
			eventBus: newMemEventBus(),
			k8s:      fake.NewClientBuilder().WithScheme(scheme).WithObjects(first).Build(),
			log:      testr.New(t),
		}
		completedCh := make(chan *eventbus.Event, 1)
		failedCh := make(chan *eventbus.Event, 1)
		completedCh <- completedEvent(t, first.Name, "success", "hello world")

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		proxy.blockingResponse(rec, req, first, "gpt-4o", completedCh, failedCh)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
		}
		var resp ChatCompletionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(resp.Choices) != 1 || resp.Choices[0].Message == nil || resp.Choices[0].Message.Content != "hello world" {
			t.Fatalf("unexpected completion: %+v", resp)
		}
	})
}

func TestStreamResponse_SkippedRun(t *testing.T) {
	scheme := newTestScheme(t)
	run := &sympoziumv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-web-stream-1", Namespace: "default"},
	}

	tests := []struct {
		name    string
		reason  string
		wantMsg string
	}{
		{
			name:    "empty skip reason",
			reason:  "",
			wantMsg: "agent run skipped",
		},
		{
			name:    "explicit skip reason",
			reason:  "queue empty",
			wantMsg: "agent run skipped: queue empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxy := &Proxy{
				eventBus: newMemEventBus(),
				k8s:      fake.NewClientBuilder().WithScheme(scheme).WithObjects(run).Build(),
				log:      testr.New(t),
			}
			completedCh := make(chan *eventbus.Event, 1)
			failedCh := make(chan *eventbus.Event, 1)
			completedCh <- completedEvent(t, run.Name, ipc.ResultStatusSkipped, tt.reason)

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			proxy.streamResponse(rec, req, run, completedCh, failedCh)

			body := rec.Body.String()
			if !strings.Contains(body, `"type":"agent_skipped"`) {
				t.Errorf("expected agent_skipped error chunk, got: %s", body)
			}
			if !strings.Contains(body, `"message":"`+tt.wantMsg+`"`) {
				t.Errorf("expected message %q in stream body, got: %s", tt.wantMsg, body)
			}
			if strings.Contains(body, `"finish_reason":"stop"`) {
				t.Errorf("skipped stream must not emit a normal stop chunk: %s", body)
			}
			if !strings.Contains(body, "data: [DONE]\n\n") {
				t.Errorf("expected stream termination marker [DONE], got: %s", body)
			}
		})
	}

	t.Run("normal success still emits stop chunk and DONE", func(t *testing.T) {
		proxy := &Proxy{
			eventBus: newMemEventBus(),
			k8s:      fake.NewClientBuilder().WithScheme(scheme).WithObjects(run).Build(),
			log:      testr.New(t),
		}
		completedCh := make(chan *eventbus.Event, 1)
		failedCh := make(chan *eventbus.Event, 1)
		completedCh <- completedEvent(t, run.Name, "success", "done")

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		proxy.streamResponse(rec, req, run, completedCh, failedCh)

		body := rec.Body.String()
		if !strings.Contains(body, `"finish_reason":"stop"`) {
			t.Errorf("expected stop chunk, got: %s", body)
		}
		if !strings.Contains(body, "data: [DONE]\n\n") {
			t.Errorf("expected [DONE], got: %s", body)
		}
	})
}

func TestExecuteAgentTaskAndMCP_SkippedRun(t *testing.T) {
	scheme := newTestScheme(t)
	inst := &sympoziumv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "alfy", Namespace: "default"},
		Spec: sympoziumv1alpha1.AgentSpec{
			Agents: sympoziumv1alpha1.AgentsSpec{
				Default: sympoziumv1alpha1.AgentConfig{Model: "gpt-4o"},
			},
		},
	}

	tests := []struct {
		name       string
		status     string
		response   string
		wantErrMsg string
		wantResult string
	}{
		{
			name:       "skipped with empty reason returns error",
			status:     ipc.ResultStatusSkipped,
			response:   "",
			wantErrMsg: "agent run skipped",
		},
		{
			name:       "skipped with explicit reason returns error",
			status:     ipc.ResultStatusSkipped,
			response:   "preRun check found no work",
			wantErrMsg: "agent run skipped: preRun check found no work",
		},
		{
			name:       "normal success returns response",
			status:     "success",
			response:   "completed answer",
			wantResult: "completed answer",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bus := newMemEventBus()
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(inst).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if obj.GetName() == "" && obj.GetGenerateName() != "" {
							obj.SetName(obj.GetGenerateName() + "test1")
						}
						if err := c.Create(ctx, obj, opts...); err != nil {
							return err
						}
						if run, ok := obj.(*sympoziumv1alpha1.AgentRun); ok {
							_ = bus.Publish(ctx, eventbus.TopicAgentRunCompleted, completedEvent(t, run.Name, tt.status, tt.response))
						}
						return nil
					},
				}).
				Build()

			proxy := &Proxy{
				config:   Config{InstanceName: inst.Name},
				eventBus: bus,
				k8s:      k8sClient,
				log:      testr.New(t),
			}

			sess := &mcpSession{
				id:     "mcp-test-skip",
				events: make(chan []byte, 4),
				done:   make(chan struct{}),
			}
			mcpSessionsMu.Lock()
			mcpSessions[sess.id] = sess
			mcpSessionsMu.Unlock()
			t.Cleanup(func() {
				mcpSessionsMu.Lock()
				delete(mcpSessions, sess.id)
				mcpSessionsMu.Unlock()
			})

			reqPayload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_agent","arguments":{"task":"check queue"}}}`
			req := httptest.NewRequest(http.MethodPost, "/message?sessionId="+sess.id, bytes.NewBufferString(reqPayload))
			rec := httptest.NewRecorder()
			proxy.handleMCPMessage(rec, req)

			if rec.Code != http.StatusAccepted {
				t.Fatalf("POST /message status = %d, want %d; body = %s", rec.Code, http.StatusAccepted, rec.Body.String())
			}

			var raw []byte
			select {
			case raw = <-sess.events:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for MCP SSE response")
			}

			var resp JSONRPCResponse
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatalf("decode JSON-RPC response: %v (raw=%s)", err, string(raw))
			}

			if tt.wantErrMsg != "" {
				if resp.Error == nil {
					t.Fatalf("expected JSON-RPC error %q, got result=%v", tt.wantErrMsg, resp.Result)
				}
				if resp.Error.Message != tt.wantErrMsg {
					t.Errorf("error.message = %q, want %q", resp.Error.Message, tt.wantErrMsg)
				}
				return
			}

			if resp.Error != nil {
				t.Fatalf("unexpected JSON-RPC error: %+v", resp.Error)
			}
			if !strings.Contains(string(raw), tt.wantResult) {
				t.Errorf("expected result %q in response, got: %s", tt.wantResult, string(raw))
			}
		})
	}
}
