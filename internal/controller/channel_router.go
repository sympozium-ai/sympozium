// Package controller contains the channel message router which bridges
// inbound channel messages (WhatsApp, Telegram, etc.) to AgentRuns and
// routes completed responses back through the originating channel.
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
	channelpkg "github.com/sympozium-ai/sympozium/internal/channel"
	"github.com/sympozium-ai/sympozium/internal/eventbus"
	"github.com/sympozium-ai/sympozium/internal/ipc"
	"github.com/sympozium-ai/sympozium/internal/sessionkey"
	"github.com/sympozium-ai/sympozium/pkg/genaiattrs"
)

var routerTracer = otel.Tracer("sympozium.ai/channel-router")

// ChannelRouter subscribes to channel.message.received on the event bus,
// creates AgentRuns for inbound messages, and routes completed responses
// back to the originating channel via channel.message.send.
type ChannelRouter struct {
	Client   client.Client
	EventBus eventbus.EventBus
	Log      logr.Logger
}

// Start begins listening for inbound channel messages and completed agent runs.
// It blocks until ctx is cancelled.
func (cr *ChannelRouter) Start(ctx context.Context) error {
	cr.Log.Info("Starting channel message router")

	// Subscribe to inbound channel messages.
	inboundCh, err := cr.EventBus.Subscribe(ctx, eventbus.TopicChannelMessageRecv)
	if err != nil {
		return fmt.Errorf("subscribing to %s: %w", eventbus.TopicChannelMessageRecv, err)
	}

	// Subscribe to completed agent runs to route responses back.
	completedCh, err := cr.EventBus.Subscribe(ctx, eventbus.TopicAgentRunCompleted)
	if err != nil {
		return fmt.Errorf("subscribing to %s: %w", eventbus.TopicAgentRunCompleted, err)
	}

	// Subscribe to failed agent runs to notify channels of failures.
	failedCh, err := cr.EventBus.Subscribe(ctx, eventbus.TopicAgentRunFailed)
	if err != nil {
		return fmt.Errorf("subscribing to %s: %w", eventbus.TopicAgentRunFailed, err)
	}

	for {
		select {
		case <-ctx.Done():
			cr.Log.Info("Channel router shutting down")
			return nil

		case event := <-inboundCh:
			cr.handleInbound(ctx, event)

		case event := <-completedCh:
			cr.handleCompleted(ctx, event)

		case event := <-failedCh:
			cr.handleFailed(ctx, event)
		}
	}
}

// memorySystemPrompt returns the Memory.SystemPrompt for the instance,
// safely handling a nil MemorySpec pointer.
func memorySystemPrompt(inst *sympoziumv1alpha1.Agent) string {
	if inst == nil || inst.Spec.Memory == nil {
		return ""
	}
	return inst.Spec.Memory.SystemPrompt
}

// resolveProvider returns the AI provider for the instance.
// It prefers the explicit Provider field on AuthRefs, falling back to
// guessing from the auth secret names.
func resolveProvider(inst *sympoziumv1alpha1.Agent) string {
	// Check explicit provider label (set by Ensemble controller).
	if p := inst.Labels["sympozium.ai/provider"]; p != "" {
		return p
	}
	for _, ref := range inst.Spec.AuthRefs {
		if ref.Provider != "" {
			return ref.Provider
		}
	}
	// Fallback: guess from secret name (e.g. "<inst>-openai-key").
	for _, ref := range inst.Spec.AuthRefs {
		for _, p := range []string{"anthropic", "azure-openai", "bedrock", "lm-studio", "ollama", "openai"} {
			if strings.Contains(ref.Secret, p) {
				return p
			}
		}
	}
	// Fallback: infer from baseURL for keyless local providers.
	if base := inst.Spec.Agents.Default.BaseURL; base != "" {
		if strings.Contains(base, "ollama") || strings.Contains(base, ":11434") {
			return "ollama"
		}
		if strings.Contains(base, "lm-studio") || strings.Contains(base, ":1234") {
			return "lm-studio"
		}
		// Generic OpenAI-compatible local provider.
		return "custom"
	}
	return "openai"
}

// resolveAuthSecret returns the first non-empty auth secret reference.
func resolveAuthSecret(inst *sympoziumv1alpha1.Agent) string {
	for _, ref := range inst.Spec.AuthRefs {
		if strings.TrimSpace(ref.Secret) != "" {
			return ref.Secret
		}
	}
	return ""
}

// applyTriggers evaluates the channel's start/stop keyword rules against
// the inbound message, persists any mute-state transition, emits the
// associated Slack reaction, and returns true when the router should
// proceed to create an AgentRun for this message.
//
// On read errors the function fails open (proceeds), so a transient
// API-server hiccup never silently swallows messages.
func (cr *ChannelRouter) applyTriggers(
	ctx context.Context,
	span trace.Span,
	inst *sympoziumv1alpha1.Agent,
	msg channelpkg.InboundMessage,
) bool {
	spec := channelTriggerSpec(inst, msg.Channel)
	if spec == nil {
		cr.emitReaction(ctx, inst, msg, triggerProcess)
		return true
	}

	store := newMuteStore(cr.Client, inst)
	muted, err := store.IsMuted(ctx, msg.Channel, msg.ChatID)
	if err != nil {
		cr.Log.Error(err, "failed to read channel mute state — processing message anyway",
			"instance", msg.InstanceName, "channel", msg.Channel, "chatId", msg.ChatID)
		cr.emitReaction(ctx, inst, msg, triggerProcess)
		return true
	}

	decision := evaluateTrigger(spec, msg.Text, muted)
	logKV := []interface{}{
		"instance", msg.InstanceName,
		"channel", msg.Channel,
		"chatId", msg.ChatID,
	}

	switch decision {
	case triggerProcess:
		cr.emitReaction(ctx, inst, msg, triggerProcess)
		return true
	case triggerDrop:
		span.SetAttributes(attribute.Bool("sympozium.trigger.muted", true))
		cr.Log.Info("Channel message dropped (chat muted)", logKV...)
		return false
	case triggerStop, triggerResume:
		newMuted := decision == triggerStop
		if err := store.SetMuted(ctx, msg.Channel, msg.ChatID, newMuted); err != nil {
			cr.Log.Error(err, "failed to persist mute state", logKV...)
		}
		transition := "stop"
		logMsg := "Channel chat muted by stop keyword"
		if decision == triggerResume {
			transition = "resume"
			logMsg = "Channel chat unmuted by start keyword"
		}
		span.SetAttributes(attribute.String("sympozium.trigger.transition", transition))
		cr.Log.Info(logMsg, logKV...)
		cr.emitReaction(ctx, inst, msg, decision)
		return false
	default:
		// All triggerDecision values are handled above; this is
		// here only to keep the compiler happy if a new variant
		// is added without updating this switch.
		return true
	}
}

// handleInbound processes an inbound channel message by creating an AgentRun.
func (cr *ChannelRouter) handleInbound(ctx context.Context, event *eventbus.Event) {
	// Use trace context propagated via NATS headers from the channel pod.
	if event.Ctx != nil {
		ctx = event.Ctx
	}

	var msg channelpkg.InboundMessage
	if err := json.Unmarshal(event.Data, &msg); err != nil {
		cr.Log.Error(err, "failed to unmarshal inbound message")
		return
	}

	if msg.Text == "" || msg.InstanceName == "" {
		cr.Log.Info("Skipping empty inbound message", "instance", msg.InstanceName)
		return
	}

	ctx, span := routerTracer.Start(ctx, "channel_router.handle_inbound",
		trace.WithAttributes(
			attribute.String("sympozium.channel", msg.Channel),
			attribute.String("sympozium.instance", msg.InstanceName),
			attribute.String("sympozium.sender.id", msg.SenderID),
			genaiattrs.Agent(msg.InstanceName),
		),
	)
	defer span.End()

	cr.Log.Info("Received channel message",
		"channel", msg.Channel,
		"instance", msg.InstanceName,
		"sender", msg.SenderName,
		"text", truncateForLog(msg.Text, 80),
	)

	// Look up the Agent to get config and namespace.
	var instances sympoziumv1alpha1.AgentList
	if err := cr.Client.List(ctx, &instances); err != nil {
		cr.Log.Error(err, "failed to list Agents")
		return
	}

	var arrivingInst *sympoziumv1alpha1.Agent
	for i := range instances.Items {
		if instances.Items[i].Name == msg.InstanceName {
			arrivingInst = &instances.Items[i]
			break
		}
	}
	if arrivingInst == nil {
		cr.Log.Info("Agent not found for channel message", "instance", msg.InstanceName)
		return
	}

	// Fetch the owning Ensemble once so receiver resolution, @mention lookup,
	// and unknown-mention notes all share a consistent snapshot.
	var ens *sympoziumv1alpha1.Ensemble
	if ensembleName := arrivingInst.Labels["sympozium.ai/ensemble"]; ensembleName != "" {
		var pack sympoziumv1alpha1.Ensemble
		err := cr.Client.Get(ctx, client.ObjectKey{Namespace: arrivingInst.Namespace, Name: ensembleName}, &pack)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				cr.Log.Error(err, "failed to get Ensemble for channel routing",
					"ensemble", ensembleName, "instance", arrivingInst.Name)
				return
			}
		} else {
			ens = &pack
		}
	}

	// Resolve the front-door receiver for this Ensemble. Access control and
	// trigger/mute rules always run on the front door before any @mention
	// delegation so mentioning another persona can never bypass them.
	frontDoor := resolveChannelReceiver(ens, msg.Channel, arrivingInst, instances.Items)
	if frontDoor.Name != arrivingInst.Name {
		if allowed, denyMsg := checkChannelAccess(arrivingInst, &msg); !allowed {
			span.SetAttributes(attribute.Bool("sympozium.access.denied", true))
			recordChannelAccess(ctx, "denied", msg.Channel, arrivingInst.Name)
			cr.Log.Info("Channel message denied by access control",
				"instance", arrivingInst.Name, "channel", msg.Channel,
				"senderId", msg.SenderID, "chatId", msg.ChatID)
			if denyMsg != "" {
				cr.sendDenialResponse(ctx, msg, denyMsg)
			}
			return
		}
	}

	// Enforce channel access control on the front door before creating an AgentRun.
	if allowed, denyMsg := checkChannelAccess(frontDoor, &msg); !allowed {
		span.SetAttributes(attribute.Bool("sympozium.access.denied", true))
		recordChannelAccess(ctx, "denied", msg.Channel, frontDoor.Name)
		cr.Log.Info("Channel message denied by access control",
			"instance", frontDoor.Name, "channel", msg.Channel,
			"senderId", msg.SenderID, "chatId", msg.ChatID)
		if denyMsg != "" {
			cr.sendDenialResponse(ctx, msg, denyMsg)
		}
		return
	}
	// Complementary positive signal so denial rate = denied / (allowed+denied).
	recordChannelAccess(ctx, "allowed", msg.Channel, frontDoor.Name)

	// Evaluate stop/start keyword triggers (mute state, reactions) on the front door.
	// Returns false when the message must not be turned into an AgentRun.
	if !cr.applyTriggers(ctx, span, frontDoor, msg) {
		return
	}

	targetInst := frontDoor
	taskText := msg.Text

	// Route @<name> / @<displayName> mentions to the addressed Ensemble persona
	// after front-door authorization has succeeded, verifying the target
	// persona's own channel binding and channel access rules before delegating.
	if ens != nil {
		mention := resolvePersonaMention(ens, msg.Channel, arrivingInst.Namespace, instances.Items, msg.Text)
		switch {
		case mention.Persona != nil:
			if !hasTaskContent(mention.StrippedText) {
				cr.Log.Info("Skipping channel message with empty task after @mention",
					"instance", frontDoor.Name, "targetPersona", mention.Persona.Name, "channel", msg.Channel)
				return
			}
			taskText = mention.StrippedText
			delegateName := personaInstanceName(ens, mention.Persona.Name)
			delegateInst := findAgentByName(instances.Items, arrivingInst.Namespace, delegateName)
			switch {
			case delegateInst == nil:
				cr.Log.Info("Mentioned persona agent not installed; falling back to receiver",
					"ensemble", ens.Name, "persona", mention.Persona.Name,
					"expectedInstance", delegateName, "receiver", frontDoor.Name)
				cr.sendRoutingNote(ctx, msg, frontDoor, fmt.Sprintf(
					"Persona @%s is not currently installed — handling with %s.",
					mention.Persona.Name, resolveAgentDisplayName(frontDoor),
				))
			case delegateInst.Name == frontDoor.Name:
				targetInst = frontDoor
			case !personaBoundToChannel(mention.Persona, delegateInst, msg.Channel):
				cr.Log.Info("Mentioned persona is not bound to channel; falling back to receiver",
					"ensemble", ens.Name, "persona", mention.Persona.Name,
					"channel", msg.Channel, "receiver", frontDoor.Name)
				cr.sendRoutingNote(ctx, msg, frontDoor, fmt.Sprintf(
					"Persona @%s is not bound to %s — handling with %s.",
					mention.Persona.Name, msg.Channel, resolveAgentDisplayName(frontDoor),
				))
			default:
				if allowed, _ := checkChannelAccess(delegateInst, &msg); !allowed {
					cr.Log.Info("Mentioned persona access control denied message; falling back to receiver",
						"ensemble", ens.Name, "persona", mention.Persona.Name,
						"channel", msg.Channel, "senderId", msg.SenderID, "chatId", msg.ChatID,
						"receiver", frontDoor.Name)
					cr.sendRoutingNote(ctx, msg, frontDoor, fmt.Sprintf(
						"Persona @%s is not allowed for this %s chat or sender — handling with %s.",
						mention.Persona.Name, msg.Channel, resolveAgentDisplayName(frontDoor),
					))
				} else {
					targetInst = delegateInst
				}
			}
		case mention.UnknownToken != "":
			available := formatAvailablePersonasForChannel(ens, msg.Channel, arrivingInst.Namespace, instances.Items)
			cr.sendRoutingNote(ctx, msg, frontDoor, unknownPersonaNote(mention.UnknownToken, mention.ClosestPersona, available, frontDoor, mention.UnknownHasTask))
			if !mention.UnknownHasTask {
				cr.Log.Info("Skipping channel message with bare near-miss unknown @mention",
					"instance", frontDoor.Name, "mention", mention.UnknownToken, "channel", msg.Channel)
				return
			}
		}
	}

	// Resolve model configuration from the target Agent (same logic as TUI).
	provider := resolveProvider(targetInst)
	authSecret := resolveAuthSecret(targetInst)

	annotations := map[string]string{
		"sympozium.ai/reply-channel":      msg.Channel,
		"sympozium.ai/reply-chat-id":      msg.ChatID,
		"sympozium.ai/reply-thread-id":    msg.ThreadID,
		"sympozium.ai/reply-message-ts":   msg.Metadata["ts"],
		"sympozium.ai/reply-instance":     msg.InstanceName,
		"sympozium.ai/sender-name":        msg.SenderName,
		"sympozium.ai/sender-id":          msg.SenderID,
		"sympozium.ai/agent-display-name": resolveAgentDisplayName(targetInst),
	}
	if targetInst.Name != frontDoor.Name {
		annotations["sympozium.ai/routed-from"] = frontDoor.Name
		span.SetAttributes(
			attribute.String("sympozium.routing.front_door", frontDoor.Name),
			attribute.String("sympozium.routing.target", targetInst.Name),
			attribute.Bool("sympozium.routing.delegated", true),
		)
	}

	// Create an AgentRun for the inbound message.
	run := &sympoziumv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: targetInst.Name + "-ch-",
			Namespace:    targetInst.Namespace,
			Labels: map[string]string{
				"sympozium.ai/instance":       targetInst.Name,
				"sympozium.ai/source":         "channel",
				"sympozium.ai/source-channel": msg.Channel,
			},
			Annotations: annotations,
		},
		Spec: sympoziumv1alpha1.AgentRunSpec{
			AgentRef:   targetInst.Name,
			AgentID:    "primary",
			SessionKey: sessionkey.ForChannel(msg.Channel, msg.ChatID, msg.ThreadID),
			Task:       sympoziumv1alpha1.NewStringTask(taskText),
			Model: sympoziumv1alpha1.ModelSpec{
				Provider:                 provider,
				Model:                    targetInst.Spec.Agents.Default.Model,
				BaseURL:                  targetInst.Spec.Agents.Default.BaseURL,
				AuthSecretRef:            authSecret,
				ProviderHeaders:          targetInst.Spec.Agents.Default.ProviderHeaders,
				ProviderHeadersSecretRef: targetInst.Spec.Agents.Default.ProviderHeadersSecretRef,
				NodeSelector:             targetInst.Spec.Agents.Default.NodeSelector,
			},
			Skills:           targetInst.Spec.Skills,
			Timeout:          targetInst.Spec.Agents.Default.ParseRunTimeout(),
			ImagePullSecrets: targetInst.Spec.ImagePullSecrets,
			Lifecycle:        targetInst.Spec.Agents.Default.Lifecycle,
			Tolerations:      targetInst.Spec.Agents.Default.Tolerations,
			SystemPrompt:     memorySystemPrompt(targetInst),
			Volumes:          targetInst.Spec.Volumes,
			VolumeMounts:     targetInst.Spec.VolumeMounts,
			Env:              targetInst.Spec.Agents.Default.Env,
		},
	}

	// Propagate trace context via annotation so the controller reconciler
	// can link its span to this trace.
	sc := trace.SpanFromContext(ctx).SpanContext()
	if sc.HasTraceID() && sc.HasSpanID() {
		run.Annotations["otel.dev/traceparent"] = fmt.Sprintf("00-%s-%s-01", sc.TraceID().String(), sc.SpanID().String())
	}

	if err := applyAgentExecutionDefaults(targetInst, run); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		cr.Log.Error(err, "agent execution defaults incompatible with channel dispatch",
			"instance", targetInst.Name, "channel", msg.Channel)
		return
	}

	if err := cr.Client.Create(ctx, run); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		cr.Log.Error(err, "failed to create AgentRun from channel message",
			"instance", targetInst.Name, "channel", msg.Channel)
		return
	}

	span.SetAttributes(attribute.String("sympozium.agentrun.name", run.Name))
	cr.Log.Info("Created AgentRun from channel message",
		"run", run.Name,
		"instance", targetInst.Name,
		"channel", msg.Channel,
	)
}

// agentResult matches the result structure emitted by the agent-runner.
type agentResult struct {
	Status   string `json:"status"`
	Response string `json:"response,omitempty"`
	Error    string `json:"error,omitempty"`
}

// handleCompleted processes a completed AgentRun and routes the response
// back through the originating channel if it came from one.
func (cr *ChannelRouter) handleCompleted(ctx context.Context, event *eventbus.Event) {
	if event.Ctx != nil {
		ctx = event.Ctx
	}

	agentRunID := event.Metadata["agentRunID"]
	instanceName := event.Metadata["instanceName"]

	if agentRunID == "" {
		return
	}

	ctx, span := routerTracer.Start(ctx, "channel_router.handle_completed",
		trace.WithAttributes(
			attribute.String("sympozium.agentrun.id", agentRunID),
			attribute.String("sympozium.instance", instanceName),
			genaiattrs.Agent(instanceName),
		),
	)
	defer span.End()

	// Find the AgentRun to check if it originated from a channel.
	var runs sympoziumv1alpha1.AgentRunList
	if err := cr.Client.List(ctx, &runs, client.MatchingLabels{
		"sympozium.ai/source": "channel",
	}); err != nil {
		cr.Log.Error(err, "failed to list channel-sourced AgentRuns")
		return
	}

	var run *sympoziumv1alpha1.AgentRun
	for i := range runs.Items {
		if runs.Items[i].Name == agentRunID {
			run = &runs.Items[i]
			break
		}
	}
	// Also try matching by status.podName or generated name prefix
	if run == nil {
		for i := range runs.Items {
			if runs.Items[i].Status.PodName != "" && strings.Contains(agentRunID, runs.Items[i].Name) {
				run = &runs.Items[i]
				break
			}
		}
	}

	if run == nil {
		// Not a channel-sourced run — ignore.
		return
	}

	replyChannel := run.Annotations["sympozium.ai/reply-channel"]
	replyChatID := run.Annotations["sympozium.ai/reply-chat-id"]
	replyThreadID := run.Annotations["sympozium.ai/reply-thread-id"]
	replyMessageTS := run.Annotations["sympozium.ai/reply-message-ts"]

	if replyChannel == "" {
		return
	}

	// Extract the response from the completed event.
	var result agentResult
	if err := json.Unmarshal(event.Data, &result); err != nil {
		cr.Log.Error(err, "failed to unmarshal agent result")
		return
	}

	// A preRun hook skipped the run (no work to do) — stay silent rather than
	// posting the skip reason back to the channel.
	if result.Status == ipc.ResultStatusSkipped {
		cr.Log.Info("Skipped run — no channel reply", "run", run.Name)
		return
	}

	// An error result means the runner failed internally (fatal() writes it
	// and exits 1). The Job then fails and failRun publishes agent.run.failed,
	// so handleFailed replies with the classified advice — replying here too
	// would post two messages to the thread for one failure.
	if result.Status == ipc.ResultStatusError {
		cr.Log.Info("Error result — failure reply is routed by handleFailed", "run", run.Name)
		return
	}

	responseText := result.Response
	if responseText == "" && result.Error != "" {
		responseText = fmt.Sprintf("Error: %s", result.Error)
	}
	if responseText == "" {
		responseText = "(no response)"
	}

	// Publish outbound message to the channel. Attribute the reply to the
	// agent's display name so a shared channel bot (e.g. one Slack app across a
	// multi-agent Ensemble) posts under distinct per-agent identities. Channels
	// that don't support attribution ignore Username.
	outMsg := channelpkg.OutboundMessage{
		Channel:  replyChannel,
		ChatID:   replyChatID,
		ThreadID: replyThreadID,
		Text:     responseText,
		Username: displayNameForReply(run),
	}
	if replyMessageTS != "" {
		outMsg.Metadata = map[string]string{"replyToTS": replyMessageTS}
	}

	outEvent, err := eventbus.NewEvent(eventbus.TopicChannelMessageSend, map[string]string{
		"instanceName": replyInstanceForRun(run, instanceName),
		"channel":      replyChannel,
	}, outMsg)
	if err != nil {
		cr.Log.Error(err, "failed to create outbound event")
		return
	}

	if err := cr.EventBus.Publish(ctx, eventbus.TopicChannelMessageSend, outEvent); err != nil {
		cr.Log.Error(err, "failed to publish channel reply",
			"channel", replyChannel, "chatId", replyChatID)
		return
	}

	cr.Log.Info("Routed agent response to channel",
		"run", run.Name,
		"channel", replyChannel,
		"responseLen", len(responseText),
	)
}

// handleFailed processes a failed AgentRun and sends an error notification
// back through the originating channel so the user knows what happened.
func (cr *ChannelRouter) handleFailed(ctx context.Context, event *eventbus.Event) {
	if event.Ctx != nil {
		ctx = event.Ctx
	}

	agentRunID := event.Metadata["agentRunID"]
	instanceName := event.Metadata["instanceName"]

	if agentRunID == "" {
		return
	}

	ctx, span := routerTracer.Start(ctx, "channel_router.handle_failed",
		trace.WithAttributes(
			attribute.String("sympozium.agentrun.id", agentRunID),
			attribute.String("sympozium.instance", instanceName),
		),
	)
	defer span.End()

	// Find the AgentRun to check if it originated from a channel.
	var runs sympoziumv1alpha1.AgentRunList
	if err := cr.Client.List(ctx, &runs, client.MatchingLabels{
		"sympozium.ai/source": "channel",
	}); err != nil {
		cr.Log.Error(err, "failed to list channel-sourced AgentRuns")
		return
	}

	var run *sympoziumv1alpha1.AgentRun
	for i := range runs.Items {
		if runs.Items[i].Name == agentRunID {
			run = &runs.Items[i]
			break
		}
	}
	if run == nil {
		for i := range runs.Items {
			if runs.Items[i].Status.PodName != "" && strings.Contains(agentRunID, runs.Items[i].Name) {
				run = &runs.Items[i]
				break
			}
		}
	}

	if run == nil {
		// Not a channel-sourced run — ignore.
		return
	}

	replyChannel := run.Annotations["sympozium.ai/reply-channel"]
	replyChatID := run.Annotations["sympozium.ai/reply-chat-id"]
	replyThreadID := run.Annotations["sympozium.ai/reply-thread-id"]
	replyMessageTS := run.Annotations["sympozium.ai/reply-message-ts"]

	if replyChannel == "" {
		return
	}

	// The event carries the classified bucket (classifyFailureReason) in
	// metadata and the free-form error in data; the bucket picks the advice,
	// the error is quoted so the user can relay it.
	var failData map[string]string
	if err := json.Unmarshal(event.Data, &failData); err != nil {
		cr.Log.Error(err, "failed to unmarshal failure event data")
		return
	}
	reason := event.Metadata["reason"]
	responseText := buildFailureMessage(reason, failData["error"])

	// Publish outbound message to the channel, attributed like a normal reply
	// so a shared bot posts the failure under the same per-agent identity.
	outMsg := channelpkg.OutboundMessage{
		Channel:  replyChannel,
		ChatID:   replyChatID,
		ThreadID: replyThreadID,
		Text:     responseText,
		Username: displayNameForReply(run),
	}
	if replyMessageTS != "" {
		outMsg.Metadata = map[string]string{"replyToTS": replyMessageTS}
	}

	outEvent, err := eventbus.NewEvent(eventbus.TopicChannelMessageSend, map[string]string{
		"instanceName": replyInstanceForRun(run, instanceName),
		"channel":      replyChannel,
	}, outMsg)
	if err != nil {
		cr.Log.Error(err, "failed to create outbound failure event")
		return
	}

	if err := cr.EventBus.Publish(ctx, eventbus.TopicChannelMessageSend, outEvent); err != nil {
		cr.Log.Error(err, "failed to publish channel failure reply",
			"channel", replyChannel, "chatId", replyChatID)
		return
	}

	cr.Log.Info("Routed agent failure to channel",
		"run", run.Name,
		"channel", replyChannel,
		"reason", reason,
	)
}

// buildFailureMessage turns a failure into the reply a channel user sees.
// bucket is the classified reason from the agent.run.failed event metadata
// (see classifyFailureReason); detail is the underlying error string.
func buildFailureMessage(bucket, detail string) string {
	switch bucket {
	case "timeout":
		return "⏱ The agent run timed out before completing. Increase `spec.agents.default.runTimeout` on the Agent, or try a smaller request."
	case "token_budget":
		return "⚠️ The agent run stopped because its token budget was exhausted: " + detail
	case "policy":
		return "🚫 The agent run was blocked by policy: " + detail
	case "oom":
		return "⚠️ The agent run ran out of memory. Increase the agent's memory resources or try a smaller request."
	case "model_unavailable":
		return "⚠️ The agent's model is not available right now: " + detail
	}
	if detail == "" {
		detail = bucket
	}
	if detail == "" {
		detail = "unknown error"
	}
	return fmt.Sprintf("⚠️ The agent run failed: %s", detail)
}

func truncateForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// resolveAgentDisplayName returns the human-readable name for an agent,
// falling back to its resource name when no displayName is set.
func resolveAgentDisplayName(inst *sympoziumv1alpha1.Agent) string {
	if name := strings.TrimSpace(inst.Spec.DisplayName); name != "" {
		return name
	}
	return inst.Name
}

// displayNameForReply returns the attribution name to post a channel reply
// under, read from the annotation stamped at run creation, falling back to the
// agent reference.
func displayNameForReply(run *sympoziumv1alpha1.AgentRun) string {
	if name := strings.TrimSpace(run.Annotations["sympozium.ai/agent-display-name"]); name != "" {
		return name
	}
	return run.Spec.AgentRef
}

// replyInstanceForRun returns the channel pod instance name that should
// deliver an outbound reply for run. When an inbound message was routed from a
// front-door channel pod to a different Ensemble persona, sympozium.ai/reply-instance
// preserves the originating channel pod so its SubscribeOutbound filter delivers
// the reply even when the delegated persona has no channel pod of its own.
func replyInstanceForRun(run *sympoziumv1alpha1.AgentRun, fallbackInstance string) string {
	if inst := strings.TrimSpace(run.Annotations["sympozium.ai/reply-instance"]); inst != "" {
		return inst
	}
	return fallbackInstance
}

// checkChannelAccess evaluates access control rules for the channel that
// produced this message. Returns (allowed, denyMessage).
func checkChannelAccess(
	inst *sympoziumv1alpha1.Agent,
	msg *channelpkg.InboundMessage,
) (bool, string) {
	var ch *sympoziumv1alpha1.ChannelSpec
	for i := range inst.Spec.Channels {
		if inst.Spec.Channels[i].Type == msg.Channel {
			ch = &inst.Spec.Channels[i]
			break
		}
	}
	if ch == nil || ch.AccessControl == nil {
		return true, "" // no rules = allow all
	}
	ac := ch.AccessControl

	// Chat allowlist.
	if len(ac.AllowedChats) > 0 && !stringSliceContains(ac.AllowedChats, msg.ChatID) {
		return false, ac.DenyMessage
	}

	// Sender allowlist.
	if len(ac.AllowedSenders) > 0 && !stringSliceContains(ac.AllowedSenders, msg.SenderID) {
		return false, ac.DenyMessage
	}

	// Sender denylist (overrides allowlist).
	if len(ac.DeniedSenders) > 0 && stringSliceContains(ac.DeniedSenders, msg.SenderID) {
		return false, ac.DenyMessage
	}

	return true, ""
}

// sendDenialResponse sends a denial message back through the originating channel.
func (cr *ChannelRouter) sendDenialResponse(ctx context.Context, msg channelpkg.InboundMessage, text string) {
	cr.publishOutbound(ctx, msg.InstanceName, channelpkg.OutboundMessage{
		Channel: msg.Channel,
		ChatID:  msg.ChatID,
		Text:    text,
	}, "denial response")
}

// sendRoutingNote sends a short informational note (e.g. unknown @persona
// fallback) back into the originating thread via the receiving channel pod.
func (cr *ChannelRouter) sendRoutingNote(ctx context.Context, msg channelpkg.InboundMessage, receiver *sympoziumv1alpha1.Agent, text string) {
	out := channelpkg.OutboundMessage{
		Channel:  msg.Channel,
		ChatID:   msg.ChatID,
		ThreadID: msg.ThreadID,
		Text:     text,
		Username: resolveAgentDisplayName(receiver),
	}
	if ts := msg.Metadata["ts"]; ts != "" {
		out.Metadata = map[string]string{"replyToTS": ts}
	}
	cr.publishOutbound(ctx, msg.InstanceName, out, "routing note")
}

// emitReaction publishes a per-channel reaction (delegated to
// reactionForDecision) when one is appropriate. No-op otherwise.
func (cr *ChannelRouter) emitReaction(
	ctx context.Context,
	inst *sympoziumv1alpha1.Agent,
	msg channelpkg.InboundMessage,
	decision triggerDecision,
) {
	out := reactionForDecision(inst, msg, decision)
	if out == nil {
		return
	}
	cr.publishOutbound(ctx, msg.InstanceName, *out, "reaction")
}

// publishOutbound is the single point where the router emits messages
// (replies, denials, reactions) onto the outbound channel topic. It
// logs failures without bubbling them — outbound emission is always
// best-effort from the router's perspective.
func (cr *ChannelRouter) publishOutbound(
	ctx context.Context,
	instanceName string,
	out channelpkg.OutboundMessage,
	kind string,
) {
	event, err := eventbus.NewEvent(eventbus.TopicChannelMessageSend, map[string]string{
		"instanceName": instanceName,
		"channel":      out.Channel,
	}, out)
	if err != nil {
		cr.Log.Error(err, "failed to build outbound event", "kind", kind, "channel", out.Channel)
		return
	}
	if err := cr.EventBus.Publish(ctx, eventbus.TopicChannelMessageSend, event); err != nil {
		cr.Log.Error(err, "failed to publish outbound event",
			"kind", kind, "channel", out.Channel, "chatId", out.ChatID)
	}
}

func stringSliceContains(list []string, val string) bool {
	for _, v := range list {
		if v == val {
			return true
		}
	}
	return false
}
