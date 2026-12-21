/*
 * gobot -- a useful discord bot
 *
 * Copyright (C) 2024 Sabafly Developers
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 *
 */

package level

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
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
	"gorm.io/driver/mysql"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/permissions"
	"github.com/sabafly/gobot/internal/xppoint"
)

type mee6TestPlayerPayload struct {
	ID string `json:"id"`
	Xp int64  `json:"xp"`
}

func newMee6MockRestClient(t testing.TB, rt http.RoundTripper) *bot.Client {
	t.Helper()
	httpClient := &http.Client{Transport: rt}
	return &bot.Client{
		ApplicationID: snowflake.ID(999000),
		Caches:        cache.New(cache.WithCaches(cache.FlagsAll)),
		Rest: rest.New(rest.NewClient(
			"Bot test-token",
			rest.WithHTTPClient(httpClient),
			rest.WithRateLimiter(rest.NewNoopRateLimiter()),
		)),
	}
}

func makeImportMee6Event(
	t testing.TB,
	client *bot.Client,
	guildID snowflake.ID,
) (*events.ApplicationCommandInteractionCreate, *[]discord.InteractionResponseType, *string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "import-mee6-token",
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member":         map[string]any{"user": map[string]any{"id": "99999", "username": "admin"}},
		"data": map[string]any{
			"id":   "111",
			"name": "level",
			"type": discord.ApplicationCommandTypeSlash,
			"options": []map[string]any{
				{
					"name": "import-mee6",
					"type": discord.ApplicationCommandOptionTypeSubCommand,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal import-mee6 payload: %v", err)
	}
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal import-mee6 interaction: %v", err)
	}
	var respTypes []discord.InteractionResponseType
	var lastContent string
	ev := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			respTypes = append(respTypes, respType)
			if msg, ok := data.(discord.MessageCreate); ok {
				lastContent = msg.Content
			}
			return nil
		},
	}
	return ev, &respTypes, &lastContent
}

func startMockMee6Server(t testing.TB, pages map[int][]mee6TestPlayerPayload, pageStatus map[int]int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageStr := r.URL.Query().Get("page")
		page, err := strconv.Atoi(pageStr)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if status, ok := pageStatus[page]; ok && status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		players := pages[page]
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"players": players})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func withMee6TestConfig(t testing.TB, baseURL string, retryBase time.Duration) {
	t.Helper()
	origURL := mee6LeaderboardBaseURL
	origDelay := mee6MemberRetryBaseDelay
	mee6LeaderboardBaseURL = baseURL
	mee6MemberRetryBaseDelay = retryBase
	t.Cleanup(func() {
		mee6LeaderboardBaseURL = origURL
		mee6MemberRetryBaseDelay = origDelay
	})
}

func memberJSON(guildID, userID snowflake.ID, username string, isBot, isSystem bool) string {
	return fmt.Sprintf(
		`{"guild_id":"%s","user":{"id":"%s","username":"%s","bot":%t,"system":%t},"roles":[]}`,
		guildID.String(),
		userID.String(),
		username,
		isBot,
		isSystem,
	)
}

func isGetMemberRequest(req *http.Request) (snowflake.ID, bool) {
	if req.Method != http.MethodGet || !strings.Contains(req.URL.Path, "/members/") {
		return 0, false
	}
	parts := strings.Split(req.URL.Path, "/members/")
	if len(parts) != 2 {
		return 0, false
	}
	uid, err := snowflake.Parse(parts[1])
	if err != nil {
		return 0, false
	}
	return uid, true
}

func TestImportMee6Handler_CacheFirstAvoidsRestAndPopulatesCache(t *testing.T) {
	c, gdb := setupLevelConcurrentTestDB(t)
	guildID := snowflake.ID(81001)
	cachedID := snowflake.ID(81101)
	uncachedID := snowflake.ID(81102)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "Mee6CacheGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	srv := startMockMee6Server(t, map[int][]mee6TestPlayerPayload{
		0: {
			{ID: cachedID.String(), Xp: 1200},
			{ID: uncachedID.String(), Xp: 2400},
		},
		1: {},
	}, nil)
	withMee6TestConfig(t, srv.URL, time.Millisecond)

	var mu sync.Mutex
	var fetchedIDs []snowflake.ID

	client := newMee6MockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if uid, ok := isGetMemberRequest(req); ok {
			mu.Lock()
			fetchedIDs = append(fetchedIDs, uid)
			mu.Unlock()
			return jsonResponse(http.StatusOK, memberJSON(guildID, uid, fmt.Sprintf("user-%d", uid), false, false)), nil
		}
		return jsonResponse(http.StatusOK, `{}`), nil
	}))

	client.Caches.AddMember(discord.Member{
		GuildID: guildID,
		User:    discord.User{ID: cachedID, Username: "cached-user"},
	})

	ev, _, lastContent := makeImportMee6Event(t, client, guildID)
	if err := importMee6Handler(c, ev); err != nil {
		t.Fatalf("importMee6Handler failed: %v", err)
	}

	if !slices.Equal(fetchedIDs, []snowflake.ID{uncachedID}) {
		t.Fatalf("expected REST fetch only for uncached member %d, got %v", uncachedID, fetchedIDs)
	}

	if cachedMember, ok := client.Caches.Member(guildID, uncachedID); !ok || cachedMember.User.ID != uncachedID {
		t.Fatalf("expected uncached member %d to be populated into cache after REST hit", uncachedID)
	}

	wantMsg := "# SUCCEED\n```| IMPORTED MEMBER COUNT | 2```"
	if *lastContent != wantMsg {
		t.Fatalf("expected response %q, got %q", wantMsg, *lastContent)
	}

	var g models.Guild
	if err := gdb.First(&g, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild: %v", err)
	}
	if !g.LevelMee6Imported {
		t.Fatalf("expected LevelMee6Imported=true after successful import")
	}

	var m1, m2 models.Member
	if err := gdb.First(&m1, "guild_id = ? AND user_id = ?", guildID, cachedID).Error; err != nil {
		t.Fatalf("reload cached member: %v", err)
	}
	if err := gdb.First(&m2, "guild_id = ? AND user_id = ?", guildID, uncachedID).Error; err != nil {
		t.Fatalf("reload uncached member: %v", err)
	}
	if m1.XP != 1200 || m2.XP != 2400 {
		t.Fatalf("unexpected imported XP: m1=%d, m2=%d", m1.XP, m2.XP)
	}
}

func TestImportMee6Handler_BoundedConcurrencyForCacheMisses(t *testing.T) {
	c, gdb := setupLevelConcurrentTestDB(t)
	guildID := snowflake.ID(82001)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "Mee6ConcGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	const totalPlayers = 20
	players := make([]mee6TestPlayerPayload, totalPlayers)
	for i := range totalPlayers {
		players[i] = mee6TestPlayerPayload{
			ID: snowflake.ID(82100 + i).String(),
			Xp: int64((i + 1) * 100),
		}
	}
	srv := startMockMee6Server(t, map[int][]mee6TestPlayerPayload{0: players, 1: {}}, nil)
	withMee6TestConfig(t, srv.URL, time.Millisecond)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	client := newMee6MockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if uid, ok := isGetMemberRequest(req); ok {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			inFlight.Add(-1)
			return jsonResponse(http.StatusOK, memberJSON(guildID, uid, fmt.Sprintf("u-%d", uid), false, false)), nil
		}
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))

	ev, _, _ := makeImportMee6Event(t, client, guildID)
	if err := importMee6Handler(c, ev); err != nil {
		t.Fatalf("importMee6Handler failed: %v", err)
	}

	gotMax := maxInFlight.Load()
	if gotMax <= 1 {
		t.Fatalf("expected concurrent REST lookups (maxInFlight > 1), got %d", gotMax)
	}
	if gotMax > mee6MemberFetchConcurrency {
		t.Fatalf("expected maxInFlight <= %d, got %d", mee6MemberFetchConcurrency, gotMax)
	}
}

func TestImportMee6Handler_Skips404BotsSystemAndDeduplicatesLastWriteWins(t *testing.T) {
	c, gdb := setupLevelConcurrentTestDB(t)
	guildID := snowflake.ID(83001)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "Mee6FilterGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	normalID := snowflake.ID(83101)
	notFoundID := snowflake.ID(83102)
	botID := snowflake.ID(83103)
	sysID := snowflake.ID(83104)
	dupID := snowflake.ID(83105)

	srv := startMockMee6Server(t, map[int][]mee6TestPlayerPayload{
		0: {
			{ID: dupID.String(), Xp: 100},
			{ID: normalID.String(), Xp: 500},
			{ID: notFoundID.String(), Xp: 999},
			{ID: botID.String(), Xp: 888},
			{ID: sysID.String(), Xp: 777},
			{ID: dupID.String(), Xp: 350},
		},
		1: {},
	}, nil)
	withMee6TestConfig(t, srv.URL, time.Millisecond)

	var dupFetches atomic.Int32

	client := newMee6MockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if uid, ok := isGetMemberRequest(req); ok {
			switch uid {
			case notFoundID:
				return jsonResponse(http.StatusNotFound, `{"message":"Unknown Member","code":10007}`), nil
			case botID:
				return jsonResponse(http.StatusOK, memberJSON(guildID, uid, "bot-user", true, false)), nil
			case sysID:
				return jsonResponse(http.StatusOK, memberJSON(guildID, uid, "sys-user", false, true)), nil
			case dupID:
				dupFetches.Add(1)
				return jsonResponse(http.StatusOK, memberJSON(guildID, uid, "dup-user", false, false)), nil
			default:
				return jsonResponse(http.StatusOK, memberJSON(guildID, uid, "normal-user", false, false)), nil
			}
		}
		return jsonResponse(http.StatusOK, `{}`), nil
	}))

	ev, _, lastContent := makeImportMee6Event(t, client, guildID)
	if err := importMee6Handler(c, ev); err != nil {
		t.Fatalf("importMee6Handler failed: %v", err)
	}

	if dupFetches.Load() != 1 {
		t.Fatalf("expected duplicate user_id on same page to be fetched once over REST, got %d", dupFetches.Load())
	}

	var members []models.Member
	if err := gdb.Where("guild_id = ?", guildID).Order("user_id ASC").Find(&members).Error; err != nil {
		t.Fatalf("list members: %v", err)
	}
	if len(members) != 2 {
		t.Fatalf("expected 2 imported members (normal + deduped), got %d: %+v", len(members), members)
	}
	if members[0].UserID != normalID || members[0].XP != 500 {
		t.Fatalf("unexpected normal member row: %+v", members[0])
	}
	if members[1].UserID != dupID || members[1].XP != 350 {
		t.Fatalf("expected last-write-wins XP=350 for dupID, got %+v", members[1])
	}

	wantMsg := "# SUCCEED\n```| IMPORTED MEMBER COUNT | 2```"
	if *lastContent != wantMsg {
		t.Fatalf("expected response %q, got %q", wantMsg, *lastContent)
	}
}

func TestImportMee6Handler_RetriesTransientAndAbortsOnPersistentError(t *testing.T) {
	t.Run("transient error succeeds within 3 attempts", func(t *testing.T) {
		c, gdb := setupLevelConcurrentTestDB(t)
		guildID := snowflake.ID(84001)
		userID := snowflake.ID(84101)
		if err := gdb.Create(&models.Guild{ID: guildID, Name: "Mee6RetryGuild"}).Error; err != nil {
			t.Fatalf("create guild: %v", err)
		}

		srv := startMockMee6Server(t, map[int][]mee6TestPlayerPayload{
			0: {{ID: userID.String(), Xp: 420}},
			1: {},
		}, nil)
		withMee6TestConfig(t, srv.URL, time.Millisecond)

		var attempts atomic.Int32
		client := newMee6MockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if uid, ok := isGetMemberRequest(req); ok {
				if attempts.Add(1) < 3 {
					return jsonResponse(http.StatusInternalServerError, `{"message":"temporary"}`), nil
				}
				return jsonResponse(http.StatusOK, memberJSON(guildID, uid, "recovered", false, false)), nil
			}
			return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
		}))

		ev, _, _ := makeImportMee6Event(t, client, guildID)
		if err := importMee6Handler(c, ev); err != nil {
			t.Fatalf("expected retry to recover, got error: %v", err)
		}
		if attempts.Load() != 3 {
			t.Fatalf("expected 3 attempts, got %d", attempts.Load())
		}
		var m models.Member
		if err := gdb.First(&m, "guild_id = ? AND user_id = ?", guildID, userID).Error; err != nil {
			t.Fatalf("reload member: %v", err)
		}
		if m.XP != 420 {
			t.Fatalf("expected XP=420, got %d", m.XP)
		}
	})

	t.Run("persistent error cancels workers and does not set LevelMee6Imported", func(t *testing.T) {
		c, gdb := setupLevelConcurrentTestDB(t)
		guildID := snowflake.ID(84002)
		if err := gdb.Create(&models.Guild{ID: guildID, Name: "Mee6AbortGuild"}).Error; err != nil {
			t.Fatalf("create guild: %v", err)
		}

		failID := snowflake.ID(84200)
		players := make([]mee6TestPlayerPayload, 30)
		for i := range players {
			players[i] = mee6TestPlayerPayload{
				ID: snowflake.ID(84200 + i).String(),
				Xp: int64(100 + i),
			}
		}

		srv := startMockMee6Server(t, map[int][]mee6TestPlayerPayload{0: players, 1: {}}, nil)
		withMee6TestConfig(t, srv.URL, time.Millisecond)

		var totalStarted atomic.Int32
		var cancelledObserved atomic.Bool

		client := newMee6MockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if uid, ok := isGetMemberRequest(req); ok {
				totalStarted.Add(1)
				if uid == failID {
					return jsonResponse(http.StatusInternalServerError, `{"message":"persistent failure"}`), nil
				}
				select {
				case <-req.Context().Done():
					cancelledObserved.Store(true)
					return nil, req.Context().Err()
				case <-time.After(200 * time.Millisecond):
					return jsonResponse(http.StatusOK, memberJSON(guildID, uid, fmt.Sprintf("u-%d", uid), false, false)), nil
				}
			}
			return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
		}))

		ev, _, _ := makeImportMee6Event(t, client, guildID)
		if err := importMee6Handler(c, ev); err == nil {
			t.Fatalf("expected persistent REST error to abort importMee6Handler")
		}

		if !cancelledObserved.Load() {
			t.Fatalf("expected sibling in-flight REST workers to observe context cancellation")
		}
		if totalStarted.Load() >= int32(len(players)) {
			t.Fatalf("expected worker cancellation to stop remaining queued jobs, started=%d of %d", totalStarted.Load(), len(players))
		}

		var g models.Guild
		if err := gdb.First(&g, "id = ?", guildID).Error; err != nil {
			t.Fatalf("reload guild: %v", err)
		}
		if g.LevelMee6Imported {
			t.Fatalf("expected LevelMee6Imported=false after aborted import")
		}
		var count int64
		gdb.Model(&models.Member{}).Where("guild_id = ?", guildID).Count(&count)
		if count != 0 {
			t.Fatalf("expected 0 members persisted on failed page, got %d", count)
		}
	})
}

func TestImportMee6Handler_UpfrontSnowflakeValidationAndGuards(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}

	t.Run("invalid snowflake fails upfront before any REST call", func(t *testing.T) {
		c, gdb := setupLevelConcurrentTestDB(t)
		guildID := snowflake.ID(85001)
		if err := gdb.Create(&models.Guild{ID: guildID, Name: "Mee6InvalidIDGuild"}).Error; err != nil {
			t.Fatalf("create guild: %v", err)
		}

		srv := startMockMee6Server(t, map[int][]mee6TestPlayerPayload{
			0: {
				{ID: "85101", Xp: 100},
				{ID: "not-a-snowflake", Xp: 200},
			},
		}, nil)
		withMee6TestConfig(t, srv.URL, time.Millisecond)

		var restCalls atomic.Int32
		client := newMee6MockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if _, ok := isGetMemberRequest(req); ok {
				restCalls.Add(1)
			}
			return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
		}))

		ev, _, _ := makeImportMee6Event(t, client, guildID)
		if err := importMee6Handler(c, ev); err == nil {
			t.Fatalf("expected error on invalid snowflake ID")
		}
		if restCalls.Load() != 0 {
			t.Fatalf("expected 0 REST calls when page has invalid snowflake ID, got %d", restCalls.Load())
		}
	})

	t.Run("already imported guild is rejected immediately", func(t *testing.T) {
		c, gdb := setupLevelConcurrentTestDB(t)
		guildID := snowflake.ID(85002)
		if err := gdb.Create(&models.Guild{ID: guildID, Name: "AlreadyImportedGuild", LevelMee6Imported: true}).Error; err != nil {
			t.Fatalf("create guild: %v", err)
		}

		var restCalls atomic.Int32
		client := newMee6MockRestClient(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			restCalls.Add(1)
			return jsonResponse(http.StatusOK, `{}`), nil
		}))

		ev, respTypes, _ := makeImportMee6Event(t, client, guildID)
		_ = importMee6Handler(c, ev)
		if restCalls.Load() != 0 {
			t.Fatalf("expected 0 REST calls for already imported guild, got %d", restCalls.Load())
		}
		if len(*respTypes) != 1 || (*respTypes)[0] != discord.InteractionResponseTypeCreateMessage {
			t.Fatalf("expected immediate error response for already imported guild, got %v", *respTypes)
		}
	})

	t.Run("partial-page error after importedCount > 0 breaks cleanly", func(t *testing.T) {
		c, gdb := setupLevelConcurrentTestDB(t)
		guildID := snowflake.ID(85003)
		userID := snowflake.ID(85301)
		if err := gdb.Create(&models.Guild{ID: guildID, Name: "PartialPageGuild"}).Error; err != nil {
			t.Fatalf("create guild: %v", err)
		}

		srv := startMockMee6Server(t, map[int][]mee6TestPlayerPayload{
			0: {{ID: userID.String(), Xp: 900}},
		}, map[int]int{
			1: http.StatusInternalServerError,
		})
		withMee6TestConfig(t, srv.URL, time.Millisecond)

		client := newMee6MockRestClient(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{}`), nil
		}))
		client.Caches.AddMember(discord.Member{
			GuildID: guildID,
			User:    discord.User{ID: userID, Username: "page0-user"},
		})

		ev, _, lastContent := makeImportMee6Event(t, client, guildID)
		if err := importMee6Handler(c, ev); err != nil {
			t.Fatalf("expected partial-page break without error, got: %v", err)
		}
		wantMsg := "# SUCCEED\n```| IMPORTED MEMBER COUNT | 1```"
		if *lastContent != wantMsg {
			t.Fatalf("expected response %q, got %q", wantMsg, *lastContent)
		}
		var g models.Guild
		if err := gdb.First(&g, "id = ?", guildID).Error; err != nil {
			t.Fatalf("reload guild: %v", err)
		}
		if !g.LevelMee6Imported {
			t.Fatalf("expected LevelMee6Imported=true after partial-page break")
		}
	})
}

func TestUpsertImportedMembersChunk_CreatesAndPreservesExistingFields(t *testing.T) {
	_, gdb := setupLevelConcurrentTestDB(t)
	guildID := snowflake.ID(86001)
	existingUserID := snowflake.ID(86101)
	newUserID := snowflake.ID(86102)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "UpsertPreserveGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if err := gdb.Create(&models.User{
		ID:        existingUserID,
		Name:      "original-name",
		Locale:    discord.LocaleEnglishUS,
		XP:        xppoint.XP(777),
		DMEnabled: false,
	}).Error; err != nil {
		t.Fatalf("create existing user: %v", err)
	}

	var perm permissions.Permission
	perm.Set("custom.keep", true)
	notifiedLevel := uint64(4)
	lastXP := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	syncedAt := time.Date(2025, 1, 3, 4, 5, 6, 0, time.UTC)

	if err := gdb.Create(&models.Member{
		GuildID:           guildID,
		UserID:            existingUserID,
		Permission:        perm,
		XP:                xppoint.XP(100),
		LastXP:            lastXP,
		MessageCount:      42,
		LastNotifiedLevel: &notifiedLevel,
		LastMessageHashes: []string{"hash-a", "hash-b"},
		SearchSyncedAt:    &syncedAt,
	}).Error; err != nil {
		t.Fatalf("create existing member: %v", err)
	}

	entries := []mee6ImportEntry{
		{User: discord.User{ID: newUserID, Username: "brand-new"}, XP: xppoint.XP(1500)},
		{User: discord.User{ID: existingUserID, Username: "changed-name"}, XP: xppoint.XP(2500)},
	}

	if err := upsertImportedMembersChunk(gdb, guildID, entries); err != nil {
		t.Fatalf("upsertImportedMembersChunk failed: %v", err)
	}

	// Verify existing User row was untouched (ON CONFLICT DO NOTHING)
	var existingUser models.User
	if err := gdb.First(&existingUser, "id = ?", existingUserID).Error; err != nil {
		t.Fatalf("reload existing user: %v", err)
	}
	if existingUser.Name != "original-name" || existingUser.Locale != discord.LocaleEnglishUS || existingUser.XP != 777 {
		t.Fatalf("existing user was modified unexpectedly: %+v", existingUser)
	}

	// Verify new User and Member were created
	var newUser models.User
	if err := gdb.First(&newUser, "id = ?", newUserID).Error; err != nil {
		t.Fatalf("reload new user: %v", err)
	}
	if newUser.Name != "brand-new" {
		t.Fatalf("expected new user name 'brand-new', got %q", newUser.Name)
	}
	var newMember models.Member
	if err := gdb.First(&newMember, "guild_id = ? AND user_id = ?", guildID, newUserID).Error; err != nil {
		t.Fatalf("reload new member: %v", err)
	}
	if newMember.XP != 1500 {
		t.Fatalf("expected new member XP=1500, got %d", newMember.XP)
	}

	// Verify existing Member updated ONLY XP and preserved all other columns
	var existingMember models.Member
	if err := gdb.First(&existingMember, "guild_id = ? AND user_id = ?", guildID, existingUserID).Error; err != nil {
		t.Fatalf("reload existing member: %v", err)
	}
	if existingMember.XP != 2500 {
		t.Fatalf("expected existing member XP updated to 2500, got %d", existingMember.XP)
	}
	if !existingMember.Permission.Enabled("custom.keep") {
		t.Fatalf("existing member Permission was overwritten: %+v", existingMember.Permission)
	}
	if existingMember.MessageCount != 42 {
		t.Fatalf("existing member MessageCount was overwritten: %d", existingMember.MessageCount)
	}
	if existingMember.LastNotifiedLevel == nil || *existingMember.LastNotifiedLevel != 4 {
		t.Fatalf("existing member LastNotifiedLevel was overwritten: %v", existingMember.LastNotifiedLevel)
	}
	if !existingMember.LastXP.Equal(lastXP) {
		t.Fatalf("existing member LastXP was overwritten: %v vs %v", existingMember.LastXP, lastXP)
	}
	if !slices.Equal(existingMember.LastMessageHashes, []string{"hash-a", "hash-b"}) {
		t.Fatalf("existing member LastMessageHashes was overwritten: %v", existingMember.LastMessageHashes)
	}
	if existingMember.SearchSyncedAt == nil || !existingMember.SearchSyncedAt.Equal(syncedAt) {
		t.Fatalf("existing member SearchSyncedAt was overwritten: %v vs %v", existingMember.SearchSyncedAt, syncedAt)
	}
}

type mee6DryRunConnPool struct{}

func (*mee6DryRunConnPool) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, nil
}
func (*mee6DryRunConnPool) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, nil
}
func (*mee6DryRunConnPool) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, nil
}
func (*mee6DryRunConnPool) QueryRowContext(context.Context, string, ...any) *sql.Row {
	return nil
}
func (*mee6DryRunConnPool) BeginTx(context.Context, *sql.TxOptions) (gorm.ConnPool, error) {
	return &mee6DryRunTx{}, nil
}

type mee6DryRunTx struct {
	mee6DryRunConnPool
}

func (*mee6DryRunTx) Commit() error   { return nil }
func (*mee6DryRunTx) Rollback() error { return nil }

type captureSQLLogger struct {
	mu      sync.Mutex
	queries []string
}

func (l *captureSQLLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *captureSQLLogger) Info(context.Context, string, ...any)     {}
func (l *captureSQLLogger) Warn(context.Context, string, ...any)     {}
func (l *captureSQLLogger) Error(context.Context, string, ...any)    {}
func (l *captureSQLLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sqlStr, _ := fc()
	l.mu.Lock()
	l.queries = append(l.queries, sqlStr)
	l.mu.Unlock()
}

func TestUpsertImportedMembersChunk_MySQLDryRunSQL(t *testing.T) {
	sqlLog := &captureSQLLogger{}
	gdb, err := gorm.Open(mysql.New(mysql.Config{
		Conn:                      &mee6DryRunConnPool{},
		SkipInitializeWithVersion: true,
	}), &gorm.Config{
		DryRun: true,
		Logger: sqlLog,
	})
	if err != nil {
		t.Fatalf("open dry-run mysql gorm: %v", err)
	}

	entries := []mee6ImportEntry{
		{User: discord.User{ID: snowflake.ID(87102), Username: "bob"}, XP: xppoint.XP(200)},
		{User: discord.User{ID: snowflake.ID(87101), Username: "alice"}, XP: xppoint.XP(100)},
	}
	if err := upsertImportedMembersChunk(gdb, snowflake.ID(87001), entries); err != nil {
		t.Fatalf("dry-run upsertImportedMembersChunk failed: %v", err)
	}

	if len(sqlLog.queries) != 2 {
		t.Fatalf("expected 2 batch SQL statements (users + members), got %d: %v", len(sqlLog.queries), sqlLog.queries)
	}
	userSQL := sqlLog.queries[0]
	memberSQL := sqlLog.queries[1]

	if !strings.Contains(userSQL, "INSERT INTO `users`") || !strings.Contains(userSQL, "ON DUPLICATE KEY UPDATE") {
		t.Fatalf("unexpected MySQL user batch SQL: %s", userSQL)
	}
	if !strings.Contains(memberSQL, "INSERT INTO `members`") || !strings.Contains(memberSQL, "ON DUPLICATE KEY UPDATE `xp`=VALUES(`xp`)") {
		t.Fatalf("unexpected MySQL member batch upsert SQL: %s", memberSQL)
	}
	// Ensure no unrelated columns are updated in ON DUPLICATE KEY UPDATE clause
	idx := strings.Index(memberSQL, "ON DUPLICATE KEY UPDATE")
	updateClause := memberSQL[idx:]
	for _, forbidden := range []string{"permission", "message_count", "last_notified_level", "last_xp", "last_message_hashes", "search_synced_at"} {
		if strings.Contains(updateClause, forbidden) {
			t.Fatalf("MySQL ON DUPLICATE KEY UPDATE must only update xp, found %q in %s", forbidden, updateClause)
		}
	}
}

func TestUpsertImportedMembersBatched_ConcurrentWithSetMemberXPOnSQLite(t *testing.T) {
	_, gdb := setupLevelConcurrentTestDB(t)
	guildID := snowflake.ID(88001)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "ConcurrentUpsertGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	const memberCount = 30
	entries := make([]mee6ImportEntry, memberCount)
	for i := range memberCount {
		uid := snowflake.ID(88100 + i)
		_ = seedMember(t, gdb, guildID, uid, xppoint.XP(10))
		entries[i] = mee6ImportEntry{
			User: discord.User{ID: uid, Username: fmt.Sprintf("member-%d", i)},
			XP:   xppoint.XP(1000 + i),
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 12)

	// 4 concurrent chunked batch upserts (overlapping chunks of 10)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := upsertImportedMembersBatched(gdb, guildID, entries, 10); err != nil {
				errCh <- err
			}
		}()
	}

	// 8 concurrent single-member setMemberXP updates on overlapping user IDs
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			uid := snowflake.ID(88100 + idx*3)
			if err := setMemberXP(gdb, guildID, uid, xppoint.XP(5000+idx)); err != nil {
				errCh <- err
			}
		}(i)
	}

	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent batch upsert + setMemberXP failed: %v", err)
	}

	var count int64
	if err := gdb.Model(&models.Member{}).Where("guild_id = ?", guildID).Count(&count).Error; err != nil {
		t.Fatalf("count members: %v", err)
	}
	if count != memberCount {
		t.Fatalf("expected %d members, got %d", memberCount, count)
	}
}

type queryCountLogger struct {
	queries atomic.Int64
}

func (l *queryCountLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *queryCountLogger) Info(context.Context, string, ...any)     {}
func (l *queryCountLogger) Warn(context.Context, string, ...any)     {}
func (l *queryCountLogger) Error(context.Context, string, ...any)    {}
func (l *queryCountLogger) Trace(context.Context, time.Time, func() (string, int64), error) {
	l.queries.Add(1)
}

func setupCountedLevelDB(t testing.TB) (*components.Components, *gorm.DB, *queryCountLogger) {
	t.Helper()
	counter := &queryCountLogger{}
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate", filepath.Join(t.TempDir(), "mee6_perf.db"))
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: counter})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("get sql.DB: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Member{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("create table for %T: %v", model, err)
		}
	}
	counter.queries.Store(0)
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return c, gdb, counter
}

// runLegacyMee6Import reproduces the pre-optimization serial uncached REST + per-player DB writes
// so regression tests and benchmarks can compare before vs after directly.
func runLegacyMee6Import(c *components.Components, client *bot.Client, guildID snowflake.ID, pages [][]mee6TestPlayerPayload) error {
	for _, players := range pages {
		for _, player := range players {
			pID, err := snowflake.Parse(player.ID)
			if err != nil {
				return err
			}
			dm, err := client.Rest.GetMember(guildID, pID)
			if err != nil {
				return err
			}
			if dm == nil || dm.User.Bot || dm.User.System {
				continue
			}
			if _, err := c.MemberCreate(c.Ctx(), dm.User, guildID); err != nil {
				return err
			}
			if err := setMemberXP(c.GormDB(), guildID, dm.User.ID, xppoint.XP(player.Xp)); err != nil {
				return err
			}
		}
	}
	return nil
}

func buildMultiPageDataset(baseID snowflake.ID, pages, perPage int) map[int][]mee6TestPlayerPayload {
	out := make(map[int][]mee6TestPlayerPayload, pages+1)
	for p := range pages {
		list := make([]mee6TestPlayerPayload, perPage)
		for i := range perPage {
			uid := baseID + snowflake.ID(p*perPage+i)
			list[i] = mee6TestPlayerPayload{
				ID: uid.String(),
				Xp: int64((p*perPage + i + 1) * 10),
			}
		}
		out[p] = list
	}
	out[pages] = nil
	return out
}

func TestMee6Import_RegressionMetricsAndQueryCounts(t *testing.T) {
	const (
		pageCount   = 2
		perPage     = 100
		totalPlayer = pageCount * perPage
		cachedCount = 100
		restLatency = 2 * time.Millisecond
	)
	guildID := snowflake.ID(89001)
	baseUserID := snowflake.ID(89100)
	pagesMap := buildMultiPageDataset(baseUserID, pageCount, perPage)

	// 1. Baseline (legacy serial uncached REST + per-player MemberCreate & setMemberXP)
	baseComp, baseDB, baseCounter := setupCountedLevelDB(t)
	if err := baseDB.Create(&models.Guild{ID: guildID, Name: "BaselineGuild"}).Error; err != nil {
		t.Fatalf("create baseline guild: %v", err)
	}
	baseCounter.queries.Store(0)

	var baseRestCalls atomic.Int64
	baseClient := newMee6MockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if uid, ok := isGetMemberRequest(req); ok {
			baseRestCalls.Add(1)
			time.Sleep(restLatency)
			return jsonResponse(http.StatusOK, memberJSON(guildID, uid, fmt.Sprintf("u-%d", uid), false, false)), nil
		}
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	for i := range cachedCount {
		uid := baseUserID + snowflake.ID(i)
		baseClient.Caches.AddMember(discord.Member{
			GuildID: guildID,
			User:    discord.User{ID: uid, Username: fmt.Sprintf("u-%d", uid)},
		})
	}

	baseStart := time.Now()
	if err := runLegacyMee6Import(baseComp, baseClient, guildID, [][]mee6TestPlayerPayload{pagesMap[0], pagesMap[1]}); err != nil {
		t.Fatalf("baseline import failed: %v", err)
	}
	baseElapsed := time.Since(baseStart)
	baseQueries := baseCounter.queries.Load()

	// 2. Optimized (importMee6Handler with cache-first + bounded REST pool + chunked batch upserts)
	optComp, optDB, optCounter := setupCountedLevelDB(t)
	if err := optDB.Create(&models.Guild{ID: guildID, Name: "OptimizedGuild"}).Error; err != nil {
		t.Fatalf("create optimized guild: %v", err)
	}
	optCounter.queries.Store(0)

	srv := startMockMee6Server(t, pagesMap, nil)
	withMee6TestConfig(t, srv.URL, time.Millisecond)

	var optRestCalls atomic.Int64
	optClient := newMee6MockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if uid, ok := isGetMemberRequest(req); ok {
			optRestCalls.Add(1)
			time.Sleep(restLatency)
			return jsonResponse(http.StatusOK, memberJSON(guildID, uid, fmt.Sprintf("u-%d", uid), false, false)), nil
		}
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	for i := range cachedCount {
		uid := baseUserID + snowflake.ID(i)
		optClient.Caches.AddMember(discord.Member{
			GuildID: guildID,
			User:    discord.User{ID: uid, Username: fmt.Sprintf("u-%d", uid)},
		})
	}

	ev, _, _ := makeImportMee6Event(t, optClient, guildID)
	optStart := time.Now()
	if err := importMee6Handler(optComp, ev); err != nil {
		t.Fatalf("optimized importMee6Handler failed: %v", err)
	}
	optElapsed := time.Since(optStart)
	optQueries := optCounter.queries.Load()

	t.Logf("200-player (100 cached, 100 uncached) MEE6 import metrics:")
	t.Logf("  Baseline : elapsed=%v, rest_calls=%d, sql_queries=%d", baseElapsed, baseRestCalls.Load(), baseQueries)
	t.Logf("  Optimized: elapsed=%v, rest_calls=%d, sql_queries=%d", optElapsed, optRestCalls.Load(), optQueries)

	// Regression assertions
	if baseRestCalls.Load() != totalPlayer {
		t.Fatalf("expected baseline REST calls=%d, got %d", totalPlayer, baseRestCalls.Load())
	}
	if optRestCalls.Load() != totalPlayer-cachedCount {
		t.Fatalf("regression: expected optimized REST calls=%d (0 for cached members), got %d", totalPlayer-cachedCount, optRestCalls.Load())
	}
	// 200 players / 50 chunk size = 4 chunks * 2 batch INSERT statements = 8 batch queries (+ guild lookup & flag update <= 15 total).
	if optQueries > 20 {
		t.Fatalf("regression: expected chunked SQL queries <= 20, got %d (baseline=%d)", optQueries, baseQueries)
	}
	if optQueries*20 >= baseQueries {
		t.Fatalf("expected at least 20x SQL query reduction: baseline=%d, optimized=%d", baseQueries, optQueries)
	}
	if optElapsed >= baseElapsed {
		t.Fatalf("expected optimized elapsed (%v) < baseline elapsed (%v)", optElapsed, baseElapsed)
	}

	var importedRows int64
	if err := optDB.Model(&models.Member{}).Where("guild_id = ?", guildID).Count(&importedRows).Error; err != nil {
		t.Fatalf("count imported members: %v", err)
	}
	if importedRows != totalPlayer {
		t.Fatalf("expected %d imported members, got %d", totalPlayer, importedRows)
	}
}

func BenchmarkMee6Import_BaselineVsOptimized(b *testing.B) {
	const (
		pageCount   = 2
		perPage     = 100
		cachedCount = 100
		restLatency = 500 * time.Microsecond
	)
	guildID := snowflake.ID(90001)
	baseUserID := snowflake.ID(90100)
	pagesMap := buildMultiPageDataset(baseUserID, pageCount, perPage)

	b.Run("Baseline", func(b *testing.B) {
		for range b.N {
			b.StopTimer()
			comp, gdb, _ := setupCountedLevelDB(b)
			_ = gdb.Create(&models.Guild{ID: guildID, Name: "BenchBase"}).Error
			client := newMee6MockRestClient(b, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if uid, ok := isGetMemberRequest(req); ok {
					time.Sleep(restLatency)
					return jsonResponse(http.StatusOK, memberJSON(guildID, uid, fmt.Sprintf("u-%d", uid), false, false)), nil
				}
				return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
			}))
			for i := range cachedCount {
				uid := baseUserID + snowflake.ID(i)
				client.Caches.AddMember(discord.Member{
					GuildID: guildID,
					User:    discord.User{ID: uid, Username: fmt.Sprintf("u-%d", uid)},
				})
			}
			b.StartTimer()
			if err := runLegacyMee6Import(comp, client, guildID, [][]mee6TestPlayerPayload{pagesMap[0], pagesMap[1]}); err != nil {
				b.Fatalf("baseline failed: %v", err)
			}
		}
	})

	b.Run("Optimized", func(b *testing.B) {
		srv := startMockMee6Server(b, pagesMap, nil)
		withMee6TestConfig(b, srv.URL, time.Millisecond)

		for range b.N {
			b.StopTimer()
			comp, gdb, _ := setupCountedLevelDB(b)
			_ = gdb.Create(&models.Guild{ID: guildID, Name: "BenchOpt"}).Error
			client := newMee6MockRestClient(b, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if uid, ok := isGetMemberRequest(req); ok {
					time.Sleep(restLatency)
					return jsonResponse(http.StatusOK, memberJSON(guildID, uid, fmt.Sprintf("u-%d", uid), false, false)), nil
				}
				return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
			}))
			for i := range cachedCount {
				uid := baseUserID + snowflake.ID(i)
				client.Caches.AddMember(discord.Member{
					GuildID: guildID,
					User:    discord.User{ID: uid, Username: fmt.Sprintf("u-%d", uid)},
				})
			}
			ev, _, _ := makeImportMee6Event(b, client, guildID)
			b.StartTimer()
			if err := importMee6Handler(comp, ev); err != nil {
				b.Fatalf("optimized failed: %v", err)
			}
		}
	})
}
