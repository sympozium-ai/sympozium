package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/go-logr/logr"

	"github.com/sympozium-ai/sympozium/internal/channel"
	"github.com/sympozium-ai/sympozium/internal/eventbus"
)

// recordingTransport captures every request discordgo makes and answers with
// a minimal message object, so no request leaves the test.
type recordingTransport struct {
	requests []*http.Request
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.requests = append(rt.requests, req)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"1"}`)),
		Request:    req,
	}, nil
}

func newTestChannel(t *testing.T) (*DiscordChannel, *recordingTransport) {
	t.Helper()
	dg, err := discordgo.New("Bot test-token")
	if err != nil {
		t.Fatalf("discordgo.New: %v", err)
	}
	rt := &recordingTransport{}
	dg.Client = &http.Client{Transport: rt}
	return &DiscordChannel{session: dg, log: logr.Discard()}, rt
}

func TestSendMessagePostsToChannelMessages(t *testing.T) {
	dc, rt := newTestChannel(t)

	err := dc.sendMessage(channel.OutboundMessage{Channel: "discord", ChatID: "123456789012345678", Text: "hello"})
	if err != nil {
		t.Fatalf("sendMessage: %v", err)
	}
	if len(rt.requests) != 1 {
		t.Fatalf("got %d requests, want 1", len(rt.requests))
	}
	req := rt.requests[0]
	if req.Method != http.MethodPost {
		t.Errorf("method = %s, want POST", req.Method)
	}
	if want := "/api/v9/channels/123456789012345678/messages"; req.URL.Path != want {
		t.Errorf("path = %s, want %s", req.URL.Path, want)
	}
}

func TestSendMessageRejectsEmptyChatID(t *testing.T) {
	dc, rt := newTestChannel(t)

	err := dc.sendMessage(channel.OutboundMessage{Channel: "discord", Text: "hello"})
	if !errors.Is(err, errEmptyChatID) {
		t.Fatalf("err = %v, want errEmptyChatID", err)
	}
	if len(rt.requests) != 0 {
		t.Errorf("got %d requests to %s, want none", len(rt.requests), rt.requests[0].URL.Path)
	}
}

type staticTransport struct {
	status int
	body   string
	err    error
	calls  int
}

func (st *staticTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	st.calls++
	if st.err != nil {
		return nil, st.err
	}
	return &http.Response{
		StatusCode: st.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(st.body)),
		Request:    req,
	}, nil
}

type capturingBus struct {
	published []*eventbus.Event
}

func (cb *capturingBus) Publish(_ context.Context, _ string, ev *eventbus.Event) error {
	cb.published = append(cb.published, ev)
	return nil
}
func (cb *capturingBus) Subscribe(context.Context, string) (<-chan *eventbus.Event, error) {
	return nil, nil
}
func (cb *capturingBus) Close() error { return nil }

func TestBotUsernameHandlesNilStateAndUser(t *testing.T) {
	if got := botUsername(nil); got != "unknown" {
		t.Fatalf("botUsername(nil) = %q, want unknown", got)
	}

	t.Run("populated state user avoids REST call", func(t *testing.T) {
		dg, _ := discordgo.New("Bot test-token")
		tr := &staticTransport{status: http.StatusOK, body: `{"id":"1","username":"rest-bot"}`}
		dg.Client = &http.Client{Transport: tr}
		dg.State.User = &discordgo.User{ID: "1", Username: "ready-bot"}

		if got := botUsername(dg); got != "ready-bot" {
			t.Fatalf("botUsername() = %q, want ready-bot", got)
		}
		if tr.calls != 0 {
			t.Errorf("expected 0 REST calls when State.User is populated, got %d", tr.calls)
		}
	})

	t.Run("nil state user falls back to @me REST lookup", func(t *testing.T) {
		dg, _ := discordgo.New("Bot test-token")
		tr := &staticTransport{status: http.StatusOK, body: `{"id":"1","username":"rest-bot"}`}
		dg.Client = &http.Client{Transport: tr}
		dg.State.User = nil

		if got := botUsername(dg); got != "rest-bot" {
			t.Fatalf("botUsername() = %q, want rest-bot", got)
		}
		if tr.calls != 1 {
			t.Errorf("expected 1 REST call, got %d", tr.calls)
		}
	})

	t.Run("nil state and failing REST returns unknown without panicking", func(t *testing.T) {
		dg, _ := discordgo.New("Bot test-token")
		dg.State = nil
		dg.Client = &http.Client{Transport: &staticTransport{err: errors.New("network down")}}

		if got := botUsername(dg); got != "unknown" {
			t.Fatalf("botUsername() = %q, want unknown", got)
		}
	})
}

func TestMessageCreateHandlesNilStateUser(t *testing.T) {
	bus := &capturingBus{}
	dg, _ := discordgo.New("Bot test-token")
	dg.State.User = nil

	dc := &DiscordChannel{
		BaseChannel: channel.BaseChannel{
			ChannelType:  "discord",
			InstanceName: "agent-1",
			EventBus:     bus,
		},
		session: dg,
		log:     logr.Discard(),
	}

	// Nil message, nil State, nil State.User, and bot messages must never panic.
	dc.messageCreate(dg, nil)
	dc.messageCreate(&discordgo.Session{}, &discordgo.MessageCreate{
		Message: &discordgo.Message{
			ID:        "m1",
			ChannelID: "c1",
			Content:   "from bot",
			Author:    &discordgo.User{ID: "b1", Username: "bot", Bot: true},
		},
	})
	if len(bus.published) != 0 {
		t.Fatalf("bot message should have been ignored, got %d published", len(bus.published))
	}

	// Human message while State.User is still nil must be published without panicking.
	dc.messageCreate(dg, &discordgo.MessageCreate{
		Message: &discordgo.Message{
			ID:        "m2",
			ChannelID: "c1",
			Content:   "hello",
			Author:    &discordgo.User{ID: "u1", Username: "alice"},
		},
	})
	if len(bus.published) != 1 {
		t.Fatalf("expected 1 published inbound message, got %d", len(bus.published))
	}
}
