package controller

import (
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
				},
				{
					Name:         "data-analyst-pro",
					DisplayName:  "Data Analyst Pro",
					SystemPrompt: "pro analyst prompt",
				},
				{
					Name:         "retired",
					DisplayName:  "Retired",
					SystemPrompt: "retired prompt",
				},
			},
		},
		Status: sympoziumv1alpha1.EnsembleStatus{
			InstalledAgentConfigs: []sympoziumv1alpha1.InstalledAgentConfig{
				{Name: "lead", InstanceName: "crew-lead"},
				{Name: "researcher", InstanceName: "crew-researcher"},
				{Name: "analyst", InstanceName: "crew-analyst"},
				{Name: "data-analyst-pro", InstanceName: "crew-data-analyst-pro"},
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

	tests := []struct {
		name           string
		text           string
		wantPersona    string
		wantStripped   string
		wantUnknown    string
		wantUnknownTsk bool
		wantHasContent bool
	}{
		{
			name:           "matches persona name case-insensitively",
			text:           "@Researcher dig into Q4 metrics",
			wantPersona:    "researcher",
			wantStripped:   "dig into Q4 metrics",
			wantHasContent: true,
		},
		{
			name:           "trims trailing comma and colon punctuation",
			text:           "@researcher, can you verify the logs?",
			wantPersona:    "researcher",
			wantStripped:   "can you verify the logs?",
			wantHasContent: true,
		},
		{
			name:           "matches multi-word DisplayName",
			text:           "@Data Analyst: summarize pipeline errors",
			wantPersona:    "analyst",
			wantStripped:   "summarize pipeline errors",
			wantHasContent: true,
		},
		{
			name:           "prefers longest alias before prefix match",
			text:           "@Data Analyst Pro check anomalies",
			wantPersona:    "data-analyst-pro",
			wantStripped:   "check anomalies",
			wantHasContent: true,
		},
		{
			name:           "matches after Slack bot mention prefix",
			text:           "<@U01BOTID> @researcher check cluster health",
			wantPersona:    "researcher",
			wantStripped:   "<@U01BOTID> check cluster health",
			wantHasContent: true,
		},
		{
			name:           "matches mid-sentence mention",
			text:           "please ask @researcher to check prod",
			wantPersona:    "researcher",
			wantStripped:   "please ask to check prod",
			wantHasContent: true,
		},
		{
			name:           "bare mention produces empty task",
			text:           "@researcher,",
			wantPersona:    "researcher",
			wantStripped:   "",
			wantHasContent: false,
		},
		{
			name:           "slack bot prefix plus bare mention has no task content",
			text:           "<@U01BOTID> @researcher!",
			wantPersona:    "researcher",
			wantStripped:   "<@U01BOTID>",
			wantHasContent: false,
		},
		{
			name:         "ignores email addresses",
			text:         "send the report to researcher@example.com",
			wantPersona:  "",
			wantUnknown:  "",
			wantStripped: "",
		},
		{
			name:         "ignores URLs with userinfo",
			text:         "check https://researcher@internal.local/db",
			wantPersona:  "",
			wantUnknown:  "",
			wantStripped: "",
		},
		{
			name:           "does not prefix-match partial identifier",
			text:           "@researcher2 check prod",
			wantPersona:    "",
			wantUnknown:    "researcher2",
			wantUnknownTsk: true,
		},
		{
			name:        "ignores broadcast @here",
			text:        "@here please review the release",
			wantPersona: "",
			wantUnknown: "",
		},
		{
			name:        "ignores broadcast @channel",
			text:        "@channel deployment starting",
			wantPersona: "",
			wantUnknown: "",
		},
		{
			name:        "ignores broadcast @everyone",
			text:        "@everyone standup in 5",
			wantPersona: "",
			wantUnknown: "",
		},
		{
			name:        "ignores broadcast @group",
			text:        "@group heads up",
			wantPersona: "",
			wantUnknown: "",
		},
		{
			name:        "leaves inline casual @word untouched",
			text:        "I'll be @home tomorrow morning",
			wantPersona: "",
			wantUnknown: "",
		},
		{
			name:           "reports leading unknown @mention with task",
			text:           "@ghost, can you dig into X?",
			wantPersona:    "",
			wantUnknown:    "ghost",
			wantUnknownTsk: true,
		},
		{
			name:           "reports leading unknown @mention after Slack bot mention",
			text:           "<@U01BOTID> @ghost check prod",
			wantPersona:    "",
			wantUnknown:    "ghost",
			wantUnknownTsk: true,
		},
		{
			name:           "reports bare leading unknown @mention without task",
			text:           "@ghost",
			wantPersona:    "",
			wantUnknown:    "ghost",
			wantUnknownTsk: false,
		},
		{
			name:           "excluded persona is treated as unknown",
			text:           "@retired check history",
			wantPersona:    "",
			wantUnknown:    "retired",
			wantUnknownTsk: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolvePersonaMention(ens, tt.text)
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
			if got.UnknownHasTask != tt.wantUnknownTsk {
				t.Errorf("unknownHasTask = %v, want %v", got.UnknownHasTask, tt.wantUnknownTsk)
			}
			if tt.wantPersona != "" && hasTaskContent(got.StrippedText) != tt.wantHasContent {
				t.Errorf("hasTaskContent(%q) = %v, want %v", got.StrippedText, hasTaskContent(got.StrippedText), tt.wantHasContent)
			}
		})
	}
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

	t.Run("fallback picks first channel-bound persona when channelReceiver unset", func(t *testing.T) {
		ens := &sympoziumv1alpha1.Ensemble{
			ObjectMeta: metav1.ObjectMeta{Name: "crew", Namespace: "default"},
			Spec: sympoziumv1alpha1.EnsembleSpec{
				AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{
					{Name: "worker-no-chan"},
					{Name: "first-bound", Channels: []string{"slack"}},
					{Name: "second-bound", Channels: []string{"slack"}},
				},
			},
		}
		agents := []sympoziumv1alpha1.Agent{
			*testCrewAgent("crew-worker-no-chan", "worker-no-chan", "Worker", "gpt-4o"),
			*testCrewAgent("crew-first-bound", "first-bound", "First", "gpt-4o"),
			*testCrewAgent("crew-second-bound", "second-bound", "Second", "gpt-4o"),
		}
		got := resolveChannelReceiver(ens, "slack", &agents[2], agents)
		if got.Name != "crew-first-bound" {
			t.Errorf("receiver = %q, want crew-first-bound", got.Name)
		}
	})

	t.Run("preserves per-persona AllowedChats Discord routing when channelReceiver unset", func(t *testing.T) {
		ens := &sympoziumv1alpha1.Ensemble{
			ObjectMeta: metav1.ObjectMeta{Name: "crew", Namespace: "default"},
			Spec: sympoziumv1alpha1.EnsembleSpec{
				AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{
					{
						Name:     "devops",
						Channels: []string{"discord"},
						ChannelAccessControl: map[string]*sympoziumv1alpha1.ChannelAccessControl{
							"discord": {AllowedChats: []string{"C-devops"}},
						},
					},
					{
						Name:     "billing",
						Channels: []string{"discord"},
						ChannelAccessControl: map[string]*sympoziumv1alpha1.ChannelAccessControl{
							"discord": {AllowedChats: []string{"C-billing"}},
						},
					},
				},
			},
		}
		agents := []sympoziumv1alpha1.Agent{
			*testCrewAgent("crew-devops", "devops", "DevOps", "gpt-4o"),
			*testCrewAgent("crew-billing", "billing", "Billing", "gpt-4o"),
		}
		got := resolveChannelReceiver(ens, "discord", &agents[1], agents)
		if got.Name != "crew-billing" {
			t.Errorf("receiver = %q, want crew-billing (per-persona AllowedChats must stay isolated)", got.Name)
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

func TestHandleInbound_MentionDelegationAndOutboundAttribution(t *testing.T) {
	scheme := routingTestScheme(t)
	ens := testCrewEnsemble()
	lead := testCrewAgent("crew-lead", "lead", "Lead", "gpt-4o", sympoziumv1alpha1.ChannelSpec{Type: "slack"})
	// analyst has no Slack channel pod of its own; replies must still return via crew-lead.
	analyst := testCrewAgent("crew-analyst", "analyst", "Data Analyst", "claude-sonnet-4")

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
		// researcher has no channel access control rules of its own.
		researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o")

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
		researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o")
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
		researcher := testCrewAgent("crew-researcher", "researcher", "Researcher", "gpt-4o")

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

	t.Run("unknown leading @name stays on receiver and posts user-visible note", func(t *testing.T) {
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
			ThreadID:     "1700.9",
			Text:         "@ghost check the build",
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
		if !strings.Contains(note.Text, "@ghost") || !strings.Contains(note.Text, "@lead") || !strings.Contains(note.Text, "@researcher") {
			t.Errorf("unexpected unknown-mention note: %q", note.Text)
		}
		if strings.Contains(note.Text, "@retired") {
			t.Errorf("note should not advertise excluded persona @retired: %q", note.Text)
		}
		if note.ThreadID != "1700.9" || note.Username != "Lead" {
			t.Errorf("note thread/username = %+v", note)
		}
	})

	t.Run("bare unknown leading @name sends note and creates no AgentRun", func(t *testing.T) {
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
			Text:         "@ghost",
		}))

		var runs sympoziumv1alpha1.AgentRunList
		if err := cl.List(context.Background(), &runs); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(runs.Items) != 0 {
			t.Fatalf("created runs = %d, want 0 for bare unknown mention", len(runs.Items))
		}
		if len(bus.published) != 1 {
			t.Fatalf("routing notes = %d, want 1", len(bus.published))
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

func TestEnsembleCRD_ChannelReceiverCELValidation(t *testing.T) {
	crdPath := filepath.Join("..", "..", "config", "crd", "bases", "sympozium.ai_ensembles.yaml")
	raw, err := os.ReadFile(crdPath)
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
