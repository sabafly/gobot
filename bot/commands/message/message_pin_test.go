package message

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/i18n"
)

type pinMockServer struct {
	server *httptest.Server
	client *bot.Client

	mu               sync.Mutex
	requests         []capturedRequest
	activeMessages   map[snowflake.ID]bool
	deletedMessages  []snowflake.ID
	duplicateDeletes []snowflake.ID
	nextMsgID        atomic.Int64

	webhookGetStatus int
	onDeleteMessage  func(msgID snowflake.ID)
	onSendWebhook    func(msgID snowflake.ID)
}

func newPinTestEnv(t *testing.T, guildID, channelID, webhookID snowflake.ID) (*components.Components, *gorm.DB, *pinMockServer) {
	t.Helper()

	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("failed to load locales: %v", err)
	}

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})

	for _, model := range []any{
		&models.Guild{},
		&models.User{},
		&models.Member{},
		&models.WordSuffix{},
		&models.MessagePin{},
		&models.MessageRemind{},
	} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	if err := gdb.Create(&models.Guild{
		ID:     guildID,
		Name:   "test-guild",
		Locale: discord.LocaleEnglishUS,
	}).Error; err != nil {
		t.Fatalf("failed to seed guild: %v", err)
	}

	botAppID := snowflake.ID(100)
	discordutil.InvalidateWebhookCache(botAppID, channelID)
	t.Cleanup(func() {
		discordutil.InvalidateWebhookCache(botAppID, channelID)
	})
	m := &pinMockServer{
		activeMessages:   make(map[snowflake.ID]bool),
		webhookGetStatus: http.StatusOK,
	}
	m.nextMsgID.Store(1000)

	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.requests = append(m.requests, capturedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Body:   body,
		})
		webhookGetStatus := m.webhookGetStatus
		onDelete := m.onDeleteMessage
		onSend := m.onSendWebhook
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%d", channelID)):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       channelID.String(),
				"type":     int(discord.ChannelTypeGuildText),
				"guild_id": guildID.String(),
				"name":     "general",
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%d/webhooks", channelID)):
			if webhookGetStatus != http.StatusOK {
				w.WriteHeader(webhookGetStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code":    50013,
					"message": "Missing Permissions",
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":         webhookID.String(),
					"type":       int(discord.WebhookTypeIncoming),
					"channel_id": channelID.String(),
					"guild_id":   guildID.String(),
					"name":       "gobot",
					"token":      "mock-webhook-token",
					"user": map[string]any{
						"id":       botAppID.String(),
						"username": "gobot",
					},
				},
			})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, fmt.Sprintf("/channels/%d/messages/", channelID)):
			parts := strings.Split(r.URL.Path, "/")
			idVal, _ := strconv.ParseUint(parts[len(parts)-1], 10, 64)
			msgID := snowflake.ID(idVal)
			if onDelete != nil {
				onDelete(msgID)
			}
			m.mu.Lock()
			if m.activeMessages[msgID] {
				delete(m.activeMessages, msgID)
			} else {
				m.duplicateDeletes = append(m.duplicateDeletes, msgID)
			}
			m.deletedMessages = append(m.deletedMessages, msgID)
			m.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/users/@me/guilds/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/interactions/") && strings.HasSuffix(r.URL.Path, "/callback"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/webhooks/"):
			newID := snowflake.ID(m.nextMsgID.Add(1))
			if onSend != nil {
				onSend(newID)
			}
			m.mu.Lock()
			m.activeMessages[newID] = true
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         newID.String(),
				"channel_id": channelID.String(),
				"content":    "ok",
			})
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(m.server.Close)

	targetURL, err := url.Parse(m.server.URL)
	if err != nil {
		t.Fatalf("failed to parse mock server url: %v", err)
	}
	httpClient := &http.Client{
		Transport: &rewriteTransport{
			target: targetURL,
			base:   http.DefaultTransport,
		},
	}

	restClient := rest.New(rest.NewClient("Bot test-token", rest.WithHTTPClient(httpClient)))
	m.client = &bot.Client{
		ApplicationID: botAppID,
		Rest:          restClient,
		Caches:        cache.New(),
	}

	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return comp, gdb, m
}

func (m *pinMockServer) countRequests(method, pathSubstring string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, r := range m.requests {
		if r.Method == method && strings.Contains(r.Path, pathSubstring) {
			count++
		}
	}
	return count
}

func newGuildMessageCreateEvent(client *bot.Client, guildID, channelID, messageID, authorID snowflake.ID) *events.GuildMessageCreate {
	return &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    messageID,
			Message: discord.Message{
				ID:        messageID,
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "hello",
				Author: discord.User{
					ID:       authorID,
					Username: "tester",
				},
			},
		},
	}
}

func newPinDeleteInteractionEvent(t *testing.T, client *bot.Client, guildID, channelID, userID snowflake.ID) *events.ApplicationCommandInteractionCreate {
	t.Helper()
	raw := fmt.Sprintf(`{
		"id": "7100",
		"application_id": "100",
		"type": 2,
		"token": "tok-pin-delete",
		"version": 1,
		"guild_id": "%d",
		"channel": {"id": "%d", "type": 0},
		"locale": "en-US",
		"member": {"user": {"id": "%d", "username": "mod"}},
		"data": {
			"id": "8100",
			"name": "message",
			"type": 1,
			"options": [{
				"name": "pin",
				"type": 2,
				"options": [{"name": "delete", "type": 1}]
			}]
		}
	}`, guildID, channelID, userID)
	var inter discord.ApplicationCommandInteraction
	if err := json.Unmarshal([]byte(raw), &inter); err != nil {
		t.Fatalf("failed to unmarshal pin delete interaction: %v", err)
	}
	return &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: inter,
		Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, opts ...rest.RequestOpt) error {
			return client.Rest.CreateInteractionResponse(inter.ID(), inter.Token(), discord.InteractionResponse{
				Type: respType,
				Data: data,
			}, opts...)
		},
	}
}

func newPinCreateModalEvent(t *testing.T, client *bot.Client, guildID, channelID, userID snowflake.ID, content string) *events.ModalSubmitInteractionCreate {
	t.Helper()
	raw := fmt.Sprintf(`{
		"id": "7200",
		"application_id": "100",
		"type": 5,
		"token": "tok-pin-create",
		"version": 1,
		"guild_id": "%d",
		"channel": {"id": "%d", "type": 0},
		"locale": "en-US",
		"member": {"user": {"id": "%d", "username": "mod"}},
		"data": {
			"custom_id": "message:pin_create_modal",
			"components": [{
				"type": 1,
				"components": [{
					"type": 4,
					"custom_id": "content",
					"value": %q
				}]
			}]
		}
	}`, guildID, channelID, userID, content)
	var inter discord.ModalSubmitInteraction
	if err := json.Unmarshal([]byte(raw), &inter); err != nil {
		t.Fatalf("failed to unmarshal modal interaction: %v", err)
	}
	return &events.ModalSubmitInteractionCreate{
		GenericEvent:           events.NewGenericEvent(client, 0, 0),
		ModalSubmitInteraction: inter,
		Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, opts ...rest.RequestOpt) error {
			return client.Rest.CreateInteractionResponse(inter.ID(), inter.Token(), discord.InteractionResponse{
				Type: respType,
				Data: data,
			}, opts...)
		},
	}
}

func TestMessagePin_403DoesNotLeaveGuild(t *testing.T) {
	guildID := snowflake.ID(200)
	channelID := snowflake.ID(300)
	webhookID := snowflake.ID(400)
	userID := snowflake.ID(500)

	comp, gdb, mock := newPinTestEnv(t, guildID, channelID, webhookID)
	cmd := Command(comp)

	beforeID := snowflake.ID(1000)
	if err := gdb.Create(&models.MessagePin{
		GuildID:   guildID,
		ChannelID: channelID,
		Content:   "sticky",
		BeforeID:  &beforeID,
	}).Error; err != nil {
		t.Fatalf("failed to seed pin: %v", err)
	}

	mock.mu.Lock()
	mock.webhookGetStatus = http.StatusForbidden
	mock.mu.Unlock()

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() {
		slog.SetDefault(prevLogger)
	})

	ev := newGuildMessageCreateEvent(mock.client, guildID, channelID, snowflake.ID(9001), userID)
	if err := cmd.EventHandler(comp, ev); err != nil {
		t.Fatalf("expected nil error on HTTP 403 webhook lookup, got: %v", err)
	}

	if leaveCalls := mock.countRequests(http.MethodDelete, "/users/@me/guilds/"); leaveCalls != 0 {
		t.Fatalf("expected 0 LeaveGuild calls on HTTP 403, got %d", leaveCalls)
	}

	if sendCalls := mock.countRequests(http.MethodPost, "/webhooks/"); sendCalls != 0 {
		t.Fatalf("expected 0 webhook sends on HTTP 403, got %d", sendCalls)
	}

	var guildCount int64
	if err := gdb.Model(&models.Guild{}).Where("id = ?", guildID).Count(&guildCount).Error; err != nil {
		t.Fatalf("failed to count guild: %v", err)
	}
	if guildCount != 1 {
		t.Fatalf("expected guild record to remain intact, got count=%d", guildCount)
	}

	var pin models.MessagePin
	if err := gdb.Where("guild_id = ? AND channel_id = ?", guildID, channelID).First(&pin).Error; err != nil {
		t.Fatalf("expected pin record to remain intact, got error: %v", err)
	}
	if pin.BeforeID == nil || *pin.BeforeID != beforeID {
		t.Fatalf("expected pin BeforeID to remain %d, got %v", beforeID, pin.BeforeID)
	}

	logged := logBuf.String()
	if !strings.Contains(logged, "level=WARN") ||
		!strings.Contains(logged, fmt.Sprintf("guild_id=%d", guildID)) ||
		!strings.Contains(logged, fmt.Sprintf("channel_id=%d", channelID)) {
		t.Fatalf("expected structured warning log with guild_id and channel_id, got: %s", logged)
	}
}

func TestMessagePin_SingleWebhookLookupPerRepost(t *testing.T) {
	guildID := snowflake.ID(200)
	channelID := snowflake.ID(300)
	webhookID := snowflake.ID(400)
	userID := snowflake.ID(500)

	comp, gdb, mock := newPinTestEnv(t, guildID, channelID, webhookID)
	cmd := Command(comp)

	beforeID := snowflake.ID(1000)
	mock.activeMessages[beforeID] = true
	if err := gdb.Create(&models.MessagePin{
		GuildID:   guildID,
		ChannelID: channelID,
		Content:   "sticky",
		BeforeID:  &beforeID,
	}).Error; err != nil {
		t.Fatalf("failed to seed pin: %v", err)
	}

	ev := newGuildMessageCreateEvent(mock.client, guildID, channelID, snowflake.ID(9001), userID)
	if err := cmd.EventHandler(comp, ev); err != nil {
		t.Fatalf("EventHandler failed: %v", err)
	}

	webhookGets := mock.countRequests(http.MethodGet, fmt.Sprintf("/channels/%d/webhooks", channelID))
	if webhookGets != 1 {
		t.Fatalf("expected exactly 1 GET /webhooks call per repost, got %d", webhookGets)
	}
}

func TestMessagePin_ConcurrentGuildMessageCreate_NoDuplicateSticky(t *testing.T) {
	guildID := snowflake.ID(200)
	channelID := snowflake.ID(300)
	webhookID := snowflake.ID(400)
	userID := snowflake.ID(500)

	comp, gdb, mock := newPinTestEnv(t, guildID, channelID, webhookID)
	cmd := Command(comp)

	beforeID := snowflake.ID(1000)
	mock.activeMessages[beforeID] = true
	if err := gdb.Create(&models.User{
		ID:   userID,
		Name: "tester",
	}).Error; err != nil {
		t.Fatalf("failed to seed user: %v", err)
	}
	if err := gdb.Create(&models.MessagePin{
		GuildID:   guildID,
		ChannelID: channelID,
		Content:   "sticky",
		BeforeID:  &beforeID,
	}).Error; err != nil {
		t.Fatalf("failed to seed pin: %v", err)
	}

	mock.mu.Lock()
	mock.onDeleteMessage = func(_ snowflake.ID) {
		time.Sleep(5 * time.Millisecond)
	}
	mock.onSendWebhook = func(_ snowflake.ID) {
		time.Sleep(5 * time.Millisecond)
	}
	mock.mu.Unlock()

	const workers = 5
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			ev := newGuildMessageCreateEvent(mock.client, guildID, channelID, snowflake.ID(9100+idx), userID)
			if err := cmd.EventHandler(comp, ev); err != nil {
				errCh <- err
			}
		}(i)
	}

	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent GuildMessageCreate failed: %v", err)
	}

	var pin models.MessagePin
	if err := gdb.Where("guild_id = ? AND channel_id = ?", guildID, channelID).First(&pin).Error; err != nil {
		t.Fatalf("failed to load pin: %v", err)
	}
	if pin.BeforeID == nil {
		t.Fatalf("expected non-nil BeforeID")
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.duplicateDeletes) != 0 {
		t.Fatalf("expected no duplicate deletes of stale BeforeID, got %v", mock.duplicateDeletes)
	}
	if len(mock.activeMessages) != 1 {
		t.Fatalf("expected exactly 1 active sticky message, got %d: %v", len(mock.activeMessages), mock.activeMessages)
	}
	if !mock.activeMessages[*pin.BeforeID] {
		t.Fatalf("expected active sticky message to match DB BeforeID %d, active=%v", *pin.BeforeID, mock.activeMessages)
	}
	if len(pin.RateLimit.Limit) < 2 {
		t.Fatalf("expected RateLimit timestamps to be persisted, got %d entries", len(pin.RateLimit.Limit))
	}
}

func TestMessagePin_DeleteDuringConcurrentMessageCreate_NoResurrection(t *testing.T) {
	t.Run("delete_acquires_lock_before_waiting_message_create", func(t *testing.T) {
		guildID := snowflake.ID(200)
		channelID := snowflake.ID(300)
		webhookID := snowflake.ID(400)
		userID := snowflake.ID(500)

		comp, gdb, mock := newPinTestEnv(t, guildID, channelID, webhookID)
		cmd := Command(comp)

		beforeID := snowflake.ID(1000)
		mock.activeMessages[beforeID] = true
		if err := gdb.Create(&models.MessagePin{
			GuildID:   guildID,
			ChannelID: channelID,
			Content:   "sticky",
			BeforeID:  &beforeID,
		}).Error; err != nil {
			t.Fatalf("failed to seed pin: %v", err)
		}

		inDelete := make(chan struct{})
		releaseDelete := make(chan struct{})
		mock.mu.Lock()
		mock.onDeleteMessage = func(_ snowflake.ID) {
			close(inDelete)
			<-releaseDelete
		}
		mock.mu.Unlock()

		var wg sync.WaitGroup
		errCh := make(chan error, 2)

		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := newPinDeleteInteractionEvent(t, mock.client, guildID, channelID, userID)
			if err := cmd.CommandHandlers["/message/pin/delete"].Handler()(comp, ev); err != nil {
				errCh <- err
			}
		}()

		<-inDelete

		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := newGuildMessageCreateEvent(mock.client, guildID, channelID, snowflake.ID(9201), userID)
			if err := cmd.EventHandler(comp, ev); err != nil {
				errCh <- err
			}
		}()

		// Give GuildMessageCreate time to block on the channel mutex.
		time.Sleep(20 * time.Millisecond)
		close(releaseDelete)
		wg.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatalf("handler failed: %v", err)
		}

		var count int64
		if err := gdb.Model(&models.MessagePin{}).Where("channel_id = ?", channelID).Count(&count).Error; err != nil {
			t.Fatalf("failed to count pins: %v", err)
		}
		if count != 0 {
			t.Fatalf("expected deleted pin not to be resurrected, got count=%d", count)
		}

		mock.mu.Lock()
		defer mock.mu.Unlock()
		if len(mock.activeMessages) != 0 {
			t.Fatalf("expected 0 active sticky messages after delete, got %v", mock.activeMessages)
		}
	})

	t.Run("message_create_holds_lock_while_delete_waits", func(t *testing.T) {
		guildID := snowflake.ID(200)
		channelID := snowflake.ID(300)
		webhookID := snowflake.ID(400)
		userID := snowflake.ID(500)

		comp, gdb, mock := newPinTestEnv(t, guildID, channelID, webhookID)
		cmd := Command(comp)

		beforeID := snowflake.ID(1000)
		mock.activeMessages[beforeID] = true
		if err := gdb.Create(&models.MessagePin{
			GuildID:   guildID,
			ChannelID: channelID,
			Content:   "sticky",
			BeforeID:  &beforeID,
		}).Error; err != nil {
			t.Fatalf("failed to seed pin: %v", err)
		}

		inSend := make(chan struct{})
		releaseSend := make(chan struct{})
		mock.mu.Lock()
		mock.onSendWebhook = func(_ snowflake.ID) {
			close(inSend)
			<-releaseSend
		}
		mock.mu.Unlock()

		var wg sync.WaitGroup
		errCh := make(chan error, 2)

		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := newGuildMessageCreateEvent(mock.client, guildID, channelID, snowflake.ID(9202), userID)
			if err := cmd.EventHandler(comp, ev); err != nil {
				errCh <- err
			}
		}()

		<-inSend

		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := newPinDeleteInteractionEvent(t, mock.client, guildID, channelID, userID)
			if err := cmd.CommandHandlers["/message/pin/delete"].Handler()(comp, ev); err != nil {
				errCh <- err
			}
		}()

		time.Sleep(20 * time.Millisecond)
		close(releaseSend)
		wg.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatalf("handler failed: %v", err)
		}

		var count int64
		if err := gdb.Model(&models.MessagePin{}).Where("channel_id = ?", channelID).Count(&count).Error; err != nil {
			t.Fatalf("failed to count pins: %v", err)
		}
		if count != 0 {
			t.Fatalf("expected pin to be deleted, got count=%d", count)
		}

		mock.mu.Lock()
		defer mock.mu.Unlock()
		if len(mock.activeMessages) != 0 {
			t.Fatalf("expected 0 active sticky messages after serialized delete, got %v", mock.activeMessages)
		}
	})

	t.Run("updates_does_not_resurrect_deleted_row", func(t *testing.T) {
		guildID := snowflake.ID(200)
		channelID := snowflake.ID(300)
		webhookID := snowflake.ID(400)
		userID := snowflake.ID(500)

		comp, gdb, mock := newPinTestEnv(t, guildID, channelID, webhookID)
		cmd := Command(comp)

		beforeID := snowflake.ID(1000)
		mock.activeMessages[beforeID] = true
		pin := models.MessagePin{
			GuildID:   guildID,
			ChannelID: channelID,
			Content:   "sticky",
			BeforeID:  &beforeID,
		}
		if err := gdb.Create(&pin).Error; err != nil {
			t.Fatalf("failed to seed pin: %v", err)
		}

		// Simulate out-of-band deletion while GuildMessageCreate is in-flight before DB update.
		mock.mu.Lock()
		mock.onSendWebhook = func(_ snowflake.ID) {
			_ = gdb.Where("id = ?", pin.ID).Delete(&models.MessagePin{}).Error
		}
		mock.mu.Unlock()

		ev := newGuildMessageCreateEvent(mock.client, guildID, channelID, snowflake.ID(9203), userID)
		if err := cmd.EventHandler(comp, ev); err != nil {
			t.Fatalf("GuildMessageCreate failed: %v", err)
		}

		var count int64
		if err := gdb.Model(&models.MessagePin{}).Where("channel_id = ?", channelID).Count(&count).Error; err != nil {
			t.Fatalf("failed to count pins: %v", err)
		}
		if count != 0 {
			t.Fatalf("expected targeted Updates not to resurrect deleted pin row, got count=%d", count)
		}
	})
}

func TestMessagePin_GuildMessageDelete_BlockingLock(t *testing.T) {
	t.Run("ignores_superseded_before_id_after_waiting_for_lock", func(t *testing.T) {
		guildID := snowflake.ID(200)
		channelID := snowflake.ID(300)
		webhookID := snowflake.ID(400)
		userID := snowflake.ID(500)

		comp, gdb, mock := newPinTestEnv(t, guildID, channelID, webhookID)
		cmd := Command(comp)

		beforeID := snowflake.ID(1000)
		mock.activeMessages[beforeID] = true
		if err := gdb.Create(&models.MessagePin{
			GuildID:   guildID,
			ChannelID: channelID,
			Content:   "sticky",
			BeforeID:  &beforeID,
		}).Error; err != nil {
			t.Fatalf("failed to seed pin: %v", err)
		}

		inSend := make(chan struct{})
		releaseSend := make(chan struct{})
		mock.mu.Lock()
		mock.onSendWebhook = func(_ snowflake.ID) {
			close(inSend)
			<-releaseSend
		}
		mock.mu.Unlock()

		var wg sync.WaitGroup
		errCh := make(chan error, 2)

		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := newGuildMessageCreateEvent(mock.client, guildID, channelID, snowflake.ID(9301), userID)
			if err := cmd.EventHandler(comp, ev); err != nil {
				errCh <- err
			}
		}()

		<-inSend

		deleteDone := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(deleteDone)
			ev := &events.GuildMessageDelete{
				GenericGuildMessage: &events.GenericGuildMessage{
					GenericEvent: events.NewGenericEvent(mock.client, 0, 0),
					GuildID:      guildID,
					ChannelID:    channelID,
					MessageID:    beforeID,
					Message: discord.Message{
						ID:        beforeID,
						ChannelID: channelID,
						WebhookID: &webhookID,
					},
				},
			}
			if err := cmd.EventHandler(comp, ev); err != nil {
				errCh <- err
			}
		}()

		// GuildMessageDelete must block on Lock(), not return early via TryLock().
		select {
		case <-deleteDone:
			t.Fatalf("expected GuildMessageDelete to wait for channel lock instead of returning early")
		case <-time.After(25 * time.Millisecond):
		}

		close(releaseSend)
		wg.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatalf("handler failed: %v", err)
		}

		var pin models.MessagePin
		if err := gdb.Where("guild_id = ? AND channel_id = ?", guildID, channelID).First(&pin).Error; err != nil {
			t.Fatalf("expected pin to still exist after superseded delete event, got: %v", err)
		}
		if pin.BeforeID == nil || *pin.BeforeID == beforeID {
			t.Fatalf("expected pin BeforeID to be updated to new sticky message, got %v", pin.BeforeID)
		}
	})

	t.Run("deletes_pin_on_manual_delete_even_when_lock_initially_busy", func(t *testing.T) {
		guildID := snowflake.ID(200)
		channelID := snowflake.ID(300)
		webhookID := snowflake.ID(400)

		comp, gdb, mock := newPinTestEnv(t, guildID, channelID, webhookID)
		cmd := Command(comp)

		beforeID := snowflake.ID(1000)
		if err := gdb.Create(&models.MessagePin{
			GuildID:   guildID,
			ChannelID: channelID,
			Content:   "sticky",
			BeforeID:  &beforeID,
		}).Error; err != nil {
			t.Fatalf("failed to seed pin: %v", err)
		}

		// Hold the channel mutex to simulate another handler currently running.
		mu := comp.GetLock("message_pin").Mutex(channelID)
		mu.Lock()

		deleteDone := make(chan error, 1)
		go func() {
			ev := &events.GuildMessageDelete{
				GenericGuildMessage: &events.GenericGuildMessage{
					GenericEvent: events.NewGenericEvent(mock.client, 0, 0),
					GuildID:      guildID,
					ChannelID:    channelID,
					MessageID:    beforeID,
					Message: discord.Message{
						ID:        beforeID,
						ChannelID: channelID,
						WebhookID: &webhookID,
					},
				},
			}
			deleteDone <- cmd.EventHandler(comp, ev)
		}()

		select {
		case err := <-deleteDone:
			t.Fatalf("expected GuildMessageDelete to wait on mutex, returned early with %v", err)
		case <-time.After(25 * time.Millisecond):
		}

		mu.Unlock()

		if err := <-deleteDone; err != nil {
			t.Fatalf("GuildMessageDelete failed: %v", err)
		}

		var count int64
		if err := gdb.Model(&models.MessagePin{}).Where("channel_id = ?", channelID).Count(&count).Error; err != nil {
			t.Fatalf("failed to count pins: %v", err)
		}
		if count != 0 {
			t.Fatalf("expected manual sticky message deletion to remove pin row, got count=%d", count)
		}
	})
}

func TestMessagePin_PinCreateModal_SerializedWithMessageCreate(t *testing.T) {
	guildID := snowflake.ID(200)
	channelID := snowflake.ID(300)
	webhookID := snowflake.ID(400)
	userID := snowflake.ID(500)

	comp, gdb, mock := newPinTestEnv(t, guildID, channelID, webhookID)
	cmd := Command(comp)

	oldBeforeID := snowflake.ID(1000)
	mock.activeMessages[oldBeforeID] = true
	if err := gdb.Create(&models.MessagePin{
		GuildID:   guildID,
		ChannelID: channelID,
		Content:   "old pin",
		BeforeID:  &oldBeforeID,
	}).Error; err != nil {
		t.Fatalf("failed to seed old pin: %v", err)
	}

	inModalSend := make(chan struct{})
	releaseModalSend := make(chan struct{})
	var sendOnce sync.Once
	mock.mu.Lock()
	mock.onSendWebhook = func(_ snowflake.ID) {
		sendOnce.Do(func() {
			close(inModalSend)
			<-releaseModalSend
		})
	}
	mock.mu.Unlock()

	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		ev := newPinCreateModalEvent(t, mock.client, guildID, channelID, userID, "new pin")
		if err := cmd.ModalHandlers["message:pin_create_modal"].Handler()(comp, ev); err != nil {
			errCh <- err
		}
	}()

	<-inModalSend

	wg.Add(1)
	go func() {
		defer wg.Done()
		ev := newGuildMessageCreateEvent(mock.client, guildID, channelID, snowflake.ID(9401), userID)
		if err := cmd.EventHandler(comp, ev); err != nil {
			errCh <- err
		}
	}()

	time.Sleep(20 * time.Millisecond)
	close(releaseModalSend)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("handler failed: %v", err)
	}

	var pins []models.MessagePin
	if err := gdb.Where("channel_id = ?", channelID).Find(&pins).Error; err != nil {
		t.Fatalf("failed to query pins: %v", err)
	}
	if len(pins) != 1 {
		t.Fatalf("expected exactly 1 pin row, got %d", len(pins))
	}
	if pins[0].Content != "new pin" {
		t.Fatalf("expected pin content %q, got %q", "new pin", pins[0].Content)
	}
	if pins[0].BeforeID == nil {
		t.Fatalf("expected non-nil BeforeID")
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.activeMessages) != 1 {
		t.Fatalf("expected exactly 1 active sticky message, got %d: %v", len(mock.activeMessages), mock.activeMessages)
	}
	if !mock.activeMessages[*pins[0].BeforeID] {
		t.Fatalf("expected active sticky message to match DB BeforeID %d, active=%v", *pins[0].BeforeID, mock.activeMessages)
	}
}
