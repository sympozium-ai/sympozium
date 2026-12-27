package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/openai/openai-go/v3"

	"github.com/sympozium-ai/sympozium/internal/modelkey"
)

// TestHostedDefaultBaseURLsMatchKeyOrigin: the controller decides where a model
// key may go from modelkey.RunOrigin, so every endpoint the runner reaches by
// default must be the origin the controller authorised. A drift would either
// refuse every run of that provider or send a key somewhere unchecked.
func TestHostedDefaultBaseURLsMatchKeyOrigin(t *testing.T) {
	for provider, base := range hostedDefaultBaseURLs {
		u, err := url.Parse(base)
		if err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		got, err := modelkey.RunOrigin(provider, "")
		if err != nil {
			t.Fatalf("RunOrigin(%q): %v", provider, err)
		}
		if want := u.Scheme + "://" + u.Host; got != want {
			t.Errorf("provider %q: runner reaches %s but key origin check expects %s", provider, want, got)
		}
		if got != modelkey.WellKnownOrigin(provider) {
			t.Errorf("provider %q: default origin %s is not its well-known origin %s", provider, got, modelkey.WellKnownOrigin(provider))
		}
	}
}

// TestTrustedRouterSendsAppTitle: requests to TrustedRouter name the app, and
// no other provider gets the header.
func TestTrustedRouterSendsAppTitle(t *testing.T) {
	for provider, want := range map[string]string{"trustedrouter": "Sympozium", "openrouter": ""} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				t.Errorf("%s: path = %q", provider, r.URL.Path)
			}
			if got := r.Header.Get("X-Title"); got != want {
				t.Errorf("%s: X-Title = %q, want %q", provider, got, want)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
				t.Errorf("%s: Authorization = %q", provider, got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`)
		}))
		client, err := newOpenAIClient(provider, "test-key", srv.URL+"/v1", "deepseek/deepseek-v4-flash", nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Chat.Completions.New(context.Background(), openai.ChatCompletionNewParams{
			Model:    "deepseek/deepseek-v4-flash",
			Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
		}); err != nil {
			t.Errorf("%s: %v", provider, err)
		}
		srv.Close()
	}
}
