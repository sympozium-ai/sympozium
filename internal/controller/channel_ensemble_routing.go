package controller

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
)

// platformBroadcastMentions are chat-platform broadcast keywords that must
// never be mistaken for Ensemble persona names.
var platformBroadcastMentions = map[string]struct{}{
	"here":     {},
	"channel":  {},
	"everyone": {},
	"group":    {},
}

// personaMentionResult describes the outcome of parsing an inbound channel
// message against an Ensemble's active personas.
type personaMentionResult struct {
	// Persona is the matched active persona when a known @mention was found.
	Persona *sympoziumv1alpha1.AgentConfigSpec
	// StrippedText is the message text with the matched @mention removed.
	StrippedText string
	// UnknownToken is set when no known persona matched and the message begins
	// with a leading @<token> that is not a platform broadcast keyword.
	UnknownToken string
	// UnknownHasTask reports whether non-empty task content remains after a
	// leading unknown @<token>.
	UnknownHasTask bool
}

// personaInstanceName resolves the Kubernetes Agent name for a persona in ens,
// consulting Status.InstalledAgentConfigs first (the authoritative mapping
// populated by EnsembleReconciler) and falling back to "<ensemble>-<persona>"
// before status is recorded.
func personaInstanceName(ens *sympoziumv1alpha1.Ensemble, personaName string) string {
	for _, installed := range ens.Status.InstalledAgentConfigs {
		if installed.Name == personaName && installed.InstanceName != "" {
			return installed.InstanceName
		}
	}
	return ens.Name + "-" + personaName
}

// personaNameForAgent resolves the persona name within ens for an Agent CR.
func personaNameForAgent(ens *sympoziumv1alpha1.Ensemble, inst *sympoziumv1alpha1.Agent) string {
	for _, installed := range ens.Status.InstalledAgentConfigs {
		if installed.InstanceName == inst.Name && installed.Name != "" {
			return installed.Name
		}
	}
	if name := inst.Labels["sympozium.ai/agent-config"]; name != "" {
		return name
	}
	prefix := ens.Name + "-"
	if strings.HasPrefix(inst.Name, prefix) {
		return strings.TrimPrefix(inst.Name, prefix)
	}
	return ""
}

func isPersonaExcluded(ens *sympoziumv1alpha1.Ensemble, personaName string) bool {
	return stringSliceContains(ens.Spec.ExcludeAgentConfigs, personaName)
}

func findAgentByName(agents []sympoziumv1alpha1.Agent, namespace, name string) *sympoziumv1alpha1.Agent {
	for i := range agents {
		if agents[i].Namespace == namespace && agents[i].Name == name {
			return &agents[i]
		}
	}
	return nil
}

func agentHasChannel(inst *sympoziumv1alpha1.Agent, ch string) bool {
	for i := range inst.Spec.Channels {
		if inst.Spec.Channels[i].Type == ch {
			return true
		}
	}
	return false
}

func personaHasDedicatedChannelConfig(p *sympoziumv1alpha1.AgentConfigSpec, ch string) bool {
	if p == nil || p.ChannelConfigs == nil {
		return false
	}
	return strings.TrimSpace(p.ChannelConfigs[ch]) != ""
}

func personaHasAllowedChatsOverride(p *sympoziumv1alpha1.AgentConfigSpec, ch string) bool {
	if p == nil || p.ChannelAccessControl == nil {
		return false
	}
	ac := p.ChannelAccessControl[ch]
	return ac != nil && len(ac.AllowedChats) > 0
}

func findPersonaSpec(ens *sympoziumv1alpha1.Ensemble, personaName string) *sympoziumv1alpha1.AgentConfigSpec {
	for i := range ens.Spec.AgentConfigs {
		if ens.Spec.AgentConfigs[i].Name == personaName {
			return &ens.Spec.AgentConfigs[i]
		}
	}
	return nil
}

// resolveChannelReceiver picks the front-door Agent for an inbound channel
// message arriving at arrivingInst within ens:
//  1. If an active persona sets channelReceiver: true and is bound to msgChannel
//     (or has no explicit per-persona channel list while its Agent carries
//     msgChannel), that persona is the front door — unless arrivingInst uses a
//     dedicated per-persona channel secret of its own.
//  2. Otherwise, when arrivingInst does not declare per-persona AllowedChats or
//     a dedicated per-persona channel secret, fall back to the first active
//     persona bound to msgChannel (skipping personas with isolated configs).
//  3. If no other candidate resolves to an existing Agent, arrivingInst remains
//     the front door.
func resolveChannelReceiver(
	ens *sympoziumv1alpha1.Ensemble,
	msgChannel string,
	arrivingInst *sympoziumv1alpha1.Agent,
	agents []sympoziumv1alpha1.Agent,
) *sympoziumv1alpha1.Agent {
	if ens == nil || arrivingInst == nil {
		return arrivingInst
	}

	arrivingPersona := findPersonaSpec(ens, personaNameForAgent(ens, arrivingInst))
	if personaHasDedicatedChannelConfig(arrivingPersona, msgChannel) {
		return arrivingInst
	}

	// Priority 1: explicit channelReceiver marker.
	for i := range ens.Spec.AgentConfigs {
		p := &ens.Spec.AgentConfigs[i]
		if !p.ChannelReceiver || isPersonaExcluded(ens, p.Name) {
			continue
		}
		receiverInst := findAgentByName(agents, arrivingInst.Namespace, personaInstanceName(ens, p.Name))
		if receiverInst == nil {
			continue
		}
		if len(p.Channels) > 0 {
			if !stringSliceContains(p.Channels, msgChannel) {
				continue
			}
		} else if receiverInst.Name != arrivingInst.Name && !agentHasChannel(receiverInst, msgChannel) {
			continue
		}
		return receiverInst
	}

	// Preserve per-persona AllowedChats routing (e.g. Discord channel routing)
	// when no explicit channelReceiver is declared.
	if personaHasAllowedChatsOverride(arrivingPersona, msgChannel) {
		return arrivingInst
	}

	// Priority 2: first active persona bound to msgChannel.
	for i := range ens.Spec.AgentConfigs {
		p := &ens.Spec.AgentConfigs[i]
		if isPersonaExcluded(ens, p.Name) || !stringSliceContains(p.Channels, msgChannel) {
			continue
		}
		if personaHasDedicatedChannelConfig(p, msgChannel) || personaHasAllowedChatsOverride(p, msgChannel) {
			continue
		}
		if candidate := findAgentByName(agents, arrivingInst.Namespace, personaInstanceName(ens, p.Name)); candidate != nil {
			return candidate
		}
	}

	return arrivingInst
}

type mentionAlias struct {
	alias   string
	persona *sympoziumv1alpha1.AgentConfigSpec
}

// resolvePersonaMention checks text for an @mention addressing an active
// persona in ens (matching Name or DisplayName, case-insensitively).
//
// Mentions must be preceded by start-of-string or whitespace (so email
// addresses and URLs are ignored) and followed by end-of-string, whitespace, or
// punctuation (so "@analyst-2" never falsely matches "@analyst"). Platform
// broadcast keywords (@here, @channel, @everyone, @group) are ignored.
//
// When no known persona matches, a leading @<token> (optionally preceded by
// platform <@...> mentions such as a Slack bot mention) is reported in
// UnknownToken so the caller can emit a user-visible note while keeping the
// request on the receiver. Inline non-persona @words (e.g. "I'll be @home")
// are left untouched.
func resolvePersonaMention(ens *sympoziumv1alpha1.Ensemble, text string) personaMentionResult {
	if ens == nil || text == "" {
		return personaMentionResult{}
	}

	var aliases []mentionAlias
	for i := range ens.Spec.AgentConfigs {
		p := &ens.Spec.AgentConfigs[i]
		if isPersonaExcluded(ens, p.Name) {
			continue
		}
		if dn := strings.TrimSpace(p.DisplayName); dn != "" {
			aliases = append(aliases, mentionAlias{alias: dn, persona: p})
		}
		if name := strings.TrimSpace(p.Name); name != "" && !strings.EqualFold(name, strings.TrimSpace(p.DisplayName)) {
			aliases = append(aliases, mentionAlias{alias: name, persona: p})
		}
	}
	// Prefer longer aliases first so multi-word DisplayNames and longer prefixes
	// win before shorter prefixes at the same position.
	sort.SliceStable(aliases, func(i, j int) bool {
		return len(aliases[i].alias) > len(aliases[j].alias)
	})

	// Pass 1: leftmost boundary-anchored known persona mention.
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == '@' && isMentionStartBoundary(text, i) {
			rest := text[i+1:]
			if !isBroadcastMentionPrefix(rest) {
				for _, cand := range aliases {
					if matchesMentionAlias(rest, cand.alias) {
						stripped := stripMentionAt(text, i, len(cand.alias))
						return personaMentionResult{
							Persona:      cand.persona,
							StrippedText: stripped,
						}
					}
				}
			}
		}
		i += size
	}

	// Pass 2: check for a leading unknown @<token> (after optional <@...>
	// Slack/Discord user/bot mentions).
	trimmed := skipLeadingPlatformMentions(text)
	if strings.HasPrefix(trimmed, "@") {
		rest := trimmed[1:]
		tokenEnd := strings.IndexFunc(rest, unicode.IsSpace)
		rawToken := rest
		remainder := ""
		if tokenEnd >= 0 {
			rawToken = rest[:tokenEnd]
			remainder = strings.TrimSpace(rest[tokenEnd:])
		}
		token := strings.TrimRight(rawToken, ",.;:!?)]\"'")
		if token != "" && !strings.Contains(token, "@") {
			if _, isBroadcast := platformBroadcastMentions[strings.ToLower(token)]; !isBroadcast {
				return personaMentionResult{
					UnknownToken:   token,
					UnknownHasTask: hasTaskContent(remainder),
				}
			}
		}
	}

	return personaMentionResult{}
}

func isMentionStartBoundary(s string, atIdx int) bool {
	if atIdx == 0 {
		return true
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:atIdx])
	return unicode.IsSpace(prev)
}

func isMentionNameRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_'
}

func isBroadcastMentionPrefix(rest string) bool {
	end := strings.IndexFunc(rest, unicode.IsSpace)
	tok := rest
	if end >= 0 {
		tok = rest[:end]
	}
	tok = strings.TrimRight(tok, ",.;:!?)]\"'")
	_, ok := platformBroadcastMentions[strings.ToLower(tok)]
	return ok
}

func matchesMentionAlias(rest, alias string) bool {
	if len(rest) < len(alias) {
		return false
	}
	if !strings.EqualFold(rest[:len(alias)], alias) {
		return false
	}
	if len(rest) == len(alias) {
		return true
	}
	next, _ := utf8.DecodeRuneInString(rest[len(alias):])
	return !isMentionNameRune(next)
}

func stripMentionAt(text string, atIdx, aliasLen int) string {
	before := text[:atIdx]
	after := text[atIdx+1+aliasLen:]
	// Trim punctuation immediately attached to the mention (e.g. "@researcher, "
	// or "@researcher: ") when stripping it from the task.
	after = strings.TrimLeft(after, ",.;:!?")
	beforeTrimmed := strings.TrimRightFunc(before, unicode.IsSpace)
	afterTrimmed := strings.TrimLeftFunc(after, unicode.IsSpace)
	switch {
	case beforeTrimmed == "":
		return strings.TrimSpace(afterTrimmed)
	case afterTrimmed == "":
		return strings.TrimSpace(beforeTrimmed)
	default:
		return strings.TrimSpace(beforeTrimmed + " " + afterTrimmed)
	}
}

// skipLeadingPlatformMentions strips leading whitespace and leading Slack or
// Discord raw user/bot mention tokens such as "<@U01234567>" or "<@!12345>".
func skipLeadingPlatformMentions(s string) string {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	for strings.HasPrefix(s, "<@") {
		end := strings.IndexByte(s, '>')
		if end < 0 {
			break
		}
		if strings.ContainsFunc(s[:end], unicode.IsSpace) {
			break
		}
		s = strings.TrimLeftFunc(s[end+1:], unicode.IsSpace)
	}
	return s
}

// hasTaskContent reports whether text contains non-empty content beyond
// whitespace and leading raw platform <@...> mention tokens.
func hasTaskContent(text string) bool {
	return strings.TrimSpace(skipLeadingPlatformMentions(text)) != ""
}

// formatAvailablePersonas renders the active personas of ens for user-facing
// unknown-mention notes (e.g. "@lead, @researcher").
func formatAvailablePersonas(ens *sympoziumv1alpha1.Ensemble) string {
	if ens == nil {
		return ""
	}
	var names []string
	for _, p := range ens.Spec.AgentConfigs {
		if isPersonaExcluded(ens, p.Name) || strings.TrimSpace(p.Name) == "" {
			continue
		}
		names = append(names, "@"+p.Name)
	}
	return strings.Join(names, ", ")
}

func unknownPersonaNote(token string, ens *sympoziumv1alpha1.Ensemble, receiver *sympoziumv1alpha1.Agent, hasTask bool) string {
	available := formatAvailablePersonas(ens)
	if !hasTask {
		if available != "" {
			return fmt.Sprintf("Unknown persona @%s (available: %s).", token, available)
		}
		return fmt.Sprintf("Unknown persona @%s.", token)
	}
	receiverName := resolveAgentDisplayName(receiver)
	if available != "" {
		return fmt.Sprintf("Unknown persona @%s (available: %s) — handling with %s.", token, available, receiverName)
	}
	return fmt.Sprintf("Unknown persona @%s — handling with %s.", token, receiverName)
}
