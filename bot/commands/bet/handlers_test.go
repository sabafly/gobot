package bet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
)

type capturedDiscordRequest struct {
	Method string
	Path   string
	Body   []byte
}

type mockBetRoundTripper struct {
	mu            sync.Mutex
	requests      []capturedDiscordRequest
	panelMsgID    snowflake.ID
	dmChannelID   snowflake.ID
	callbackCount int
}

func (m *mockBetRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}

	m.mu.Lock()
	m.requests = append(m.requests, capturedDiscordRequest{
		Method: req.Method,
		Path:   req.URL.Path,
		Body:   body,
	})
	panelMsgID := m.panelMsgID
	dmChannelID := m.dmChannelID
	callbackCount := m.callbackCount
	if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/interactions/") && strings.HasSuffix(req.URL.Path, "/callback") {
		m.callbackCount++
	}
	m.mu.Unlock()

	header := make(http.Header)
	header.Set("Content-Type", "application/json")

	statusCode := http.StatusOK
	respBody := "{}"

	switch {
	case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/interactions/") && strings.HasSuffix(req.URL.Path, "/callback"):
		if callbackCount == 0 {
			// First callback is DeferCreateMessage; acknowledge with 204.
			statusCode = http.StatusNoContent
			respBody = ""
		} else {
			// Subsequent callback simulates an already-acknowledged deferred interaction so
			// discordutil.RespondMessage falls back to PATCH /webhooks/.../messages/@original.
			statusCode = http.StatusBadRequest
			respBody = `{"code":40060,"message":"Interaction has already been acknowledged."}`
		}
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/users/@me/channels"):
		respBody = fmt.Sprintf(`{"id":"%d","type":1}`, dmChannelID)
	case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/channels/") && strings.HasSuffix(req.URL.Path, "/messages"):
		respBody = fmt.Sprintf(`{"id":"%d","channel_id":"300"}`, panelMsgID)
	case req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/channels/") && strings.Contains(req.URL.Path, "/messages/"):
		respBody = fmt.Sprintf(`{"id":"%d","channel_id":"300"}`, panelMsgID)
	case req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/") && strings.HasSuffix(req.URL.Path, "/messages/@original"):
		respBody = fmt.Sprintf(`{"id":"%d","channel_id":"300"}`, panelMsgID)
	}

	return &http.Response{
		StatusCode: statusCode,
		Header:     header,
		Body:       io.NopCloser(bytes.NewBufferString(respBody)),
		Request:    req,
	}, nil
}

func (m *mockBetRoundTripper) snapshot() []capturedDiscordRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]capturedDiscordRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

func (m *mockBetRoundTripper) findRequest(t *testing.T, method, pathSubstring string) capturedDiscordRequest {
	t.Helper()
	reqs := m.snapshot()
	for _, r := range reqs {
		if r.Method == method && strings.Contains(r.Path, pathSubstring) {
			return r
		}
	}
	t.Fatalf("no captured %s request matching %q; captured: %+v", method, pathSubstring, reqs)
	return capturedDiscordRequest{}
}

func assertAllowedMentionsSuppressed(t *testing.T, label string, raw []byte) {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("%s: failed to unmarshal request body %q: %v", label, string(raw), err)
	}

	amRaw, exists := payload["allowed_mentions"]
	if !exists || amRaw == nil {
		t.Fatalf("%s: expected non-nil allowed_mentions in payload: %s", label, string(raw))
	}
	amMap, ok := amRaw.(map[string]any)
	if !ok {
		t.Fatalf("%s: expected allowed_mentions object, got %T in %s", label, amRaw, string(raw))
	}

	for _, field := range []string{"parse", "roles", "users"} {
		if val, ok := amMap[field]; ok && val != nil {
			list, ok := val.([]any)
			if !ok {
				t.Fatalf("%s: expected allowed_mentions.%s array, got %T in %s", label, field, val, string(raw))
			}
			if len(list) != 0 {
				t.Fatalf("%s: expected empty allowed_mentions.%s, got %v in %s", label, field, list, string(raw))
			}
		}
	}

	if repliedUser, ok := amMap["replied_user"].(bool); ok && repliedUser {
		t.Fatalf("%s: expected allowed_mentions.replied_user to be false in %s", label, string(raw))
	}
}

func TestBetMessageSinks_SuppressAllowedMentions(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("failed to load locales: %v", err)
	}

	db := setupTestDB(t)
	for _, m := range []any{&models.Guild{}, &models.CurrencyConfig{}} {
		if err := createSQLiteTable(db, m); err != nil {
			t.Fatalf("failed to create table for %T: %v", m, err)
		}
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("failed to get sql DB: %v", err)
	}
	// Share a single SQLite in-memory connection across goroutines (e.g. sendSettlementDMs).
	sqlDB.SetMaxOpenConns(1)

	const (
		appID       = snowflake.ID(100)
		guildID     = snowflake.ID(200)
		channelID   = snowflake.ID(300)
		ownerID     = snowflake.ID(400)
		entrant1ID  = snowflake.ID(501)
		entrant2ID  = snowflake.ID(502)
		bettorID    = snowflake.ID(601)
		panelMsgID  = snowflake.ID(700)
		dmChannelID = snowflake.ID(800)
	)

	if err := db.Create(&models.Guild{
		ID:     guildID,
		Name:   "test-guild",
		Locale: discord.LocaleEnglishUS,
	}).Error; err != nil {
		t.Fatalf("seed guild: %v", err)
	}

	seedBalance(t, db, guildID, ownerID, 10_000)
	seedBalance(t, db, guildID, entrant1ID, 10_000)
	seedBalance(t, db, guildID, entrant2ID, 10_000)
	seedBalance(t, db, guildID, bettorID, 10_000)

	newMockClient := func() (*mockBetRoundTripper, *bot.Client) {
		rt := &mockBetRoundTripper{
			panelMsgID:  panelMsgID,
			dmChannelID: dmChannelID,
		}
		rc := rest.New(rest.NewClient("Bot test-token", rest.WithHTTPClient(&http.Client{
			Transport: rt,
		})))
		return rt, &bot.Client{Rest: rc}
	}

	svc := NewService(db)
	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: db})

	t.Run("postPanelOrCompensate", func(t *testing.T) {
		mockRT, client := newMockClient()

		view, err := svc.CreatePoll(CreatePollInput{
			GuildID:   guildID,
			ChannelID: channelID,
			OwnerID:   ownerID,
			Title:     "Poll @everyone @here",
			Options:   []string{"Option @everyone", "Option @here"},
			Locale:    string(discord.LocaleEnglishUS),
		})
		if err != nil {
			t.Fatalf("CreatePoll: %v", err)
		}

		if err := postPanelOrCompensate(svc, client, view, "Coins", discord.LocaleEnglishUS); err != nil {
			t.Fatalf("postPanelOrCompensate: %v", err)
		}

		req := mockRT.findRequest(t, http.MethodPost, fmt.Sprintf("/channels/%d/messages", channelID))
		if !strings.Contains(string(req.Body), "@everyone") || !strings.Contains(string(req.Body), "@here") {
			t.Fatalf("expected panel payload to contain @everyone and @here, got: %s", string(req.Body))
		}
		assertAllowedMentionsSuppressed(t, "postPanelOrCompensate", req.Body)
	})

	t.Run("updatePanelMessage", func(t *testing.T) {
		mockRT, client := newMockClient()

		view, err := svc.CreateRace(CreateRaceInput{
			GuildID:   guildID,
			ChannelID: channelID,
			OwnerID:   ownerID,
			Title:     "Race @everyone @here",
			Locale:    string(discord.LocaleEnglishUS),
		})
		if err != nil {
			t.Fatalf("CreateRace: %v", err)
		}
		if err := svc.SetMessageID(view.Session.ID, panelMsgID); err != nil {
			t.Fatalf("SetMessageID: %v", err)
		}

		view, err = svc.EnterRace(view.Session.ID, entrant1ID, "Racer @everyone @here")
		if err != nil {
			t.Fatalf("EnterRace: %v", err)
		}

		if err := updatePanelMessage(client, view, "Coins", discord.LocaleEnglishUS); err != nil {
			t.Fatalf("updatePanelMessage: %v", err)
		}

		req := mockRT.findRequest(t, http.MethodPatch, fmt.Sprintf("/channels/%d/messages/%d", channelID, panelMsgID))
		if !strings.Contains(string(req.Body), "@everyone") || !strings.Contains(string(req.Body), "@here") {
			t.Fatalf("expected updated panel payload to contain @everyone and @here, got: %s", string(req.Body))
		}
		assertAllowedMentionsSuppressed(t, "updatePanelMessage", req.Body)
	})

	t.Run("handleDecideModal", func(t *testing.T) {
		mockRT, client := newMockClient()

		view, err := svc.CreateRace(CreateRaceInput{
			GuildID:   guildID,
			ChannelID: channelID,
			OwnerID:   ownerID,
			Title:     "Championship @everyone @here",
			Locale:    string(discord.LocaleEnglishUS),
		})
		if err != nil {
			t.Fatalf("CreateRace: %v", err)
		}
		if err := svc.SetMessageID(view.Session.ID, panelMsgID); err != nil {
			t.Fatalf("SetMessageID: %v", err)
		}

		view, err = svc.EnterRace(view.Session.ID, entrant1ID, "Winner @everyone @here")
		if err != nil {
			t.Fatalf("EnterRace 1: %v", err)
		}
		view, err = svc.EnterRace(view.Session.ID, entrant2ID, "RunnerUp @here")
		if err != nil {
			t.Fatalf("EnterRace 2: %v", err)
		}
		if _, err := svc.StartVoting(view.Session.ID); err != nil {
			t.Fatalf("StartVoting: %v", err)
		}
		winnerOptionID := view.Options[0].Option.ID
		if _, err := svc.PlaceWager(view.Session.ID, bettorID, winnerOptionID, 100); err != nil {
			t.Fatalf("PlaceWager: %v", err)
		}
		if _, err := svc.CloseVoting(view.Session.ID); err != nil {
			t.Fatalf("CloseVoting: %v", err)
		}

		rawModal := fmt.Sprintf(`{
			"id": "9001",
			"application_id": "%d",
			"type": 5,
			"token": "tok-decide",
			"version": 1,
			"guild_id": "%d",
			"channel": {"id": "%d", "type": 0},
			"locale": "en-US",
			"member": {
				"user": {"id": "%d", "username": "organizer"}
			},
			"data": {
				"custom_id": "bet:decide:%s",
				"components": [
					{
						"type": 18,
						"component": {
							"type": 3,
							"custom_id": "winner",
							"values": ["%s"]
						}
					}
				]
			}
		}`, appID, guildID, channelID, ownerID, view.Session.ID, winnerOptionID)

		var inter discord.ModalSubmitInteraction
		if err := json.Unmarshal([]byte(rawModal), &inter); err != nil {
			t.Fatalf("unmarshal modal interaction: %v", err)
		}

		ev := &events.ModalSubmitInteractionCreate{
			GenericEvent:           events.NewGenericEvent(client, 0, 0),
			ModalSubmitInteraction: inter,
			Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, opts ...rest.RequestOpt) error {
				return client.Rest.CreateInteractionResponse(inter.ID(), inter.Token(), discord.InteractionResponse{
					Type: respType,
					Data: data,
				}, opts...)
			},
		}

		if hErr := handleDecideModal(comp, ev); hErr != nil {
			t.Fatalf("handleDecideModal failed: %v", hErr)
		}

		panelReq := mockRT.findRequest(t, http.MethodPatch, fmt.Sprintf("/channels/%d/messages/%d", channelID, panelMsgID))
		if !strings.Contains(string(panelReq.Body), "@everyone") || !strings.Contains(string(panelReq.Body), "@here") {
			t.Fatalf("expected settled panel payload to contain @everyone and @here, got: %s", string(panelReq.Body))
		}
		assertAllowedMentionsSuppressed(t, "handleDecideModal/panelUpdate", panelReq.Body)

		announceReq := mockRT.findRequest(t, http.MethodPatch, fmt.Sprintf("/webhooks/%d/tok-decide/messages/@original", appID))
		if !strings.Contains(string(announceReq.Body), "@everyone") || !strings.Contains(string(announceReq.Body), "@here") {
			t.Fatalf("expected settlement announcement payload to contain @everyone and @here, got: %s", string(announceReq.Body))
		}
		assertAllowedMentionsSuppressed(t, "handleDecideModal/announcement", announceReq.Body)
	})

	t.Run("sendSettlementDMs", func(t *testing.T) {
		mockRT, client := newMockClient()

		session := models.BetSession{
			Mode:   models.BetModeRace,
			Title:  "DM Race @everyone",
			Locale: string(discord.LocaleEnglishUS),
		}
		res := &SettlementResult{
			WinnerLabels:   []string{"Winner @everyone @here"},
			OrderedUserIDs: []snowflake.ID{bettorID},
			UserSummaries: map[snowflake.ID]*UserSettlementSummary{
				bettorID: {
					UserID:           bettorID,
					WagerOptionLabel: "Winner @everyone @here",
					WagerAmount:      100,
					WagerPayout:      200,
					IsWagerWinner:    true,
				},
			},
		}

		sendSettlementDMs(db, client, session, res, "Coins")

		dmReq := mockRT.findRequest(t, http.MethodPost, fmt.Sprintf("/channels/%d/messages", dmChannelID))
		if !strings.Contains(string(dmReq.Body), "@everyone") || !strings.Contains(string(dmReq.Body), "@here") {
			t.Fatalf("expected DM payload to contain @everyone and @here, got: %s", string(dmReq.Body))
		}
		assertAllowedMentionsSuppressed(t, "sendSettlementDMs", dmReq.Body)
	})
}
