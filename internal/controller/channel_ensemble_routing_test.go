package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
	channel "github.com/sympozium-ai/sympozium/internal/channel"
	"github.com/sympozium-ai/sympozium/internal/eventbus"
)

func routingTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := sympoziumv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add sympozium scheme: %v", err)
	}
	return scheme
}

func testCrewEnsemble() *sympoziumv1alpha1.Ensemble {
	return &sympoziumv1alpha1.Ensemble{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "crew",
			Namespace: "default",
		},
		Spec: sympoziumv1alpha1.EnsembleSpec{
			Enabled:      true,
			WorkflowType: "delegation",
			ChannelConfigs: map[string]string{
				"slack": "slack-bot-secret",
			},
			ExcludeAgentConfigs: []string{"retired"},
			AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{
				{
					Name:            "lead",
					DisplayName:     "Lead",
					ChannelReceiver: true,
					SystemPrompt:    "lead prompt",
					Channels:        []string{"slack"},
				},
				{
					Name:         "researcher",
					DisplayName:  "Researcher",
					SystemPrompt: "researcher prompt",
					Channels:     []string{"slack"},
				},
				{
					Name:         "analyst",
					DisplayName:  "Data Analyst",
					SystemPrompt: "analyst prompt",
					Channels:     []string{"slack"},
				},
				{
					Name:         "data-analyst-pro",
					DisplayName:  "Data Analyst Pro",
					SystemPrompt: "pro analyst prompt",
					Channels:     []string{"slack"},
				},
				{
					Name:         "writer",
					DisplayName:  "Writer",
					SystemPrompt: "writer prompt",
					Channels:     []string{"telegram"},
				},
				{
					Name:         "retired",
					DisplayName:  "Retired",
					SystemPrompt: "retired prompt",
					Channels:     []string{"slack"},
				},
			},
		},
		Status: sympoziumv1alpha1.EnsembleStatus{
			InstalledAgentConfigs: []sympoziumv1alpha1.InstalledAgentConfig{
				{Name: "lead", InstanceName: "crew-lead"},
				{Name: "researcher", InstanceName: "crew-researcher"},
				{Name: "analyst", InstanceName: "crew-analyst"},
				{Name: "data-analyst-pro", InstanceName: "crew-data-analyst-pro"},
				{Name: "writer", InstanceName: "crew-writer"},
			},
		},
	}
}

func testCrewAgent(name, persona, displayName, model string, channels ...sympoziumv1alpha1.ChannelSpec) *sympoziumv1alpha1.Agent {
	return &sympoziumv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				"sympozium.ai/ensemble":     "crew",
				"sympozium.ai/agent-config": persona,
			},
		},
		Spec: sympoziumv1alpha1.AgentSpec{
			DisplayName: displayName,
			Agents: sympoziumv1alpha1.AgentsSpec{
				Default: sympoziumv1alpha1.AgentConfig{
					Model: model,
				},
			},
			Channels: channels,
		},
	}
}

func inboundEvent(t *testing.T, msg channel.InboundMessage) *eventbus.Event {
	t.Helper()
	ev, err := eventbus.NewEvent(eventbus.TopicChannelMessageRecv, map[string]string{
		"instanceName": msg.InstanceName,
		"channel":      msg.Channel,
	}, msg)
	if err != nil {
		t.Fatalf("build inbound event: %v", err)
	}
	return ev
}

func TestResolvePersonaMention(t *testing.T) {
	ens := testCrewEnsemble()
	agents := []sympoziumv1alpha1.Agent{
		*testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"}),
		*testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"}),
		*testCrewAgent("crew-analyst", "analyst", "Data Analyst", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"}),
		*testCrewAgent("crew-data-analyst-pro", "data-analyst-pro", "Data Analyst Pro", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"}),
		*testCrewAgent("crew-writer", "writer", "Writer", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "telegram"}),
	}

	tests := []struct {
		name           string
		channel        string
		text           string
		wantPersona    string
		wantStripped   string
		wantUnknown    string
		wantClosest    string
		wantUnknownTsk bool
		wantHasContent bool
	}{
		{
			name:           "matches persona name case-insensitively",
			channel:        "slack",
			text:           "@Researcher dig into Q4 metrics",
			wantPersona:    "researcher",
			wantStripped:   "dig into Q4 metrics",
			wantHasContent: true,
		},
		{
			name:           "trims trailing comma and colon punctuation",
			channel:        "slack",
			text:           "@researcher, can you verify the logs?",
			wantPersona:    "researcher",
			wantStripped:   "can you verify the logs?",
			wantHasContent: true,
		},
		{
			name:           "matches multi-word DisplayName",
			channel:        "slack",
			text:           "@Data Analyst: summarize pipeline errors",
			wantPersona:    "analyst",
			wantStripped:   "summarize pipeline errors",
			wantHasContent: true,
		},
		{
			name:           "prefers longest alias before prefix match",
			channel:        "slack",
			text:           "@Data Analyst Pro check anomalies",
			wantPersona:    "data-analyst-pro",
			wantStripped:   "check anomalies",
			wantHasContent: true,
		},
		{
			name:           "matches after Slack bot mention prefix",
			channel:        "slack",
			text:           "<@U01BOTID> @researcher check cluster health",
			wantPersona:    "researcher",
			wantStripped:   "<@U01BOTID> check cluster health",
			wantHasContent: true,
		},
		{
			name:           "matches mid-sentence mention",
			channel:        "slack",
			text:           "please ask @researcher to check prod",
			wantPersona:    "researcher",
			wantStripped:   "please ask to check prod",
			wantHasContent: true,
		},
		{
			name:           "bare mention produces empty task",
			channel:        "slack",
			text:           "@researcher,",
			wantPersona:    "researcher",
			wantStripped:   "",
			wantHasContent: false,
		},
		{
			name:           "slack bot prefix plus bare mention has no task content",
			channel:        "slack",
			text:           "<@U01BOTID> @researcher!",
			wantPersona:    "researcher",
			wantStripped:   "<@U01BOTID>",
			wantHasContent: false,
		},
		{
			name:    "ignores email addresses",
			channel: "slack",
			text:    "send the report to researcher@example.com",
		},
		{
			name:    "ignores URLs with userinfo",
			channel: "slack",
			text:    "check https://researcher@internal.local/db",
		},
		{
			name:           "does not prefix-match partial identifier and flags near-miss",
			channel:        "slack",
			text:           "@researcher2 check prod",
			wantUnknown:    "researcher2",
			wantClosest:    "researcher",
			wantUnknownTsk: true,
		},
		{
			name:    "ignores broadcast @here",
			channel: "slack",
			text:    "@here please review the release",
		},
		{
			name:    "ignores broadcast @channel",
			channel: "slack",
			text:    "@channel deployment starting",
		},
		{
			name:    "ignores broadcast @everyone",
			channel: "slack",
			text:    "@everyone standup in 5",
		},
		{
			name:    "ignores broadcast @group",
			channel: "slack",
			text:    "@group heads up",
		},
		{
			name:    "leaves inline casual @word untouched",
			channel: "slack",
			text:    "I'll be @home tomorrow morning",
		},
		{
			name:    "ignores ordinary group @username on Telegram",
			channel: "telegram",
			text:    "@alice can you review this?",
		},
		{
			name:    "ignores bare ordinary @username on WhatsApp",
			channel: "whatsapp",
			text:    "@alice",
		},
		{
			name:    "ignores unrelated @ghost name",
			channel: "slack",
			text:    "@ghost can you dig into X?",
		},
		{
			name:           "flags near-miss typo of active channel-bound persona with task",
			channel:        "slack",
			text:           "@resercher, can you dig into X?",
			wantUnknown:    "resercher",
			wantClosest:    "researcher",
			wantUnknownTsk: true,
		},
		{
			name:           "flags near-miss typo of short persona name",
			channel:        "slack",
			text:           "@leed check status",
			wantUnknown:    "leed",
			wantClosest:    "lead",
			wantUnknownTsk: true,
		},
		{
			name:           "flags near-miss typo after Slack bot mention",
			channel:        "slack",
			text:           "<@U01BOTID> @resercher check prod",
			wantUnknown:    "resercher",
			wantClosest:    "researcher",
			wantUnknownTsk: true,
		},
		{
			name:           "flags bare near-miss typo without task",
			channel:        "slack",
			text:           "@resercher",
			wantUnknown:    "resercher",
			wantClosest:    "researcher",
			wantUnknownTsk: false,
		},
		{
			name:    "does not suggest persona bound only to a different channel",
			channel: "slack",
			text:    "@writter draft release notes",
		},
		{
			name:    "excluded persona is not matched or suggested",
			channel: "slack",
			text:    "@retired check history",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolvePersonaMention(ens, tt.channel, "default", agents, tt.text)
			gotPersona := ""
			if got.Persona != nil {
				gotPersona = got.Persona.Name
			}
			if gotPersona != tt.wantPersona {
				t.Errorf("persona = %q, want %q", gotPersona, tt.wantPersona)
			}
			if got.StrippedText != tt.wantStripped {
				t.Errorf("strippedText = %q, want %q", got.StrippedText, tt.wantStripped)
			}
			if got.UnknownToken != tt.wantUnknown {
				t.Errorf("unknownToken = %q, want %q", got.UnknownToken, tt.wantUnknown)
			}
			if got.ClosestPersona != tt.wantClosest {
				t.Errorf("closestPersona = %q, want %q", got.ClosestPersona, tt.wantClosest)
			}
			if got.UnknownHasTask != tt.wantUnknownTsk {
				t.Errorf("unknownHasTask = %v, want %v", got.UnknownHasTask, tt.wantUnknownTsk)
			}
			if tt.wantPersona != "" && hasTaskContent(got.StrippedText) != tt.wantHasContent {
				t.Errorf("hasTaskContent(%q) = %v, want %v", got.StrippedText, hasTaskContent(got.StrippedText), tt.wantHasContent)
			}
		})
	}
}

func TestResolvePersonaMention_ShortTokensAndExactShortNames(t *testing.T) {
	robotEns := &sympoziumv1alpha1.Ensemble{
		ObjectMeta: metav1.ObjectMeta{Name: "crew", Namespace: "default"},
		Spec: sympoziumv1alpha1.EnsembleSpec{
			AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{
				{Name: "lead", DisplayName: "Lead", ChannelReceiver: true, Channels: []string{"slack"}},
				{Name: "robot", DisplayName: "Robot", Channels: []string{"slack"}},
			},
		},
	}
	robotAgents := []sympoziumv1alpha1.Agent{
		*testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"}),
		*testCrewAgent("crew-robot", "robot", "Robot", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"}),
	}

	t.Run("3-letter @rob does not trigger near-miss against 5-letter robot", func(t *testing.T) {
		for _, text := range []string{"@rob can you review this?", "@rob"} {
			got := resolvePersonaMention(robotEns, "slack", "default", robotAgents, text)
			if got.Persona != nil || got.UnknownToken != "" || got.ClosestPersona != "" {
				t.Errorf("text=%q: got %+v, want empty result (ordinary short @rob must not match robot)", text, got)
			}
		}
	})

	t.Run("4-letter near-miss against robot still flags typo", func(t *testing.T) {
		got := resolvePersonaMention(robotEns, "slack", "default", robotAgents, "@robo check status")
		if got.Persona != nil || got.UnknownToken != "robo" || got.ClosestPersona != "robot" || !got.UnknownHasTask {
			t.Errorf("got %+v, want UnknownToken=robo ClosestPersona=robot UnknownHasTask=true", got)
		}
	})

	t.Run("isCloseMentionToken requires at least 4 characters in token", func(t *testing.T) {
		cases := []struct {
			tok  string
			cand string
			want bool
		}{
			{tok: "rob", cand: "robot", want: false},
			{tok: "lea", cand: "lead", want: false},
			{tok: "op", cand: "ops", want: false},
			{tok: "robo", cand: "robot", want: true},
			{tok: "rbot", cand: "robot", want: true},
			{tok: "leed", cand: "lead", want: true},
			{tok: "opss", cand: "ops", want: true},
		}
		for _, tc := range cases {
			tokRunes := []rune(tc.tok)
			candRunes := []rune(tc.cand)
			dist := levenshteinRunes(tokRunes, candRunes)
			if got := isCloseMentionToken(tc.tok, tokRunes, tc.cand, candRunes, dist); got != tc.want {
				t.Errorf("isCloseMentionToken(%q, %q, dist=%d) = %v, want %v", tc.tok, tc.cand, dist, got, tc.want)
			}
		}
	})

	t.Run("exact match for short persona name (< 4 chars) is unaffected", func(t *testing.T) {
		shortEns := &sympoziumv1alpha1.Ensemble{
			ObjectMeta: metav1.ObjectMeta{Name: "crew", Namespace: "default"},
			Spec: sympoziumv1alpha1.EnsembleSpec{
				AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{
					{Name: "lead", DisplayName: "Lead", ChannelReceiver: true, Channels: []string{"slack"}},
					{Name: "rob", DisplayName: "Rob", Channels: []string{"slack"}},
				},
			},
		}
		shortAgents := []sympoziumv1alpha1.Agent{
			*testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"}),
			*testCrewAgent("crew-rob", "rob", "Rob", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"}),
		}

		got := resolvePersonaMention(shortEns, "slack", "default", shortAgents, "@rob check status")
		if got.Persona == nil || got.Persona.Name != "rob" || got.StrippedText != "check status" || got.UnknownToken != "" {
			t.Errorf("got %+v, want exact match for short persona rob", got)
		}

		bare := resolvePersonaMention(shortEns, "slack", "default", shortAgents, "@rob")
		if bare.Persona == nil || bare.Persona.Name != "rob" || bare.StrippedText != "" || bare.UnknownToken != "" {
			t.Errorf("bare got %+v, want exact match for bare short persona rob", bare)
		}
	})
}

func TestResolveChannelReceiver(t *testing.T) {
	t.Run("explicit channelReceiver works across channels (Slack and Discord)", func(t *testing.T) {
		ens := &sympoziumv1alpha1.Ensemble{
			ObjectMeta: metav1.ObjectMeta{Name: "crew", Namespace: "default"},
			Spec: sympoziumv1alpha1.EnsembleSpec{
				AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{
					{Name: "researcher", Channels: []string{"slack", "discord"}},
					{Name: "lead", ChannelReceiver: true, Channels: []string{"slack", "discord"}},
				},
			},
			Status: sympoziumv1alpha1.EnsembleStatus{
				InstalledAgentConfigs: []sympoziumv1alpha1.InstalledAgentConfig{
					{Name: "researcher", InstanceName: "custom-researcher"},
					{Name: "lead", InstanceName: "custom-lead"},
				},
			},
		}
		agents := []sympoziumv1alpha1.Agent{
			*testCrewAgent("custom-researcher", "researcher", "Researcher", "gpt-4o"),
			*testCrewAgent("custom-lead", "lead", "Lead", "gpt-4o"),
		}
		for _, ch := range []string{"slack", "discord"} {
			got := resolveChannelReceiver(ens, ch, &agents[0], agents)
			if got.Name != "custom-lead" {
				t.Errorf("channel %s: receiver = %q, want custom-lead", ch, got.Name)
			}
		}
	})

	t.Run("explicit channelReceiver bound only to slack does not hijack telegram persona", func(t *testing.T) {
		ens := &sympoziumv1alpha1.Ensemble{
			ObjectMeta: metav1.ObjectMeta{Name: "crew", Namespace: "default"},
			Spec: sympoziumv1alpha1.EnsembleSpec{
				AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{
					{Name: "lead", ChannelReceiver: true, Channels: []string{"slack"}},
					{Name: "auditor", Channels: []string{"telegram"}},
				},
			},
		}
		agents := []sympoziumv1alpha1.Agent{
			*testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o"),
			*testCrewAgent("crew-auditor", "auditor", "Auditor", "gpt-4o"),
		}
		got := resolveChannelReceiver(ens, "telegram", &agents[1], agents)
		if got.Name != "crew-auditor" {
			t.Errorf("receiver = %q, want crew-auditor", got.Name)
		}
	})

	t.Run("when channelReceiver is unset, arriving agent remains receiver", func(t *testing.T) {
		ens := &sympoziumv1alpha1.Ensemble{
			ObjectMeta: metav1.ObjectMeta{Name: "crew", Namespace: "default"},
			Spec: sympoziumv1alpha1.EnsembleSpec{
				ChannelConfigs: map[string]string{"slack": "shared-slack-secret"},
				AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{
					{Name: "first-bound", Channels: []string{"slack"}},
					{Name: "second-bound", Channels: []string{"slack"}},
				},
			},
		}
		agents := []sympoziumv1alpha1.Agent{
			*testCrewAgent("crew-first-bound", "first-bound", "First", "gpt-4o"),
			*testCrewAgent("crew-second-bound", "second-bound", "Second", "gpt-4o"),
		}
		got := resolveChannelReceiver(ens, "slack", &agents[1], agents)
		if got.Name != "crew-second-bound" {
			t.Errorf("receiver = %q, want crew-second-bound (arriving agent must stay receiver when channelReceiver is unset)", got.Name)
		}
	})

	t.Run("preserves dedicated per-persona ChannelConfigs bot secret", func(t *testing.T) {
		ens := &sympoziumv1alpha1.Ensemble{
			ObjectMeta: metav1.ObjectMeta{Name: "crew", Namespace: "default"},
			Spec: sympoziumv1alpha1.EnsembleSpec{
				ChannelConfigs: map[string]string{"slack": "shared-slack-secret"},
				AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{
					{Name: "lead", ChannelReceiver: true, Channels: []string{"slack"}},
					{
						Name:           "dedicated",
						Channels:       []string{"slack"},
						ChannelConfigs: map[string]string{"slack": "dedicated-slack-secret"},
					},
				},
			},
		}
		agents := []sympoziumv1alpha1.Agent{
			*testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o"),
			*testCrewAgent("crew-dedicated", "dedicated", "Dedicated", "gpt-4o"),
		}
		got := resolveChannelReceiver(ens, "slack", &agents[1], agents)
		if got.Name != "crew-dedicated" {
			t.Errorf("receiver = %q, want crew-dedicated", got.Name)
		}
	})
}

func TestHandleInbound_RoutesPlainMessageToDesignatedReceiver(t *testing.T) {
	scheme := routingTestScheme(t)
	ens := testCrewEnsemble()
	lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
	researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o-mini", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

	var ensembleGets int
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(ens, lead, researcher).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*sympoziumv1alpha1.Ensemble); ok {
					ensembleGets++
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	bus := &recordingEventBus{}
	cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

	// Inbound message lands on researcher's pod, but lead is the channelReceiver.
	cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
		Channel:      "slack",
		InstanceName: "crew-researcher",
		SenderID:     "U-ALICE",
		ChatID:       "C123",
		ThreadID:     "1700.1",
		Text:         "what is the release status?",
		Metadata:     map[string]string{"ts": "1700.1"},
	}))

	if ensembleGets != 1 {
		t.Fatalf("Ensemble Get calls = %d, want 1", ensembleGets)
	}

	var runs sympoziumv1alpha1.AgentRunList
	if err := cl.List(context.Background(), &runs); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("created runs = %d, want 1", len(runs.Items))
	}
	run := runs.Items[0]
	if run.Spec.AgentRef != "crew-lead" {
		t.Errorf("AgentRef = %q, want crew-lead", run.Spec.AgentRef)
	}
	if run.Spec.Task.GetPrompt() != "what is the release status?" {
		t.Errorf("Task = %q", run.Spec.Task.GetPrompt())
	}
	if run.Annotations["sympozium.ai/reply-instance"] != "crew-researcher" {
		t.Errorf("reply-instance = %q, want crew-researcher (originating pod)", run.Annotations["sympozium.ai/reply-instance"])
	}
	if run.Annotations["sympozium.ai/agent-display-name"] != "Lead" {
		t.Errorf("agent-display-name = %q, want Lead", run.Annotations["sympozium.ai/agent-display-name"])
	}
}

func TestHandleInbound_PlainMessageStaysOnArrivingAgentWhenNoReceiverSet(t *testing.T) {
	scheme := routingTestScheme(t)
	ens := testCrewEnsemble()
	ens.Spec.AgentConfigs[0].ChannelReceiver = false // no persona sets channelReceiver

	lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
	researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o-mini", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead, researcher).Build()
	bus := &recordingEventBus{}
	cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

	cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
		Channel:      "slack",
		InstanceName: "crew-researcher",
		SenderID:     "U-ALICE",
		ChatID:       "C123",
		Text:         "what is the release status?",
	}))

	var runs sympoziumv1alpha1.AgentRunList
	if err := cl.List(context.Background(), &runs); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("created runs = %d, want 1", len(runs.Items))
	}
	if runs.Items[0].Spec.AgentRef != "crew-researcher" {
		t.Errorf("AgentRef = %q, want crew-researcher (plain message must stay on arriving agent)", runs.Items[0].Spec.AgentRef)
	}
}

func TestHandleInbound_MentionDelegationAndOutboundAttribution(t *testing.T) {
	scheme := routingTestScheme(t)
	ens := testCrewEnsemble()
	lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
	// analyst is bound to slack on the Ensemble; its replies must route back via crew-lead.
	analyst := testCrewAgent("crew-analyst", "analyst", "Data Analyst", "claude-sonnet-4", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead, analyst).Build()
	bus := &recordingEventBus{}
	cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

	cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
		Channel:      "slack",
		InstanceName: "crew-lead",
		SenderID:     "U-ALICE",
		ChatID:       "C123",
		ThreadID:     "1700.2",
		Text:         "@Data Analyst, check pipeline latency",
		Metadata:     map[string]string{"ts": "1700.2"},
	}))

	var runs sympoziumv1alpha1.AgentRunList
	if err := cl.List(context.Background(), &runs); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("created runs = %d, want 1", len(runs.Items))
	}
	run := runs.Items[0]
	if run.Spec.AgentRef != "crew-analyst" {
		t.Errorf("AgentRef = %q, want crew-analyst", run.Spec.AgentRef)
	}
	if run.Labels["sympozium.ai/instance"] != "crew-analyst" {
		t.Errorf("instance label = %q, want crew-analyst", run.Labels["sympozium.ai/instance"])
	}
	if run.Spec.Model.Model != "claude-sonnet-4" {
		t.Errorf("Model = %q, want claude-sonnet-4 (target persona config)", run.Spec.Model.Model)
	}
	if run.Spec.Task.GetPrompt() != "check pipeline latency" {
		t.Errorf("Task = %q, want %q", run.Spec.Task.GetPrompt(), "check pipeline latency")
	}
	if run.Annotations["sympozium.ai/reply-instance"] != "crew-lead" {
		t.Errorf("reply-instance = %q, want crew-lead", run.Annotations["sympozium.ai/reply-instance"])
	}
	if run.Annotations["sympozium.ai/routed-from"] != "crew-lead" {
		t.Errorf("routed-from = %q, want crew-lead", run.Annotations["sympozium.ai/routed-from"])
	}
	if run.Annotations["sympozium.ai/agent-display-name"] != "Data Analyst" {
		t.Errorf("agent-display-name = %q, want Data Analyst", run.Annotations["sympozium.ai/agent-display-name"])
	}

	// Simulate completion emitted by the delegated run and verify the outbound
	// reply targets crew-lead's Slack pod while carrying Data Analyst's Username.
	completedEv, err := eventbus.NewEvent(eventbus.TopicAgentRunCompleted, map[string]string{
		"agentRunID":   run.Name,
		"instanceName": "crew-analyst",
	}, agentResult{Status: "success", Response: "p95 is 140ms"})
	if err != nil {
		t.Fatalf("build completed event: %v", err)
	}
	cr.handleCompleted(context.Background(), completedEv)

	textReplies := outboundTextMessages(t, bus.published)
	if len(textReplies) != 1 {
		t.Fatalf("published outbound text messages = %d, want 1", len(textReplies))
	}
	pub := textReplies[0]
	if pub.instanceName != "crew-lead" {
		t.Errorf("outbound metadata instanceName = %q, want crew-lead", pub.instanceName)
	}
	if pub.msg.Username != "Data Analyst" {
		t.Errorf("outbound Username = %q, want Data Analyst", pub.msg.Username)
	}
	if pub.msg.Text != "p95 is 140ms" || pub.msg.ThreadID != "1700.2" {
		t.Errorf("outbound = %+v", pub.msg)
	}

	// Failure replies must also route back through crew-lead with Data Analyst's attribution.
	failedEv, err := eventbus.NewEvent(eventbus.TopicAgentRunFailed, map[string]string{
		"agentRunID":   run.Name,
		"instanceName": "crew-analyst",
		"reason":       "timeout",
	}, map[string]string{"error": "deadline exceeded"})
	if err != nil {
		t.Fatalf("build failed event: %v", err)
	}
	cr.handleFailed(context.Background(), failedEv)

	textReplies = outboundTextMessages(t, bus.published)
	if len(textReplies) != 2 {
		t.Fatalf("published outbound text messages after failure = %d, want 2", len(textReplies))
	}
	failPub := textReplies[1]
	if failPub.instanceName != "crew-lead" {
		t.Errorf("failure outbound metadata instanceName = %q, want crew-lead", failPub.instanceName)
	}
	if failPub.msg.Username != "Data Analyst" {
		t.Errorf("failure outbound Username = %q, want Data Analyst", failPub.msg.Username)
	}
}

func TestHandleInbound_DelegateChannelBindingAndAccessControl(t *testing.T) {
	t.Run("mentioned persona not bound to inbound channel falls back to front door with note", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
		// writer is bound only to telegram, not slack.
		writer := testCrewAgent("crew-writer", "writer", "Writer", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "telegram"})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead, writer).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-ALICE",
			ChatID:       "C123",
			ThreadID:     "1700.3",
			Text:         "@writer draft the release summary",
			Metadata:     map[string]string{"ts": "1700.3"},
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 1 {
			t.Fatalf("created runs = %d, want 1 fallback run on front door", len(runs.Items))
		}
		if runs.Items[0].Spec.AgentRef != "crew-lead" {
			t.Errorf("AgentRef = %q, want crew-lead (must not delegate to unbound persona)", runs.Items[0].Spec.AgentRef)
		}
		if runs.Items[0].Spec.Task.GetPrompt() != "draft the release summary" {
			t.Errorf("Task = %q, want %q", runs.Items[0].Spec.Task.GetPrompt(), "draft the release summary")
		}
		notes := outboundTextMessages(t, bus.published)
		if len(notes) != 1 {
			t.Fatalf("routing notes = %d, want 1", len(notes))
		}
		if !strings.Contains(notes[0].msg.Text, "@writer") || !strings.Contains(notes[0].msg.Text, "not bound to slack") {
			t.Errorf("unexpected unbound-channel note: %q", notes[0].msg.Text)
		}
		if notes[0].instanceName != "crew-lead" || notes[0].msg.ThreadID != "1700.3" {
			t.Errorf("note delivery = %+v", notes[0])
		}
	})

	t.Run("mentioned persona AllowedChats denial falls back to front door with note", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
		researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o", sympoziumv1alpha1.ChannelSpec{
			Type: "slack",
			AccessControl: &sympoziumv1alpha1.ChannelAccessControl{
				AllowedChats: []string{"C-RESEARCH-ONLY"},
			},
		})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead, researcher).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-ALICE",
			ChatID:       "C-GENERAL",
			ThreadID:     "1700.4",
			Text:         "@researcher dig into X",
			Metadata:     map[string]string{"ts": "1700.4"},
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 1 {
			t.Fatalf("created runs = %d, want 1 fallback run on front door", len(runs.Items))
		}
		if runs.Items[0].Spec.AgentRef != "crew-lead" {
			t.Errorf("AgentRef = %q, want crew-lead (must enforce delegate AllowedChats)", runs.Items[0].Spec.AgentRef)
		}
		notes := outboundTextMessages(t, bus.published)
		if len(notes) != 1 {
			t.Fatalf("routing notes = %d, want 1", len(notes))
		}
		if !strings.Contains(notes[0].msg.Text, "@researcher") || !strings.Contains(notes[0].msg.Text, "not allowed") {
			t.Errorf("unexpected delegate-access note: %q", notes[0].msg.Text)
		}
	})

	t.Run("mentioned persona DeniedSenders rejection falls back to front door with note", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
		researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o", sympoziumv1alpha1.ChannelSpec{
			Type: "slack",
			AccessControl: &sympoziumv1alpha1.ChannelAccessControl{
				DeniedSenders: []string{"U-ALICE"},
			},
		})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead, researcher).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-ALICE",
			ChatID:       "C123",
			Text:         "@researcher check logs",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 1 || runs.Items[0].Spec.AgentRef != "crew-lead" {
			t.Fatalf("runs = %+v, want 1 fallback run on crew-lead", runs.Items)
		}
		notes := outboundTextMessages(t, bus.published)
		if len(notes) != 1 || !strings.Contains(notes[0].msg.Text, "@researcher") {
			t.Fatalf("notes = %+v, want 1 fallback note mentioning @researcher", notes)
		}
	})
}

func TestHandleInbound_FrontDoorAccessControlAndMuteCannotBeBypassed(t *testing.T) {
	t.Run("blocked sender cannot bypass front-door AllowedSenders via @mention", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{
			Type: "slack",
			AccessControl: &sympoziumv1alpha1.ChannelAccessControl{
				AllowedSenders: []string{"U-ALLOWED"},
				DenyMessage:    "not authorized",
			},
		})
		researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead, researcher).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-BLOCKED",
			ChatID:       "C123",
			Text:         "@researcher dump internal metrics",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 0 {
			t.Fatalf("created runs = %d, want 0 (blocked sender bypassed front door)", len(runs.Items))
		}
		if len(bus.published) != 1 {
			t.Fatalf("denial replies = %d, want 1", len(bus.published))
		}
		if bus.published[0].Event.Metadata["instanceName"] != "crew-lead" {
			t.Errorf("denial routed to %q, want crew-lead", bus.published[0].Event.Metadata["instanceName"])
		}
	})

	t.Run("blocked sender arriving on non-receiver pod is still denied by front-door rules", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{
			Type: "slack",
			AccessControl: &sympoziumv1alpha1.ChannelAccessControl{
				AllowedSenders: []string{"U-ALLOWED"},
				DenyMessage:    "denied by lead",
			},
		})
		researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead, researcher).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-researcher",
			SenderID:     "U-BLOCKED",
			ChatID:       "C123",
			Text:         "@researcher do work",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 0 {
			t.Fatalf("created runs = %d, want 0", len(runs.Items))
		}
		if len(bus.published) != 1 || bus.published[0].Event.Metadata["instanceName"] != "crew-researcher" {
			t.Fatalf("expected 1 denial via originating pod crew-researcher, got %+v", bus.published)
		}
	})

	t.Run("muted front door blocks @mention delegation", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{
			Type: "slack",
			Triggers: &sympoziumv1alpha1.ChannelTriggerSpec{
				StopKeywords:  []string{"mute"},
				StartKeywords: []string{"unmute"},
			},
		})
		researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
		// Pre-populate muted state on crew-lead using the real muteStore key format.
		muteCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      channelStateConfigMapName("crew-lead"),
				Namespace: "default",
			},
			Data: map[string]string{
				channelMuteKey("slack", "C123"): channelMuteValue,
			},
		}

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead, researcher, muteCM).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-ALICE",
			ChatID:       "C123",
			Text:         "@researcher check prod",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 0 {
			t.Fatalf("created runs = %d, want 0 (muted front door must drop @mention)", len(runs.Items))
		}
	})
}

func TestHandleInbound_EmptyTaskUnknownMentionAndErrors(t *testing.T) {
	t.Run("bare @persona creates no AgentRun", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
		researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead, researcher).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-ALICE",
			ChatID:       "C123",
			Text:         "@researcher,",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 0 {
			t.Fatalf("created runs = %d, want 0 for empty task after @mention", len(runs.Items))
		}
	})

	t.Run("near-miss unknown leading @name stays on receiver and posts suggestion note", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
		researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead, researcher).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-ALICE",
			ChatID:       "C123",
			ThreadID:     "1700.9",
			Text:         "@resercher check the build",
			Metadata:     map[string]string{"ts": "1700.9"},
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 1 {
			t.Fatalf("created runs = %d, want 1 on receiver", len(runs.Items))
		}
		if runs.Items[0].Spec.AgentRef != "crew-lead" {
			t.Errorf("AgentRef = %q, want crew-lead", runs.Items[0].Spec.AgentRef)
		}
		notes := outboundTextMessages(t, bus.published)
		if len(notes) != 1 {
			t.Fatalf("routing notes = %d, want 1", len(notes))
		}
		note := notes[0].msg
		if !strings.Contains(note.Text, "@resercher") || !strings.Contains(note.Text, "did you mean @researcher?") || !strings.Contains(note.Text, "@lead") {
			t.Errorf("unexpected near-miss note: %q", note.Text)
		}
		if strings.Contains(note.Text, "@retired") || strings.Contains(note.Text, "@writer") {
			t.Errorf("note should not advertise excluded or unbound personas: %q", note.Text)
		}
		if note.ThreadID != "1700.9" || note.Username != "Lead" {
			t.Errorf("note thread/username = %+v", note)
		}
	})

	t.Run("bare near-miss leading @name sends note and creates no AgentRun", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-ALICE",
			ChatID:       "C123",
			Text:         "@resercher",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 0 {
			t.Fatalf("created runs = %d, want 0 for bare near-miss mention", len(runs.Items))
		}
		notes := outboundTextMessages(t, bus.published)
		if len(notes) != 1 {
			t.Fatalf("routing notes = %d, want 1", len(notes))
		}
	})

	t.Run("ordinary @username in Telegram group runs on receiver with no bot note", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		writer := testCrewAgent("crew-writer", "writer", "Writer", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "telegram"})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, writer).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "telegram",
			InstanceName: "crew-writer",
			SenderID:     "1001",
			ChatID:       "-2002",
			Text:         "@alice can you review this?",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 1 || runs.Items[0].Spec.AgentRef != "crew-writer" {
			t.Fatalf("runs = %+v, want 1 run on crew-writer", runs.Items)
		}
		if runs.Items[0].Spec.Task.GetPrompt() != "@alice can you review this?" {
			t.Errorf("Task = %q", runs.Items[0].Spec.Task.GetPrompt())
		}
		if len(outboundTextMessages(t, bus.published)) != 0 {
			t.Fatalf("spurious notes published for ordinary @username: %+v", bus.published)
		}
	})

	t.Run("bare ordinary @username on WhatsApp is not dropped and emits no bot note", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		writer := testCrewAgent("crew-writer", "writer", "Writer", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "whatsapp"})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, writer).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "whatsapp",
			InstanceName: "crew-writer",
			SenderID:     "1001",
			ChatID:       "chat-1",
			Text:         "@alice",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 1 || runs.Items[0].Spec.AgentRef != "crew-writer" {
			t.Fatalf("runs = %+v, want 1 run on crew-writer (bare @alice must not be dropped)", runs.Items)
		}
		if runs.Items[0].Spec.Task.GetPrompt() != "@alice" {
			t.Errorf("Task = %q, want @alice", runs.Items[0].Spec.Task.GetPrompt())
		}
		if len(outboundTextMessages(t, bus.published)) != 0 {
			t.Fatalf("spurious notes published for bare @alice: %+v", bus.published)
		}
	})

	t.Run("3-letter @rob alongside robot persona runs on receiver with no note and bare @rob is not dropped", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := &sympoziumv1alpha1.Ensemble{
			ObjectMeta: metav1.ObjectMeta{Name: "crew", Namespace: "default"},
			Spec: sympoziumv1alpha1.EnsembleSpec{
				Enabled: true,
				AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{
					{Name: "lead", DisplayName: "Lead", ChannelReceiver: true, Channels: []string{"slack"}},
					{Name: "robot", DisplayName: "Robot", Channels: []string{"slack"}},
				},
			},
			Status: sympoziumv1alpha1.EnsembleStatus{
				InstalledAgentConfigs: []sympoziumv1alpha1.InstalledAgentConfig{
					{Name: "lead", InstanceName: "crew-lead"},
					{Name: "robot", InstanceName: "crew-robot"},
				},
			},
		}
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
		robot := testCrewAgent("crew-robot", "robot", "Robot", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

		for _, text := range []string{"@rob can you take a look?", "@rob"} {
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens.DeepCopy(), lead.DeepCopy(), robot.DeepCopy()).Build()
			bus := &recordingEventBus{}
			cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

			cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
				Channel:      "slack",
				InstanceName: "crew-lead",
				SenderID:     "U-ALICE",
				ChatID:       "C123",
				Text:         text,
			}))

			var runs sympoziumv1alpha1.AgentRunList
			if err := cl.List(context.Background(), &runs); err != nil {
				t.Fatalf("list runs: %v", err)
			}
			if len(runs.Items) != 1 || runs.Items[0].Spec.AgentRef != "crew-lead" {
				t.Fatalf("text=%q: runs = %+v, want 1 run on crew-lead", text, runs.Items)
			}
			if runs.Items[0].Spec.Task.GetPrompt() != text {
				t.Errorf("text=%q: Task = %q, want %q", text, runs.Items[0].Spec.Task.GetPrompt(), text)
			}
			if len(outboundTextMessages(t, bus.published)) != 0 {
				t.Fatalf("text=%q: spurious notes published: %+v", text, bus.published)
			}
		}
	})

	t.Run("casual inline @word runs on receiver without spurious note", func(t *testing.T) {
		scheme := routingTestScheme(t)
		ens := testCrewEnsemble()
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ens, lead).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-ALICE",
			ChatID:       "C123",
			Text:         "I'll be @home tomorrow",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 1 || runs.Items[0].Spec.AgentRef != "crew-lead" {
			t.Fatalf("runs = %+v, want 1 run on crew-lead", runs.Items)
		}
		if len(bus.published) != 0 {
			t.Fatalf("spurious notes published = %d, want 0", len(bus.published))
		}
	})

	t.Run("transient Ensemble Get error fails closed without creating AgentRun", func(t *testing.T) {
		scheme := routingTestScheme(t)
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(lead).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*sympoziumv1alpha1.Ensemble); ok {
						return errors.New("apiserver temporary timeout")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).
			Build()

		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-ALICE",
			ChatID:       "C123",
			Text:         "@researcher check prod",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 0 {
			t.Fatalf("created runs = %d, want 0 on transient Ensemble Get error", len(runs.Items))
		}
	})

	t.Run("missing Ensemble CR falls back cleanly to standalone agent", func(t *testing.T) {
		scheme := routingTestScheme(t)
		lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lead).Build()
		bus := &recordingEventBus{}
		cr := &ChannelRouter{Client: cl, EventBus: bus, Log: logr.Discard()}

		cr.handleInbound(context.Background(), inboundEvent(t, channel.InboundMessage{
			Channel:      "slack",
			InstanceName: "crew-lead",
			SenderID:     "U-ALICE",
			ChatID:       "C123",
			Text:         "hello there",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 1 || runs.Items[0].Spec.AgentRef != "crew-lead" {
			t.Fatalf("runs = %+v, want 1 run on crew-lead", runs.Items)
		}
	})
}

func TestEnsembleCRD_ChannelReceiverCELValidationAndChartSync(t *testing.T) {
	basePath := filepath.Join("..", "..", "config", "crd", "bases", "sympozium.ai_ensembles.yaml")
	chartCRDPath := filepath.Join("..", "..", "charts", "sympozium", "crds", "sympozium.ai_ensembles.yaml")
	crdsChartPath := filepath.Join("..", "..", "charts", "sympozium-crds", "templates", "sympozium.ai_ensembles.yaml")

	raw, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatalf("read ensemble CRD: %v", err)
	}
	content := string(raw)
	if !strings.Contains(content, "channelReceiver:") {
		t.Error("ensemble CRD missing channelReceiver schema property")
	}
	if !strings.Contains(content, "self.filter(c, has(c.channelReceiver) && c.channelReceiver).size()") {
		t.Error("ensemble CRD missing at-most-one channelReceiver CEL validation rule")
	}
	for _, copyPath := range []string{chartCRDPath, crdsChartPath} {
		other, err := os.ReadFile(copyPath)
		if err != nil {
			t.Fatalf("read %s: %v", copyPath, err)
		}
		if !bytes.Equal(raw, other) {
			t.Errorf("%s differs from %s; run make manifests", copyPath, basePath)
		}
	}
}

type capturedTextMessage struct {
	instanceName string
	msg          channel.OutboundMessage
}

func outboundTextMessages(t *testing.T, published []recordedEvent) []capturedTextMessage {
	t.Helper()
	var out []capturedTextMessage
	for _, p := range published {
		if p.Topic != eventbus.TopicChannelMessageSend {
			continue
		}
		var msg channel.OutboundMessage
		if err := json.Unmarshal(p.Event.Data, &msg); err != nil {
			t.Fatalf("decode outbound message: %v", err)
		}
		if msg.Reaction != "" {
			continue
		}
		out = append(out, capturedTextMessage{
			instanceName: p.Event.Metadata["instanceName"],
			msg:          msg,
		})
	}
	return out
}
