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
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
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
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/xppoint"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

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
		dbType := strings.ToLower(field.TagSettings["TYPE"])
		if field.DataType == "time" || dbType == "datetime" || dbType == "timestamp" {
			colType = "DATETIME"
		} else if field.DataType == "int" || field.DataType == "uint" || strings.Contains(dbType, "int") {
			colType = "INTEGER"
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
	if err := db.Exec(query).Error; err != nil {
		return err
	}
	for _, idx := range stmt.Schema.ParseIndexes() {
		var idxCols []string
		for _, f := range idx.Fields {
			idxCols = append(idxCols, fmt.Sprintf("`%s`", f.DBName))
		}
		uniqueStr := ""
		if idx.Class == "UNIQUE" {
			uniqueStr = "UNIQUE "
		}
		idxQuery := fmt.Sprintf("CREATE %sINDEX IF NOT EXISTS `%s` ON `%s` (%s)", uniqueStr, idx.Name, tableName, strings.Join(idxCols, ", "))
		if err := db.Exec(idxQuery).Error; err != nil {
			return err
		}
	}
	return nil
}

func setupLevelTestDB(t *testing.T) (*components.Components, *gorm.DB) {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Member{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return c, gdb
}

func newMockRestClient(t *testing.T, rt http.RoundTripper) *bot.Client {
	t.Helper()
	httpClient := &http.Client{Transport: rt}
	return &bot.Client{
		ApplicationID: snowflake.ID(999000),
		Caches:        cache.New(cache.WithCaches(cache.FlagsAll)),
		Rest:          rest.New(rest.NewClient("Bot test-token", rest.WithHTTPClient(httpClient))),
	}
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestSyncMemberFromMessageSearch_InitializesAndGrantsRolesWithoutNotification(t *testing.T) {
	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(10001)
	userID := snowflake.ID(20001)
	role1 := snowflake.ID(30001)
	role2 := snowflake.ID(30002)
	role10 := snowflake.ID(30010)

	g := &models.Guild{
		ID:   guildID,
		Name: "SyncGuild",
		LevelRole: map[int]snowflake.ID{
			1:  role1,
			2:  role2,
			10: role10,
		},
	}
	if err := gdb.Create(g).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: userID}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	m := &models.Member{GuildID: guildID, UserID: userID}
	if err := gdb.Create(m).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}

	var mu sync.Mutex
	var grantedRoles []string
	var sentMessages int
	var searchQuery string

	// 40 messages * 15 XP = 600 XP -> Level 2 (L1=175, L2=400, L3=675)
	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/messages/search"):
			searchQuery = req.URL.RawQuery
			return jsonResponse(http.StatusOK, `{"total_results":40,"messages":[]}`), nil
		case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/roles/"):
			parts := strings.Split(req.URL.Path, "/")
			grantedRoles = append(grantedRoles, parts[len(parts)-1])
			return jsonResponse(http.StatusNoContent, ""), nil
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/messages"):
			sentMessages++
			return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
		default:
			return jsonResponse(http.StatusNotFound, `{"message":"unexpected"}`), nil
		}
	}))

	updated := syncMemberFromMessageSearch(context.Background(), c, client, g, m, snowflake.ID(555555))

	if !strings.Contains(searchQuery, "author_id=20001") || !strings.Contains(searchQuery, "max_id=555555") {
		t.Fatalf("expected search query to filter author_id=20001, got %q", searchQuery)
	}
	if updated.XP != xppoint.XP(600) {
		t.Fatalf("expected XP=600, got %d", updated.XP)
	}
	if updated.MessageCount != 40 {
		t.Fatalf("expected MessageCount=40, got %d", updated.MessageCount)
	}
	if updated.SearchSyncedAt == nil {
		t.Fatal("expected SearchSyncedAt to be set")
	}
	if updated.LastNotifiedLevel == nil || *updated.LastNotifiedLevel != 2 {
		t.Fatalf("expected LastNotifiedLevel=2, got %v", updated.LastNotifiedLevel)
	}
	if sentMessages != 0 {
		t.Fatalf("expected no level-up notification messages, got %d", sentMessages)
	}
	if len(grantedRoles) != 2 || grantedRoles[0] != role1.String() || grantedRoles[1] != role2.String() {
		t.Fatalf("expected roles [%s %s] granted, got %v", role1, role2, grantedRoles)
	}

	// Verify persisted in DB.
	var stored models.Member
	if err := gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error; err != nil {
		t.Fatalf("reload member: %v", err)
	}
	if stored.XP != xppoint.XP(600) || stored.MessageCount != 40 || stored.SearchSyncedAt == nil {
		t.Fatalf("unexpected persisted member: %+v", stored)
	}
}

func TestSyncMemberFromMessageSearch_MaxMergePreservesHigherExistingValues(t *testing.T) {
	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(10002)
	userID := snowflake.ID(20002)
	g := &models.Guild{ID: guildID, Name: "MaxMergeGuild"}
	_ = gdb.Create(g).Error
	_ = gdb.Create(&models.User{ID: userID}).Error
	m := &models.Member{
		GuildID:      guildID,
		UserID:       userID,
		XP:           xppoint.XP(5000),
		MessageCount: 10,
	}
	_ = gdb.Create(m).Error

	// Search reports 50 messages -> estimated XP = 750 (< 5000), MessageCount = 50 (> 10).
	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"total_results":50,"messages":[]}`), nil
	}))

	updated := syncMemberFromMessageSearch(context.Background(), c, client, g, m, 0)

	if updated.XP != xppoint.XP(5000) {
		t.Fatalf("expected existing higher XP=5000 preserved, got %d", updated.XP)
	}
	if updated.MessageCount != 50 {
		t.Fatalf("expected MessageCount raised to 50, got %d", updated.MessageCount)
	}
	if updated.SearchSyncedAt == nil {
		t.Fatal("expected SearchSyncedAt to be set")
	}
}

func TestSyncMemberFromMessageSearch_SkipsOnIndexingOrError(t *testing.T) {
	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(10003)
	userID1 := snowflake.ID(20003)
	userID2 := snowflake.ID(20004)
	g := &models.Guild{ID: guildID, Name: "RetryGuild"}
	_ = gdb.Create(g).Error
	_ = gdb.Create(&models.User{ID: userID1}).Error
	_ = gdb.Create(&models.User{ID: userID2}).Error
	m1 := &models.Member{GuildID: guildID, UserID: userID1}
	m2 := &models.Member{GuildID: guildID, UserID: userID2}
	_ = gdb.Create(m1).Error
	_ = gdb.Create(m2).Error

	// Case 1a: Deep historical indexing in progress -> SearchSyncedAt stays nil.
	clientIndexing := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"doing_deep_historical_index":true,"total_results":0,"messages":[]}`), nil
	}))
	res1a := syncMemberFromMessageSearch(context.Background(), c, clientIndexing, g, m1, 0)
	if res1a.SearchSyncedAt != nil || res1a.XP != 0 || res1a.MessageCount != 0 {
		t.Fatalf("expected deep-indexing response to skip sync, got %+v", res1a)
	}

	// Case 1b: HTTP 202 indexing in progress with short ctx -> SearchSyncedAt stays nil.
	client202 := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusAccepted, `{"message":"Index not yet available","code":110000,"documents_indexed":0,"retry_after":5}`), nil
	}))
	shortCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	res1b := syncMemberFromMessageSearch(shortCtx, c, client202, g, m1, 0)
	if res1b.SearchSyncedAt != nil || res1b.XP != 0 || res1b.MessageCount != 0 {
		t.Fatalf("expected 202 indexing response to skip sync, got %+v", res1b)
	}

	// Case 2: HTTP 403 / 500 error -> SearchSyncedAt stays nil.
	clientErr := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusForbidden, `{"message":"Missing Access","code":50001}`), nil
	}))
	res2 := syncMemberFromMessageSearch(context.Background(), c, clientErr, g, m2, 0)
	if res2.SearchSyncedAt != nil || res2.XP != 0 || res2.MessageCount != 0 {
		t.Fatalf("expected API error to skip sync, got %+v", res2)
	}
}

func TestSyncMemberFromMessageSearch_ConcurrentCallsOnlySearchOnce(t *testing.T) {
	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(10004)
	userID := snowflake.ID(20005)
	g := &models.Guild{ID: guildID, Name: "ConcurrentGuild"}
	_ = gdb.Create(g).Error
	_ = gdb.Create(&models.User{ID: userID}).Error
	m := &models.Member{GuildID: guildID, UserID: userID}
	_ = gdb.Create(m).Error

	var searchCalls atomic.Int32
	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		searchCalls.Add(1)
		time.Sleep(30 * time.Millisecond)
		return jsonResponse(http.StatusOK, `{"total_results":20,"messages":[]}`), nil
	}))

	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mCopy := *m
			syncMemberFromMessageSearch(context.Background(), c, client, g, &mCopy, 0)
		}()
	}
	wg.Wait()

	if got := searchCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 search API call under concurrency, got %d", got)
	}
}

func TestResetHandler_SetsSearchSyncedAtToPreventReinit(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(10005)
	userID := snowflake.ID(20006)
	g := &models.Guild{ID: guildID, Name: "ResetGuild"}
	_ = gdb.Create(g).Error
	_ = gdb.Create(&models.User{ID: userID}).Error
	_ = gdb.Create(&models.Member{GuildID: guildID, UserID: userID, XP: xppoint.XP(300)}).Error

	payload, err := json.Marshal(map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "reset-token",
		"guild_id":       guildID.String(),
		"locale":         "ja",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member":         map[string]any{"user": map[string]any{"id": "99999", "username": "admin"}},
		"data": map[string]any{
			"id":   "111",
			"name": "level",
			"type": discord.ApplicationCommandTypeSlash,
			"options": []map[string]any{
				{
					"name": "reset",
					"type": discord.ApplicationCommandOptionTypeSubCommand,
					"options": []map[string]any{
						{
							"name":  "target",
							"type":  discord.ApplicationCommandOptionTypeUser,
							"value": userID.String(),
						},
					},
				},
			},
			"resolved": map[string]any{
				"users": map[string]any{
					userID.String(): map[string]any{"id": userID.String(), "username": "target"},
				},
				"members": map[string]any{
					userID.String(): map[string]any{"roles": []string{}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
	}
	var searchCalls atomic.Int32
	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		searchCalls.Add(1)
		return jsonResponse(http.StatusOK, `{"total_results":999,"messages":[]}`), nil
	}))
	ev := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}

	if err := resetHandler(c, ev); err != nil {
		t.Fatalf("resetHandler failed: %v", err)
	}

	var stored models.Member
	if err := gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error; err != nil {
		t.Fatalf("reload member: %v", err)
	}
	if stored.XP != 0 {
		t.Fatalf("expected XP=0 after reset, got %d", stored.XP)
	}
	if stored.SearchSyncedAt == nil {
		t.Fatal("expected SearchSyncedAt to be set after reset")
	}

	// Subsequent sync call must not re-query Discord search API or restore old XP.
	res := syncMemberFromMessageSearch(context.Background(), c, client, g, &stored, 0)
	if searchCalls.Load() != 0 {
		t.Fatalf("expected 0 search API calls after reset, got %d", searchCalls.Load())
	}
	if res.XP != 0 {
		t.Fatalf("expected XP to remain 0, got %d", res.XP)
	}
}

func TestRankHandler_DefersAndSyncsUnsyncedMember(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(10006)
	userID := snowflake.ID(20007)
	g := &models.Guild{ID: guildID, Name: "RankGuild"}
	_ = gdb.Create(g).Error
	_ = gdb.Create(&models.User{ID: userID}).Error
	_ = gdb.Create(&models.Member{GuildID: guildID, UserID: userID}).Error

	var mu sync.Mutex
	var eventsLog []string
	var patchedBody string

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/messages/search"):
			eventsLog = append(eventsLog, "search")
			return jsonResponse(http.StatusOK, `{"total_results":20,"messages":[]}`), nil
		case req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/messages/@original"):
			raw, _ := io.ReadAll(req.Body)
			patchedBody = string(raw)
			eventsLog = append(eventsLog, "patch_original")
			return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
		default:
			return jsonResponse(http.StatusNotFound, fmt.Sprintf(`{"message":"unexpected %s %s"}`, req.Method, req.URL.Path)), nil
		}
	}))
	client.Caches.AddGuild(discord.CacheGuild{ID: guildID, Name: "RankGuild"})

	payload, err := json.Marshal(map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "rank-token",
		"guild_id":       guildID.String(),
		"locale":         "ja",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member":         map[string]any{"user": map[string]any{"id": userID.String(), "username": "alice"}},
		"data": map[string]any{
			"id":   "111",
			"name": "level",
			"type": discord.ApplicationCommandTypeSlash,
			"options": []map[string]any{
				{
					"name": "rank",
					"type": discord.ApplicationCommandOptionTypeSubCommand,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
	}
	ev := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(rt discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			mu.Lock()
			if rt == discord.InteractionResponseTypeDeferredCreateMessage {
				eventsLog = append(eventsLog, "defer")
			} else {
				eventsLog = append(eventsLog, "respond")
			}
			mu.Unlock()
			return nil
		},
	}

	if err := rankHandler(c, ev); err != nil {
		t.Fatalf("rankHandler failed: %v", err)
	}

	mu.Lock()
	gotLog := append([]string(nil), eventsLog...)
	gotPatch := patchedBody
	mu.Unlock()
	if len(gotLog) != 3 || gotLog[0] != "defer" || gotLog[1] != "search" || gotLog[2] != "patch_original" {
		t.Fatalf("expected defer -> search -> patch_original, got %v", gotLog)
	}
	// 20 messages * 15 XP = 300 XP (Level 1)
	if !strings.Contains(gotPatch, "300") {
		t.Fatalf("expected patched rank embed to show 300 XP, got %q", gotPatch)
	}
}

func TestSyncMemberFromMessageSearch_RoleFailureAllowsRetry(t *testing.T) {
	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(10007)
	userID := snowflake.ID(20008)
	role1 := snowflake.ID(30011)

	g := &models.Guild{
		ID:        guildID,
		Name:      "RoleRetryGuild",
		LevelRole: map[int]snowflake.ID{1: role1},
	}
	_ = gdb.Create(g).Error
	_ = gdb.Create(&models.User{ID: userID}).Error
	m := &models.Member{GuildID: guildID, UserID: userID}
	_ = gdb.Create(m).Error

	var failRole atomic.Bool
	failRole.Store(true)
	var roleAttempts atomic.Int32

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/messages/search"):
			return jsonResponse(http.StatusOK, `{"total_results":20,"messages":[]}`), nil
		case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/roles/"):
			roleAttempts.Add(1)
			if failRole.Load() {
				return jsonResponse(http.StatusInternalServerError, `{"message":"role grant failed"}`), nil
			}
			return jsonResponse(http.StatusNoContent, ""), nil
		default:
			return jsonResponse(http.StatusNotFound, `{"message":"unexpected"}`), nil
		}
	}))

	// First attempt fails role grant -> original unmodified member returned, SearchSyncedAt stays nil.
	res1 := syncMemberFromMessageSearch(context.Background(), c, client, g, m, 0)
	if res1.SearchSyncedAt != nil || res1.LastNotifiedLevel != nil || res1.XP != 0 {
		t.Fatalf("expected original untouched member on role grant failure, got %+v", res1)
	}

	// Second attempt succeeds -> role granted, XP & SearchSyncedAt persisted.
	failRole.Store(false)
	res2 := syncMemberFromMessageSearch(context.Background(), c, client, g, res1, 0)
	if res2.SearchSyncedAt == nil || res2.XP != xppoint.XP(300) || res2.LastNotifiedLevel == nil || *res2.LastNotifiedLevel != 1 {
		t.Fatalf("expected retry to succeed and persist sync state, got %+v", res2)
	}
	if roleAttempts.Load() != 2 {
		t.Fatalf("expected 2 role grant attempts across retry, got %d", roleAttempts.Load())
	}
}

func TestSyncMemberFromMessageSearch_SaveFailureReturnsOriginalMember(t *testing.T) {
	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(10008)
	userID := snowflake.ID(20009)
	g := &models.Guild{ID: guildID, Name: "SaveFailGuild"}
	_ = gdb.Create(g).Error
	_ = gdb.Create(&models.User{ID: userID}).Error
	m := &models.Member{GuildID: guildID, UserID: userID}
	_ = gdb.Create(m).Error

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		// Drop members table right before Save runs to simulate a DB save failure.
		_ = gdb.Exec("DROP TABLE members").Error
		return jsonResponse(http.StatusOK, `{"total_results":20,"messages":[]}`), nil
	}))

	res := syncMemberFromMessageSearch(context.Background(), c, client, g, m, 0)
	if res.XP != 0 || res.MessageCount != 0 || res.SearchSyncedAt != nil || res.LastNotifiedLevel != nil {
		t.Fatalf("expected original unmodified member on DB save failure, got %+v", res)
	}
}

func TestRankHandler_DeferredErrorHidesInternalDiagnostics(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(10009)
	userID := snowflake.ID(20010)
	g := &models.Guild{ID: guildID, Name: "RankErrGuild"}
	_ = gdb.Create(g).Error
	_ = gdb.Create(&models.User{ID: userID}).Error
	_ = gdb.Create(&models.Member{GuildID: guildID, UserID: userID}).Error

	var patchedBody string
	// Guild is NOT in cache, and GET /guilds/{id} returns 500 -> triggers deferred error path.
	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/messages/search"):
			return jsonResponse(http.StatusOK, `{"total_results":10,"messages":[]}`), nil
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/guilds/"):
			return jsonResponse(http.StatusInternalServerError, `{"message":"internal-secret-db-error"}`), nil
		case req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/messages/@original"):
			raw, _ := io.ReadAll(req.Body)
			patchedBody = string(raw)
			return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
		default:
			return jsonResponse(http.StatusNotFound, `{"message":"unexpected"}`), nil
		}
	}))

	payload, _ := json.Marshal(map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "rank-err-token",
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member":         map[string]any{"user": map[string]any{"id": userID.String(), "username": "bob"}},
		"data": map[string]any{
			"id":      "111",
			"name":    "level",
			"type":    discord.ApplicationCommandTypeSlash,
			"options": []map[string]any{{"name": "rank", "type": discord.ApplicationCommandOptionTypeSubCommand}},
		},
	})
	var aci discord.ApplicationCommandInteraction
	_ = json.Unmarshal(payload, &aci)
	ev := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}

	if err := rankHandler(c, ev); err != nil {
		t.Fatalf("expected deferred error to be handled gracefully without returning internal error, got %v", err)
	}
	if !strings.Contains(patchedBody, "An error occurred") {
		t.Fatalf("expected generic localized error message, got %q", patchedBody)
	}
	if strings.Contains(patchedBody, "internal-secret-db-error") || strings.Contains(patchedBody, ".go:") {
		t.Fatalf("expected no internal diagnostics in public deferred response, got %q", patchedBody)
	}
}

type levelSQLCounter struct {
	mu         sync.Mutex
	statements []string
}

func (l *levelSQLCounter) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *levelSQLCounter) Info(context.Context, string, ...any)     {}
func (l *levelSQLCounter) Warn(context.Context, string, ...any)     {}
func (l *levelSQLCounter) Error(context.Context, string, ...any)    {}
func (l *levelSQLCounter) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	l.mu.Lock()
	l.statements = append(l.statements, sql)
	l.mu.Unlock()
}

func (l *levelSQLCounter) reset() {
	l.mu.Lock()
	l.statements = nil
	l.mu.Unlock()
}

func (l *levelSQLCounter) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.statements))
	copy(out, l.statements)
	return out
}

func countSQLMatching(stmts []string, prefix, substr string) int {
	upperPrefix := strings.ToUpper(prefix)
	upperSubstr := strings.ToUpper(substr)
	n := 0
	for _, s := range stmts {
		u := strings.ToUpper(strings.TrimSpace(s))
		if strings.HasPrefix(u, upperPrefix) && strings.Contains(u, upperSubstr) {
			n++
		}
	}
	return n
}

func setupLevelEventTestDB(t *testing.T) (*components.Components, *gorm.DB, *levelSQLCounter) {
	t.Helper()
	counter := &levelSQLCounter{}
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: counter,
	})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{
		&models.User{},
		&models.Guild{},
		&models.Member{},
		&models.Currency{},
		&models.CurrencySeason{},
		&models.CurrencySeasonUser{},
	} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return c, gdb, counter
}

func newGuildMessageCreateEvent(client *bot.Client, guildID, channelID, userID, messageID snowflake.ID, content string) *events.GuildMessageCreate {
	return &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			MessageID:    messageID,
			Message: discord.Message{
				ID:        messageID,
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   content,
				Author: discord.User{
					ID:       userID,
					Username: "tester",
				},
			},
			ChannelID: channelID,
			GuildID:   guildID,
		},
	}
}

func newTestGuildTextChannel(t *testing.T, guildID, channelID snowflake.ID) discord.GuildTextChannel {
	t.Helper()
	var ch discord.GuildTextChannel
	raw := fmt.Sprintf(`{"id":"%s","guild_id":"%s","type":0}`, channelID, guildID)
	if err := json.Unmarshal([]byte(raw), &ch); err != nil {
		t.Fatalf("unmarshal guild text channel: %v", err)
	}
	return ch
}

func messageHash(content string) string {
	sum := sha1.Sum([]byte(content))
	return hex.EncodeToString(sum[:])
}

func TestEventHandler_SingleMemberUpdateAndPersistsHashesAcrossCooldown(t *testing.T) {
	c, gdb, counter := setupLevelEventTestDB(t)

	guildID := snowflake.ID(80001)
	channelID := snowflake.ID(80002)
	userID := snowflake.ID(80003)

	syncedAt := time.Now().Add(-1 * time.Hour)
	g := &models.Guild{ID: guildID, Name: "EventGuild"}
	if err := gdb.Create(g).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: userID}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	m := &models.Member{
		GuildID:        guildID,
		UserID:         userID,
		LastXP:         time.Now().Add(-10 * time.Minute),
		SearchSyncedAt: &syncedAt,
	}
	if err := gdb.Create(m).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	client.Caches.AddChannel(newTestGuildTextChannel(t, guildID, channelID))

	// 1. Off-cooldown non-duplicate message: exactly 1 UPDATE on members.
	counter.reset()
	ev1 := newGuildMessageCreateEvent(client, guildID, channelID, userID, snowflake.ID(90001), "hello off cooldown")
	if err := eventHandler(c, ev1); err != nil {
		t.Fatalf("eventHandler (off cooldown) failed: %v", err)
	}
	stmts1 := counter.snapshot()
	if got := countSQLMatching(stmts1, "UPDATE", "`MEMBERS`"); got != 1 {
		t.Fatalf("expected exactly 1 UPDATE on members (off cooldown), got %d; stmts=%v", got, stmts1)
	}

	var stored models.Member
	if err := gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error; err != nil {
		t.Fatalf("reload member after msg 1: %v", err)
	}
	if stored.MessageCount != 1 {
		t.Fatalf("expected MessageCount=1, got %d", stored.MessageCount)
	}
	if stored.XP == 0 {
		t.Fatal("expected XP to increase off cooldown")
	}
	wantHash1 := messageHash("hello off cooldown")
	if !slices.Contains(stored.LastMessageHashes, wantHash1) {
		t.Fatalf("expected LastMessageHashes to contain %q, got %v", wantHash1, stored.LastMessageHashes)
	}
	xpAfterMsg1 := stored.XP

	// 2. On-cooldown non-duplicate message: still exactly 1 UPDATE on members, hash persisted, XP unchanged.
	counter.reset()
	ev2 := newGuildMessageCreateEvent(client, guildID, channelID, userID, snowflake.ID(90002), "hello during cooldown")
	if err := eventHandler(c, ev2); err != nil {
		t.Fatalf("eventHandler (on cooldown) failed: %v", err)
	}
	stmts2 := counter.snapshot()
	if got := countSQLMatching(stmts2, "UPDATE", "`MEMBERS`"); got != 1 {
		t.Fatalf("expected exactly 1 UPDATE on members (on cooldown), got %d; stmts=%v", got, stmts2)
	}

	stored = models.Member{}
	if err := gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error; err != nil {
		t.Fatalf("reload member after msg 2: %v", err)
	}
	if stored.MessageCount != 2 {
		t.Fatalf("expected MessageCount=2, got %d", stored.MessageCount)
	}
	if stored.XP != xpAfterMsg1 {
		t.Fatalf("expected XP to stay %d during cooldown, got %d", xpAfterMsg1, stored.XP)
	}
	wantHash2 := messageHash("hello during cooldown")
	if !slices.Contains(stored.LastMessageHashes, wantHash1) || !slices.Contains(stored.LastMessageHashes, wantHash2) {
		t.Fatalf("expected LastMessageHashes to contain both hashes, got %v", stored.LastMessageHashes)
	}

	// 3. Duplicate message: 0 UPDATE on members and MessageCount unchanged.
	counter.reset()
	evDup := newGuildMessageCreateEvent(client, guildID, channelID, userID, snowflake.ID(90003), "hello during cooldown")
	if err := eventHandler(c, evDup); err != nil {
		t.Fatalf("eventHandler (duplicate) failed: %v", err)
	}
	stmtsDup := counter.snapshot()
	if got := countSQLMatching(stmtsDup, "UPDATE", "`MEMBERS`"); got != 0 {
		t.Fatalf("expected 0 UPDATE on members for duplicate message, got %d; stmts=%v", got, stmtsDup)
	}
}

func TestEventHandler_PreservesHashesAcrossInitialSearchSyncAndEvictsOldest(t *testing.T) {
	c, gdb, _ := setupLevelEventTestDB(t)

	guildID := snowflake.ID(81001)
	channelID := snowflake.ID(81002)
	userID := snowflake.ID(81003)

	g := &models.Guild{ID: guildID, Name: "SyncEventGuild"}
	if err := gdb.Create(g).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: userID}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	initialHashes := make([]string, 10)
	for i := range 10 {
		initialHashes[i] = fmt.Sprintf("old-hash-%d", i)
	}
	m := &models.Member{
		GuildID:           guildID,
		UserID:            userID,
		LastXP:            time.Now().Add(-10 * time.Minute),
		LastMessageHashes: initialHashes,
		SearchSyncedAt:    nil,
	}
	if err := gdb.Create(m).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/messages/search") {
			return jsonResponse(http.StatusOK, `{"total_results":10,"messages":[]}`), nil
		}
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	client.Caches.AddChannel(newTestGuildTextChannel(t, guildID, channelID))

	ev := newGuildMessageCreateEvent(client, guildID, channelID, userID, snowflake.ID(91001), "first synced message")
	if err := eventHandler(c, ev); err != nil {
		t.Fatalf("eventHandler failed: %v", err)
	}

	var stored models.Member
	if err := gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error; err != nil {
		t.Fatalf("reload member: %v", err)
	}
	if stored.SearchSyncedAt == nil {
		t.Fatal("expected SearchSyncedAt to be set")
	}
	if stored.MessageCount != 11 {
		t.Fatalf("expected MessageCount=11 (10 synced + 1 new), got %d", stored.MessageCount)
	}
	wantHash := messageHash("first synced message")
	if len(stored.LastMessageHashes) != 10 {
		t.Fatalf("expected LastMessageHashes length 10 after eviction, got %d: %v", len(stored.LastMessageHashes), stored.LastMessageHashes)
	}
	if slices.Contains(stored.LastMessageHashes, "old-hash-0") {
		t.Fatalf("expected oldest hash old-hash-0 to be evicted, got %v", stored.LastMessageHashes)
	}
	if stored.LastMessageHashes[9] != wantHash {
		t.Fatalf("expected newest hash %q at index 9, got %v", wantHash, stored.LastMessageHashes)
	}
}
