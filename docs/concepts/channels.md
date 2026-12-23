# Channels

Channels connect Sympozium to external messaging platforms. Each channel runs as a dedicated Kubernetes Deployment. Messages flow through NATS JetStream and are routed to AgentRuns by the channel router.

## Supported Channels

| Channel | Protocol | Self-chat | Status |
|---------|----------|-----------|--------|
| **WhatsApp** | WhatsApp Web (multidevice) via `whatsmeow` | Owner can message themselves to interact with agents | **Stable** |
| **Telegram** | Bot API (`tgbotapi`) | Owner can message themselves to interact with agents | **Stable** |
| **Discord** | Gateway WebSocket (`discordgo`) | — | **Alpha** |
| **Slack** | Socket Mode (`slack-go`) | — | **Alpha** |

!!! info
    **Stable** — tested and actively used. **Alpha** — implemented but not yet production-tested.

Channels are optional. You can always interact through the TUI, web dashboard, or by creating AgentRun CRs directly with kubectl.

## Connecting Channels

Connect channels during onboarding or via the TUI edit modal:

| Channel | How to connect |
|---------|----------------|
| **Telegram** | Create a bot with [@BotFather](https://t.me/BotFather), get the token, pass it during onboarding or set it in the Agent channel config |
| **Slack** | Create a Slack app with Socket Mode enabled, add the bot/app token during onboarding |
| **Discord** | Create a Discord bot, grab the token, and connect it during onboarding |
| **WhatsApp** | Use the WhatsApp Business API — Sympozium displays a QR code in the TUI for pairing |

## Slack Setup (Socket Mode)

For reliable Slack connectivity, configure your Slack app with both tokens and required app settings:

- Provide both secrets in the channel secret:
    - `SLACK_BOT_TOKEN` (`xoxb-...`)
    - `SLACK_APP_TOKEN` (`xapp-...`)
- Enable **App Home → Messages Tab** and allow users to message the app
- Enable **Socket Mode**
- Add bot event subscriptions:
    - `message.im`
    - `message.channels`
    - `app_mention`
- For per-message sender attribution in multi-agent Ensembles (one bot posting as distinct agent identities), add the `chat:write.customize` bot scope
- Reinstall the app after changing scopes or event subscriptions

!!! warning
    If `SLACK_APP_TOKEN` is omitted, Sympozium falls back to Slack Events API mode, which requires a publicly reachable webhook URL.

## Ensemble Channel Receiver and `@mention` Routing

In a multi-persona [Ensemble](ensembles.md), you can designate one persona as the default front-door receiver for inbound channel messages and address sibling personas directly with `@<name>` or `@<displayName>`.

### Designating the receiver

Set `channelReceiver: true` on one entry under `spec.agentConfigs`:

```yaml
apiVersion: sympozium.ai/v1alpha1
kind: Ensemble
spec:
  channelConfigs:
    slack: slack-bot-secret
  agentConfigs:
    - name: lead
      displayName: Lead
      channelReceiver: true
      channels: ["slack"]
    - name: researcher
      displayName: Researcher
      channels: ["slack"]
```

- **At most one receiver per Ensemble:** the CRD enforces `self.filter(c, has(c.channelReceiver) && c.channelReceiver).size() <= 1` with CEL validation, so applying an Ensemble with more than one `channelReceiver: true` is **rejected at admission**.
- **Channel-agnostic:** `channelReceiver` applies to whichever channel types that persona is bound to (for example Slack or Discord) without affecting personas bound to other channels or dedicated per-persona `channelConfigs` secrets.
- **Fallback when unset:** if no persona sets `channelReceiver: true`, inbound messages stay on the arriving Agent, preserving existing behaviour for all Ensembles.

### Addressing teammates with `@mention`

When an inbound message arrives at an Ensemble, the channel router:

1. **Enforces access control and mute/trigger rules on the front-door receiver first.** Mentioning another persona (`@researcher ...`) can never bypass `allowedSenders`, `allowedChats`, `deniedSenders`, or muted chats on the receiver.
2. **Matches `@<name>` or `@<displayName>` (case-insensitive)** against active (non-excluded) personas in the Ensemble. Trailing punctuation such as `@researcher,` or `@Researcher:` is trimmed, email addresses and URLs (`user@example.com`) are ignored, and chat broadcast keywords (`@here`, `@channel`, `@everyone`, `@group`) are ignored.
3. **Verifies the target persona's own channel binding and access rules before delegating.** The addressed persona must be bound to the inbound channel type and pass its own `channelAccessControl` rules (`allowedChats`, `allowedSenders`, `deniedSenders`); otherwise the router posts an in-thread note and keeps the request on the front-door receiver.
4. **Strips the mention and runs the addressed persona.** If nothing remains after stripping the mention (for example a bare `"@researcher"`), no empty `AgentRun` is created.
5. **Handles near-miss unknown leading `@mentions` safely.** If a message begins with an unrecognised `@name` that is close to an active channel-bound persona name (such as `"@resercher check prod"`), the router posts a short in-thread note suggesting the closest persona and keeps the request on the front-door receiver so it is still answered. Ordinary group `@username` mentions (including bare `"@alice"` on Telegram or WhatsApp) and casual inline `@words` (such as `"I'll be @home tomorrow"`) are left untouched.
6. **Routes replies back through the originating channel pod** (`sympozium.ai/reply-instance`), attributed under the handling persona's `displayName` (`Username`).

See [`examples/yaml/ensemble-channel-routing.yaml`](../../examples/yaml/ensemble-channel-routing.yaml) for a complete manifest.
