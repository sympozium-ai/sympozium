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
	// with a leading @<token> that is close to an active persona name bound to
	// the channel (likely a typo rather than an ordinary @username).
	UnknownToken string
	// ClosestPersona is the active persona name closest to UnknownToken.
	ClosestPersona string
	// UnknownHasTask reports whether non-empty task content remains after a
	// leading close-match unknown @<token>.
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
	if inst == nil {
		return false
	}
	for i := range inst.Spec.Channels {
		if inst.Spec.Channels[i].Type == ch {
			return true
		}
	}
	return false
}

// personaBoundToChannel reports whether a persona is bound to msgChannel via
// either its Ensemble AgentConfigSpec.Channels list or its stamped Agent's
// Spec.Channels list.
func personaBoundToChannel(p *sympoziumv1alpha1.AgentConfigSpec, inst *sympoziumv1alpha1.Agent, msgChannel string) bool {
	if msgChannel == "" {
		return false
	}
	if p != nil && stringSliceContains(p.Channels, msgChannel) {
		return true
	}
	return agentHasChannel(inst, msgChannel)
}

func personaHasDedicatedChannelConfig(p *sympoziumv1alpha1.AgentConfigSpec, ch string) bool {
	if p == nil || p.ChannelConfigs == nil {
		return false
	}
	return strings.TrimSpace(p.ChannelConfigs[ch]) != ""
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
//   - If an active persona sets channelReceiver: true and is bound to
//     msgChannel (or has no explicit per-persona channel list while its Agent
//     carries msgChannel), that persona is the front door — unless arrivingInst
//     uses a dedicated per-persona channel secret of its own.
//   - When no persona sets channelReceiver: true (or none is bound to
//     msgChannel), arrivingInst remains the front door so existing Ensembles
//     retain their current behaviour.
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
// UnknownToken only when it is close to an active persona name bound to
// msgChannel. Ordinary group @usernames (e.g. "@alice can you..." or bare
// "@alice" on Telegram/WhatsApp) and inline casual @words are left untouched.
func resolvePersonaMention(
	ens *sympoziumv1alpha1.Ensemble,
	msgChannel string,
	namespace string,
	agents []sympoziumv1alpha1.Agent,
	text string,
) personaMentionResult {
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

	// Pass 2: check for a leading @<token> that looks like a near-miss typo of
	// an active persona bound to msgChannel.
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
				if closest, ok := closestChannelPersona(ens, msgChannel, namespace, agents, token); ok {
					return personaMentionResult{
						UnknownToken:   token,
						ClosestPersona: closest,
						UnknownHasTask: hasTaskContent(remainder),
					}
				}
			}
		}
	}

	return personaMentionResult{}
}

// closestChannelPersona returns the active persona bound to msgChannel whose
// Name or single-word DisplayName is close to token (a plausible typo), or
// ("", false) when token is unrelated (e.g. an ordinary @username).
func closestChannelPersona(
	ens *sympoziumv1alpha1.Ensemble,
	msgChannel string,
	namespace string,
	agents []sympoziumv1alpha1.Agent,
	token string,
) (string, bool) {
	tok := strings.ToLower(strings.TrimSpace(token))
	tokRunes := []rune(tok)
	if len(tokRunes) < 3 {
		return "", false
	}

	bestName := ""
	bestDist := 0
	found := false

	for i := range ens.Spec.AgentConfigs {
		p := &ens.Spec.AgentConfigs[i]
		if isPersonaExcluded(ens, p.Name) || strings.TrimSpace(p.Name) == "" {
			continue
		}
		inst := findAgentByName(agents, namespace, personaInstanceName(ens, p.Name))
		if !personaBoundToChannel(p, inst, msgChannel) {
			continue
		}

		cands := []string{strings.ToLower(strings.TrimSpace(p.Name))}
		if dn := strings.ToLower(strings.TrimSpace(p.DisplayName)); dn != "" && !strings.ContainsFunc(dn, unicode.IsSpace) && dn != cands[0] {
			cands = append(cands, dn)
		}

		for _, cand := range cands {
			candRunes := []rune(cand)
			dist := levenshteinRunes(tokRunes, candRunes)
			if !isCloseMentionToken(tok, tokRunes, cand, candRunes, dist) {
				continue
			}
			if !found || dist < bestDist {
				found = true
				bestDist = dist
				bestName = p.Name
			}
		}
	}

	return bestName, found
}

func isCloseMentionToken(tok string, tokRunes []rune, cand string, candRunes []rune, dist int) bool {
	if dist == 0 {
		return false
	}
	if len(candRunes) >= 3 && len(candRunes) <= 4 && dist == 1 {
		return true
	}
	if len(candRunes) >= 5 && dist <= 2 {
		return true
	}
	if len(tokRunes) >= 4 && len(candRunes) >= 4 && (strings.HasPrefix(cand, tok) || strings.HasPrefix(tok, cand)) {
		return true
	}
	return false
}

func levenshteinRunes(a, b []rune) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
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

// formatAvailablePersonasForChannel renders the active personas of ens that
// are bound to msgChannel for user-facing unknown-mention notes.
func formatAvailablePersonasForChannel(
	ens *sympoziumv1alpha1.Ensemble,
	msgChannel string,
	namespace string,
	agents []sympoziumv1alpha1.Agent,
) string {
	if ens == nil {
		return ""
	}
	var names []string
	for i := range ens.Spec.AgentConfigs {
		p := &ens.Spec.AgentConfigs[i]
		if isPersonaExcluded(ens, p.Name) || strings.TrimSpace(p.Name) == "" {
			continue
		}
		inst := findAgentByName(agents, namespace, personaInstanceName(ens, p.Name))
		if !personaBoundToChannel(p, inst, msgChannel) {
			continue
		}
		names = append(names, "@"+p.Name)
	}
	return strings.Join(names, ", ")
}

func unknownPersonaNote(
	token string,
	closest string,
	available string,
	receiver *sympoziumv1alpha1.Agent,
	hasTask bool,
) string {
	var hint string
	switch {
	case closest != "" && available != "":
		hint = fmt.Sprintf(" (did you mean @%s? available: %s)", closest, available)
	case closest != "":
		hint = fmt.Sprintf(" (did you mean @%s?)", closest)
	case available != "":
		hint = fmt.Sprintf(" (available: %s)", available)
	}
	if !hasTask {
		return fmt.Sprintf("Unknown persona @%s%s.", token, hint)
	}
	return fmt.Sprintf("Unknown persona @%s%s — handling with %s.", token, hint, resolveAgentDisplayName(receiver))
}
