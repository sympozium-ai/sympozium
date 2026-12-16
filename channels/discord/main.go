// Package main is the entry point for the Discord channel pod.
// Uses discordgo for the Discord Gateway WebSocket connection.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/sympozium-ai/sympozium/internal/channel"
	"github.com/sympozium-ai/sympozium/internal/eventbus"
)

// DiscordChannel implements the Discord Gateway channel via discordgo.
type DiscordChannel struct {
	channel.BaseChannel
	session *discordgo.Session
	log     logr.Logger
	healthy bool
}

// errEmptyChatID is returned when an outbound message has no target channel.
// Sending it anyway makes discordgo POST to /channels//messages, which Discord
// answers with an opaque "405 Method Not Allowed".
var errEmptyChatID = errors.New("outbound message has no chatId")

func main() {
	var instanceName string
	var eventBusURL string
	var botToken string
	var listenAddr string

	flag.StringVar(&instanceName, "instance", os.Getenv("INSTANCE_NAME"), "Agent name")
	flag.StringVar(&eventBusURL, "event-bus-url", os.Getenv("EVENT_BUS_URL"), "Event bus URL")
	flag.StringVar(&botToken, "bot-token", os.Getenv("DISCORD_BOT_TOKEN"), "Discord bot token")
	flag.StringVar(&listenAddr, "addr", ":8080", "Listen address for health endpoint")
	flag.Parse()

	if botToken == "" {
		fmt.Fprintln(os.Stderr, "DISCORD_BOT_TOKEN is required")
		os.Exit(1)
	}

	log := zap.New(zap.UseDevMode(false)).WithName("channel-discord")

	// Channels deliberately use core NATS so their credential can be scoped to
	// channel subjects without JetStream management permissions; publishes are
	// still captured by the sympozium JetStream stream.
	bus, err := eventbus.NewCoreNATSEventBus(eventBusURL)
	if err != nil {
		log.Error(err, "failed to connect to event bus")
		os.Exit(1)
	}
	defer bus.Close()

	// Create Discord session
	dg, err := discordgo.New("Bot " + botToken)
	if err != nil {
		log.Error(err, "failed to create discord session")
		os.Exit(1)
	}

	dc := &DiscordChannel{
		BaseChannel: channel.BaseChannel{
			ChannelType:  "discord",
			InstanceName: instanceName,
			EventBus:     bus,
		},
		session: dg,
		log:     log,
	}

	// Set intents — we need guild messages and DMs
	dg.Identify.Intents = discordgo.IntentsGuildMessages | discordgo.IntentsDirectMessages | discordgo.IntentMessageContent

	// Register message handler
	dg.AddHandler(dc.messageCreate)

	// Open WebSocket connection
	if err := dg.Open(); err != nil {
		log.Error(err, "failed to open discord gateway")
		os.Exit(1)
	}
	defer dg.Close()

	dc.healthy = true
	log.Info("Discord channel connected", "instance", instanceName, "user", botUsername(dg))
	_ = dc.PublishHealth(context.Background(), channel.HealthStatus{Connected: true})

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	go dc.handleOutbound(ctx)

	// Health server
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if dc.healthy {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})

	server := &http.Server{
		Addr:              listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = server.Shutdown(shutdownCtx)
	}()

	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Error(err, "health server failed")
	}
}

// botUsername returns the connected bot's username without panicking when
// discordgo's asynchronous READY event has not yet populated s.State.User.
func botUsername(s *discordgo.Session) string {
	if s == nil {
		return "unknown"
	}
	if s.State != nil && s.State.User != nil && s.State.User.Username != "" {
		return s.State.User.Username
	}
	if u, err := s.User("@me"); err == nil && u != nil && u.Username != "" {
		return u.Username
	}
	return "unknown"
}

// botUserID returns the connected bot's user ID, or "" if State.User is not
// populated yet.
func botUserID(s *discordgo.Session) string {
	if s != nil && s.State != nil && s.State.User != nil {
		return s.State.User.ID
	}
	return ""
}

// messageCreate is the discordgo handler for MESSAGE_CREATE events.
func (dc *DiscordChannel) messageCreate(s *discordgo.Session, m *discordgo.MessageCreate) {
	// Ignore messages from the bot itself, and from any other bot or webhook.
	// Without the bot/webhook filter, two bots sharing a channel ping-pong
	// replies forever, burning LLM spend.
	if m == nil || m.Author == nil || m.Author.Bot || m.WebhookID != "" {
		return
	}
	if selfID := botUserID(s); selfID != "" && m.Author.ID == selfID {
		return
	}

	// Skip empty messages
	if m.Content == "" {
		return
	}

	msg := channel.InboundMessage{
		SenderID:   m.Author.ID,
		SenderName: m.Author.Username,
		ChatID:     m.ChannelID,
		Text:       m.Content,
		Metadata: map[string]string{
			"messageId": m.ID,
			"guildId":   m.GuildID,
		},
	}

	if err := dc.PublishInbound(context.Background(), msg); err != nil {
		fmt.Fprintf(os.Stderr, "failed to publish inbound: %v\n", err)
	}
}

// handleOutbound subscribes to outbound messages and sends them via Discord.
func (dc *DiscordChannel) handleOutbound(ctx context.Context) {
	events, err := dc.SubscribeOutbound(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to subscribe to outbound: %v\n", err)
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case event := <-events:
			var msg channel.OutboundMessage
			if err := json.Unmarshal(event.Data, &msg); err != nil {
				continue
			}
			if msg.Channel != "discord" {
				continue
			}
			dc.deliver(msg)
		}
	}
}

// deliver sends one outbound message and logs the attempt and its result, so
// a delivery failure is visible in the pod logs rather than hidden behind the
// channel's CONNECTED status.
func (dc *DiscordChannel) deliver(msg channel.OutboundMessage) {
	dc.log.Info("delivering discord message", "chatId", msg.ChatID, "length", len(msg.Text))
	if err := dc.sendMessage(msg); err != nil {
		dc.log.Error(err, "failed to deliver discord message", "chatId", msg.ChatID)
		return
	}
	dc.log.Info("delivered discord message", "chatId", msg.ChatID)
}

// sendMessage sends a message to a Discord channel.
func (dc *DiscordChannel) sendMessage(msg channel.OutboundMessage) error {
	if msg.ChatID == "" {
		return errEmptyChatID
	}
	_, err := dc.session.ChannelMessageSend(msg.ChatID, msg.Text)
	return err
}
