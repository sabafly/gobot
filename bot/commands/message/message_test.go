package message

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/uuidv7"
)

func createSQLiteTable(db *gorm.DB, model any) error {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil {
		return err
	}
	tableName := stmt.Schema.Table
	var columns []string
	var pks []string
	for _, field := range stmt.Schema.Fields {
		if field.DBName == "" {
			continue
		}
		colType := "TEXT"
		switch field.GORMDataType {
		case "int", "uint":
			colType = "INTEGER"
		case "float":
			colType = "REAL"
		case "time":
			colType = "DATETIME"
		}
		if field.PrimaryKey {
			pks = append(pks, fmt.Sprintf("`%s`", field.DBName))
		}
		columns = append(columns, fmt.Sprintf("`%s` %s", field.DBName, colType))
	}
	var pkConstraint string
	if len(pks) > 0 {
		pkConstraint = fmt.Sprintf(", PRIMARY KEY (%s)", strings.Join(pks, ", "))
	}
	query := fmt.Sprintf("CREATE TABLE `%s` (%s%s)", tableName, strings.Join(columns, ", "), pkConstraint)
	return db.Exec(query).Error
}

type capturedRequest struct {
	Method string
	Path   string
	Body   []byte
}

type rewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	clone.Host = rt.target.Host
	return rt.base.RoundTrip(clone)
}

type mockDiscordServer struct {
	server *httptest.Server
	client *bot.Client

	mu       sync.Mutex
	requests []capturedRequest
}

func newMockDiscordServer(t *testing.T, botAppID, guildID, channelID, webhookID, authorID, replyMsgID snowflake.ID) *mockDiscordServer {
	t.Helper()

	m := &mockDiscordServer{}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.requests = append(m.requests, capturedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Body:   body,
		})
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
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/guilds/%d/members/%d", guildID, authorID)):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": map[string]any{
					"id":       authorID.String(),
					"username": "tester",
				},
				"roles": []string{},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%d/messages/%d", channelID, replyMsgID)):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         replyMsgID.String(),
				"channel_id": channelID.String(),
				"content":    "original",
				"author": map[string]any{
					"id":       authorID.String(),
					"username": "tester",
				},
			})
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/interactions/") && strings.HasSuffix(r.URL.Path, "/callback"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && (strings.Contains(r.URL.Path, "/webhooks/") || strings.HasSuffix(r.URL.Path, "/messages")):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         snowflake.ID(999999).String(),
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
	return m
}

func (m *mockDiscordServer) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = nil
}

func (m *mockDiscordServer) lastMatchingRequest(t *testing.T, method, pathSubstring string) capturedRequest {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.requests) - 1; i >= 0; i-- {
		r := m.requests[i]
		if r.Method == method && strings.Contains(r.Path, pathSubstring) {
			return r
		}
	}
	t.Fatalf("no captured %s request matching %q; captured: %+v", method, pathSubstring, m.requests)
	return capturedRequest{}
}

func setupMessageTestEnv(t *testing.T) (*components.Components, *gorm.DB, *mockDiscordServer) {
	t.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("failed to load locales: %v", err)
	}

	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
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

	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	mock := newMockDiscordServer(
		t,
		snowflake.ID(100),
		snowflake.ID(200),
		snowflake.ID(300),
		snowflake.ID(400),
		snowflake.ID(500),
		snowflake.ID(600),
	)
	return comp, gdb, mock
}

func assertPayloadSuppressesEveryone(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("failed to unmarshal request body %q: %v", string(raw), err)
	}
	amRaw, exists := payload["allowed_mentions"]
	if !exists || amRaw == nil {
		t.Fatalf("expected non-nil allowed_mentions in payload: %s", string(raw))
	}
	amMap, ok := amRaw.(map[string]any)
	if !ok {
		t.Fatalf("expected allowed_mentions object, got %T in %s", amRaw, string(raw))
	}
	if parseRaw, ok := amMap["parse"]; ok && parseRaw != nil {
		parseList, ok := parseRaw.([]any)
		if !ok {
			t.Fatalf("expected allowed_mentions.parse array, got %T", parseRaw)
		}
		for _, item := range parseList {
			if s, ok := item.(string); ok && s == "everyone" {
				t.Fatalf("vulnerable: allowed_mentions.parse contains everyone in %s", string(raw))
			}
		}
	}
	return amMap
}

func TestMessageHandlers_SuppressEveryoneMentions(t *testing.T) {
	comp, gdb, mock := setupMessageTestEnv(t)
	cmd := Command(comp)

	guildID := snowflake.ID(200)
	channelID := snowflake.ID(300)
	userID := snowflake.ID(500)

	if err := gdb.Create(&models.Guild{
		ID:     guildID,
		Name:   "test-guild",
		Locale: discord.LocaleEnglishUS,
	}).Error; err != nil {
		t.Fatalf("failed to seed guild: %v", err)
	}

	// 1. /message/suffix/set (L348-L361)
	t.Run("suffix_set", func(t *testing.T) {
		mock.reset()
		rawInteraction := fmt.Sprintf(`{
			"id": "7001",
			"application_id": "100",
			"type": 2,
			"token": "tok-suffix",
			"version": 1,
			"guild_id": "%d",
			"channel": {"id": "%d", "type": 0},
			"locale": "en-US",
			"member": {
				"user": {"id": "%d", "username": "mod"}
			},
			"data": {
				"id": "8001",
				"name": "message",
				"type": 1,
				"resolved": {
					"users": {
						"%d": {"id": "%d", "username": "target"}
					}
				},
				"options": [
					{
						"name": "suffix",
						"type": 2,
						"options": [
							{
								"name": "set",
								"type": 1,
								"options": [
									{"name": "target", "type": 6, "value": "%d"},
									{"name": "suffix", "type": 3, "value": "Notice @everyone"},
									{"name": "rule", "type": 3, "value": "warn"}
								]
							}
						]
					}
				]
			}
		}`, guildID, channelID, userID, userID, userID, userID)

		var inter discord.ApplicationCommandInteraction
		if err := json.Unmarshal([]byte(rawInteraction), &inter); err != nil {
			t.Fatalf("failed to unmarshal slash interaction: %v", err)
		}

		ev := &events.ApplicationCommandInteractionCreate{
			GenericEvent:                  events.NewGenericEvent(mock.client, 0, 0),
			ApplicationCommandInteraction: inter,
			Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, opts ...rest.RequestOpt) error {
				return mock.client.Rest.CreateInteractionResponse(inter.ID(), inter.Token(), discord.InteractionResponse{
					Type: respType,
					Data: data,
				}, opts...)
			},
		}

		if err := cmd.CommandHandlers["/message/suffix/set"].Handler()(comp, ev); err != nil {
			t.Fatalf("/message/suffix/set failed: %v", err)
		}

		req := mock.lastMatchingRequest(t, http.MethodPost, "/interactions/7001/tok-suffix/callback")
		var envelope struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(req.Body, &envelope); err != nil {
			t.Fatalf("failed to decode interaction callback: %v", err)
		}
		assertPayloadSuppressesEveryone(t, envelope.Data)
	})

	// 2. message:pin_create_modal (L707-L714)
	t.Run("pin_create_modal", func(t *testing.T) {
		mock.reset()
		rawModal := fmt.Sprintf(`{
			"id": "7002",
			"application_id": "100",
			"type": 5,
			"token": "tok-pin",
			"version": 1,
			"guild_id": "%d",
			"channel": {"id": "%d", "type": 0},
			"locale": "en-US",
			"member": {
				"user": {"id": "%d", "username": "mod"}
			},
			"data": {
				"custom_id": "message:pin_create_modal",
				"components": [
					{
						"type": 1,
						"components": [
							{
								"type": 4,
								"custom_id": "content",
								"value": "Notice @everyone"
							}
						]
					}
				]
			}
		}`, guildID, channelID, userID)

		var inter discord.ModalSubmitInteraction
		if err := json.Unmarshal([]byte(rawModal), &inter); err != nil {
			t.Fatalf("failed to unmarshal modal interaction: %v", err)
		}

		ev := &events.ModalSubmitInteractionCreate{
			GenericEvent:           events.NewGenericEvent(mock.client, 0, 0),
			ModalSubmitInteraction: inter,
			Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, opts ...rest.RequestOpt) error {
				return mock.client.Rest.CreateInteractionResponse(inter.ID(), inter.Token(), discord.InteractionResponse{
					Type: respType,
					Data: data,
				}, opts...)
			},
		}

		if err := cmd.ModalHandlers["message:pin_create_modal"].Handler()(comp, ev); err != nil {
			t.Fatalf("message:pin_create_modal failed: %v", err)
		}

		req := mock.lastMatchingRequest(t, http.MethodPost, "/webhooks/400/mock-webhook-token")
		assertPayloadSuppressesEveryone(t, req.Body)
	})

	// 3. Reminder scheduler worker (L784-L791)
	t.Run("reminder_scheduler", func(t *testing.T) {
		mock.reset()
		remind := models.MessageRemind{
			GuildID:   guildID,
			ChannelID: channelID,
			AuthorID:  userID,
			Time:      time.Now().Add(-time.Minute),
			Content:   "Notice @everyone",
			Name:      "test-remind",
		}
		if err := gdb.Create(&remind).Error; err != nil {
			t.Fatalf("failed to seed reminder: %v", err)
		}

		if err := cmd.Schedulers[0].Worker(comp, mock.client); err != nil {
			t.Fatalf("reminder scheduler worker failed: %v", err)
		}

		req := mock.lastMatchingRequest(t, http.MethodPost, fmt.Sprintf("/channels/%d/messages", channelID))
		assertPayloadSuppressesEveryone(t, req.Body)
	})

	// 4. Sticky pin repost (L932-L939)
	t.Run("sticky_pin_repost", func(t *testing.T) {
		mock.reset()
		// Ensure no word suffix interferes for this author
		_ = gdb.Where("owner_id = ?", userID).Delete(&models.WordSuffix{}).Error

		ev := &events.GuildMessageCreate{
			GenericGuildMessage: &events.GenericGuildMessage{
				GenericEvent: events.NewGenericEvent(mock.client, 0, 0),
				GuildID:      guildID,
				ChannelID:    channelID,
				MessageID:    snowflake.ID(9001),
				Message: discord.Message{
					ID:        snowflake.ID(9001),
					ChannelID: channelID,
					Type:      discord.MessageTypeDefault,
					Content:   "hello",
					Author: discord.User{
						ID:       userID,
						Username: "tester",
					},
				},
			},
		}

		if err := cmd.EventHandler(comp, ev); err != nil {
			t.Fatalf("sticky pin repost EventHandler failed: %v", err)
		}

		req := mock.lastMatchingRequest(t, http.MethodPost, "/webhooks/400/mock-webhook-token")
		assertPayloadSuppressesEveryone(t, req.Body)
	})

	// 5. WordSuffixRuleWarn (L1012-L1020)
	t.Run("word_suffix_warn", func(t *testing.T) {
		mock.reset()
		w := models.WordSuffix{
			ID:      uuidv7.New(),
			GuildID: &guildID,
			OwnerID: userID,
			Suffix:  "Notice @everyone",
			Rule:    WordSuffixRuleWarn,
		}
		u := &models.User{ID: userID, Locale: discord.LocaleEnglishUS}
		ev := &events.GuildMessageCreate{
			GenericGuildMessage: &events.GenericGuildMessage{
				GenericEvent: events.NewGenericEvent(mock.client, 0, 0),
				GuildID:      guildID,
				ChannelID:    channelID,
				MessageID:    snowflake.ID(9002),
				Message: discord.Message{
					ID:        snowflake.ID(9002),
					ChannelID: channelID,
					Type:      discord.MessageTypeDefault,
					Content:   "hello without suffix",
					Author: discord.User{
						ID:       userID,
						Username: "tester",
					},
				},
			},
		}

		if err := messageSuffixMessageCreateHandler(&w, u, ev, comp); err != nil {
			t.Fatalf("WordSuffixRuleWarn failed: %v", err)
		}

		req := mock.lastMatchingRequest(t, http.MethodPost, fmt.Sprintf("/channels/%d/messages", channelID))
		assertPayloadSuppressesEveryone(t, req.Body)
	})

	// 6. WordSuffixRuleWebhook (L1090-L1100) preserves Users, Roles, and RepliedUser allowlist
	t.Run("word_suffix_webhook_preserves_allowlist", func(t *testing.T) {
		mock.reset()
		mentionedUserID := userID
		mentionedRoleID := snowflake.ID(777)
		replyMsgID := snowflake.ID(600)

		w := models.WordSuffix{
			ID:      uuidv7.New(),
			GuildID: &guildID,
			OwnerID: userID,
			Suffix:  "nya",
			Rule:    WordSuffixRuleWebhook,
		}
		u := &models.User{ID: userID, Locale: discord.LocaleEnglishUS}
		ev := &events.GuildMessageCreate{
			GenericGuildMessage: &events.GenericGuildMessage{
				GenericEvent: events.NewGenericEvent(mock.client, 0, 0),
				GuildID:      guildID,
				ChannelID:    channelID,
				MessageID:    snowflake.ID(9003),
				Message: discord.Message{
					ID:        snowflake.ID(9003),
					ChannelID: channelID,
					Type:      discord.MessageTypeReply,
					Content:   "hello @everyone",
					Author: discord.User{
						ID:       userID,
						Username: "tester",
					},
					Mentions:     []discord.User{{ID: mentionedUserID}},
					MentionRoles: []snowflake.ID{mentionedRoleID},
					MessageReference: &discord.MessageReference{
						ChannelID: &channelID,
						MessageID: &replyMsgID,
					},
				},
			},
		}

		if err := messageSuffixMessageCreateHandler(&w, u, ev, comp); err != nil {
			t.Fatalf("WordSuffixRuleWebhook failed: %v", err)
		}

		req := mock.lastMatchingRequest(t, http.MethodPost, "/webhooks/400/mock-webhook-token")
		amMap := assertPayloadSuppressesEveryone(t, req.Body)

		usersRaw, _ := amMap["users"].([]any)
		var users []string
		for _, v := range usersRaw {
			if s, ok := v.(string); ok {
				users = append(users, s)
			}
		}
		if !slices.Contains(users, mentionedUserID.String()) {
			t.Errorf("expected allowed_mentions.users to contain %s, got %v", mentionedUserID, users)
		}

		rolesRaw, _ := amMap["roles"].([]any)
		var roles []string
		for _, v := range rolesRaw {
			if s, ok := v.(string); ok {
				roles = append(roles, s)
			}
		}
		if !slices.Contains(roles, mentionedRoleID.String()) {
			t.Errorf("expected allowed_mentions.roles to contain %s, got %v", mentionedRoleID, roles)
		}

		if replied, _ := amMap["replied_user"].(bool); !replied {
			t.Errorf("expected allowed_mentions.replied_user to be true, got %v", amMap["replied_user"])
		}
	})
}
