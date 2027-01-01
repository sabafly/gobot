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
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
)

type betNoopRateLimiter struct{}

func (betNoopRateLimiter) MaxRetries() int                                     { return 0 }
func (betNoopRateLimiter) Close(context.Context)                               {}
func (betNoopRateLimiter) Reset()                                              {}
func (betNoopRateLimiter) Wait(context.Context, *rest.CompiledEndpoint) error  { return nil }
func (betNoopRateLimiter) Unlock(*rest.CompiledEndpoint, *http.Response) error { return nil }

type mockDMRoundTripper struct {
	delay     time.Duration
	failUsers map[snowflake.ID]bool

	inFlight    atomic.Int32
	maxInFlight atomic.Int32

	mu         sync.Mutex
	dmChannels map[snowflake.ID]snowflake.ID // channelID -> recipientID
	sentUsers  []snowflake.ID
	reqCount   int
}

func newMockDMRoundTripper(delay time.Duration, failUsers map[snowflake.ID]bool) *mockDMRoundTripper {
	return &mockDMRoundTripper{
		delay:      delay,
		failUsers:  failUsers,
		dmChannels: make(map[snowflake.ID]snowflake.ID),
	}
}

func (m *mockDMRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cur := m.inFlight.Add(1)
	for {
		prev := m.maxInFlight.Load()
		if cur <= prev || m.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer m.inFlight.Add(-1)

	if m.delay > 0 {
		time.Sleep(m.delay)
	}

	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}

	header := make(http.Header)
	header.Set("Content-Type", "application/json")

	m.mu.Lock()
	m.reqCount++
	m.mu.Unlock()

	switch {
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/users/@me/channels"):
		var payload struct {
			RecipientID snowflake.ID `json:"recipient_id"`
		}
		_ = json.Unmarshal(body, &payload)
		if m.failUsers[payload.RecipientID] {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     header,
				Body:       io.NopCloser(bytes.NewBufferString(`{"code":50007,"message":"Cannot send messages to this user"}`)),
				Request:    req,
			}, nil
		}
		chID := snowflake.ID(900000) + payload.RecipientID
		m.mu.Lock()
		m.dmChannels[chID] = payload.RecipientID
		m.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(bytes.NewBufferString(fmt.Sprintf(`{"id":"%d","type":1}`, chID))),
			Request:    req,
		}, nil

	case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/channels/") && strings.HasSuffix(req.URL.Path, "/messages"):
		// Extract channel ID from /api/v10/channels/{id}/messages
		parts := strings.Split(req.URL.Path, "/")
		var chID snowflake.ID
		for i := range parts {
			if parts[i] == "channels" && i+1 < len(parts) {
				chID, _ = snowflake.Parse(parts[i+1])
				break
			}
		}
		m.mu.Lock()
		if uid, ok := m.dmChannels[chID]; ok {
			m.sentUsers = append(m.sentUsers, uid)
		}
		m.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(bytes.NewBufferString(fmt.Sprintf(`{"id":"1","channel_id":"%d"}`, chID))),
			Request:    req,
		}, nil
	}

	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     header,
		Body:       io.NopCloser(bytes.NewBufferString(`{}`)),
		Request:    req,
	}, nil
}

func newMockDMClient(rt http.RoundTripper) *bot.Client {
	return &bot.Client{
		ApplicationID: snowflake.ID(100),
		Rest: rest.New(rest.NewClient(
			"Bot test-token",
			rest.WithHTTPClient(&http.Client{Transport: rt}),
			rest.WithRateLimiter(betNoopRateLimiter{}),
		)),
	}
}

func buildTestSettlementResult(userIDs []snowflake.ID) *SettlementResult {
	summaries := make(map[snowflake.ID]*UserSettlementSummary, len(userIDs))
	for _, uid := range userIDs {
		summaries[uid] = &UserSettlementSummary{
			UserID:           uid,
			WagerOptionLabel: "Option A",
			WagerAmount:      100,
			WagerPayout:      200,
			IsWagerWinner:    true,
		}
	}
	return &SettlementResult{
		WinnerLabels:   []string{"Option A"},
		OrderedUserIDs: userIDs,
		UserSummaries:  summaries,
	}
}

func TestSendSettlementDMs_BatchLookupOptOutErrorIsolationAndBoundedConcurrency(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("failed to load locales: %v", err)
	}

	db, counter := setupCountingTestDB(t)

	const totalParticipants = 25
	userIDs := make([]snowflake.ID, totalParticipants)
	optedOut := make(map[snowflake.ID]bool)
	failedUsers := make(map[snowflake.ID]bool)
	for i := range totalParticipants {
		uid := snowflake.ID(7000 + i)
		userIDs[i] = uid
		switch i % 5 {
		case 0:
			// Opted-out user in DB
			optedOut[uid] = true
			if err := db.Create(&models.User{ID: uid, DMEnabled: true}).Error; err != nil {
				t.Fatalf("seed user %d: %v", uid, err)
			}
			if err := db.Model(&models.User{}).Where("id = ?", uid).Update("dm_enabled", false).Error; err != nil {
				t.Fatalf("disable dm for %d: %v", uid, err)
			}
		case 1:
			// Missing user row -> must default to DMEnabled == true
		default:
			// Existing user with DMEnabled == true
			if err := db.Create(&models.User{ID: uid, DMEnabled: true}).Error; err != nil {
				t.Fatalf("seed user %d: %v", uid, err)
			}
		}
		if i == 2 || i == 7 {
			failedUsers[uid] = true
		}
	}

	rt := newMockDMRoundTripper(15*time.Millisecond, failedUsers)
	client := newMockDMClient(rt)
	session := models.BetSession{
		ID:     uuid.New(),
		Mode:   models.BetModePoll,
		Title:  "Concurrency & Batch Lookup Test",
		Locale: string(discord.LocaleEnglishUS),
	}
	res := buildTestSettlementResult(userIDs)

	counter.reset()
	sendSettlementDMs(db, client, session, res, "Coins")

	// 1. Exactly 1 SQL query to load user DM preferences for all M=25 participants.
	stmts := counter.snapshot()
	if len(stmts) != 1 {
		t.Fatalf("expected exactly 1 SQL user lookup query for %d participants, got %d: %v", totalParticipants, len(stmts), stmts)
	}
	if !strings.Contains(strings.ToUpper(stmts[0]), "IN (") {
		t.Errorf("expected batched WHERE id IN (...) query, got: %s", stmts[0])
	}

	// 2. Verify opted-out users were skipped, missing users received DMs, and failed users did not cancel others.
	expectedSent := totalParticipants - len(optedOut) - len(failedUsers)
	rt.mu.Lock()
	sentSet := make(map[snowflake.ID]bool, len(rt.sentUsers))
	for _, uid := range rt.sentUsers {
		sentSet[uid] = true
	}
	rt.mu.Unlock()

	if len(sentSet) != expectedSent {
		t.Fatalf("expected %d delivered DMs, got %d", expectedSent, len(sentSet))
	}
	for uid := range optedOut {
		if sentSet[uid] {
			t.Errorf("opted-out user %d should not have received a DM", uid)
		}
	}
	for uid := range failedUsers {
		if sentSet[uid] {
			t.Errorf("failed user %d should not be recorded as delivered", uid)
		}
	}

	// 3. Verify concurrency was actually parallel (> 1) and bounded (<= settlementDMConcurrency).
	peak := rt.maxInFlight.Load()
	if peak < 2 {
		t.Errorf("expected concurrent DM delivery (peak >= 2), got peak=%d", peak)
	}
	if peak > settlementDMConcurrency {
		t.Errorf("expected bounded DM concurrency <= %d, got peak=%d", settlementDMConcurrency, peak)
	}
}

func TestSendSettlementDMs_AbortsOnBatchDBLookupError(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("failed to load locales: %v", err)
	}

	db, _ := setupCountingTestDB(t)
	// Drop users table to force a DB lookup error.
	if err := db.Exec("DROP TABLE `users`").Error; err != nil {
		t.Fatalf("drop users table: %v", err)
	}

	rt := newMockDMRoundTripper(0, nil)
	client := newMockDMClient(rt)
	session := models.BetSession{
		ID:     uuid.New(),
		Mode:   models.BetModePoll,
		Title:  "DB Error Abort Test",
		Locale: string(discord.LocaleEnglishUS),
	}
	res := buildTestSettlementResult([]snowflake.ID{8001, 8002, 8003})

	sendSettlementDMs(db, client, session, res, "Coins")

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.reqCount != 0 {
		t.Fatalf("expected 0 Discord REST calls when batch DB lookup fails, got %d", rt.reqCount)
	}
}
