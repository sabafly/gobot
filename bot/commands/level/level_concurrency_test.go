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
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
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
	"github.com/sabafly/gobot/internal/permissions"
	"github.com/sabafly/gobot/internal/xppoint"
)

func setupLevelConcurrentTestDB(t *testing.T) (*components.Components, *gorm.DB) {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate", filepath.Join(t.TempDir(), "level_concurrent.db"))
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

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
	return c, gdb
}

func makeTransferEvent(
	t *testing.T,
	client *bot.Client,
	guildID, fromUserID, toUserID snowflake.ID,
) (*events.ApplicationCommandInteractionCreate, *[]discord.Embed) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "transfer-token",
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member":         map[string]any{"user": map[string]any{"id": fromUserID.String(), "username": "fromUser"}},
		"data": map[string]any{
			"id":   "111",
			"name": "level",
			"type": discord.ApplicationCommandTypeSlash,
			"options": []map[string]any{
				{
					"name": "transfer",
					"type": discord.ApplicationCommandOptionTypeSubCommand,
					"options": []map[string]any{
						{
							"name":  "to",
							"type":  discord.ApplicationCommandOptionTypeUser,
							"value": toUserID.String(),
						},
					},
				},
			},
			"resolved": map[string]any{
				"users": map[string]any{
					toUserID.String(): map[string]any{"id": toUserID.String(), "username": "toUser"},
				},
				"members": map[string]any{
					toUserID.String(): map[string]any{"roles": []string{}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal transfer payload: %v", err)
	}
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal transfer interaction: %v", err)
	}
	var gotEmbeds []discord.Embed
	ev := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			if msg, ok := data.(discord.MessageCreate); ok {
				gotEmbeds = msg.Embeds
			}
			return nil
		},
	}
	return ev, &gotEmbeds
}

func makeResetEvent(
	t *testing.T,
	client *bot.Client,
	guildID, targetUserID snowflake.ID,
) *events.ApplicationCommandInteractionCreate {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "reset-token",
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
					"name": "reset",
					"type": discord.ApplicationCommandOptionTypeSubCommand,
					"options": []map[string]any{
						{
							"name":  "target",
							"type":  discord.ApplicationCommandOptionTypeUser,
							"value": targetUserID.String(),
						},
					},
				},
			},
			"resolved": map[string]any{
				"users": map[string]any{
					targetUserID.String(): map[string]any{"id": targetUserID.String(), "username": "target"},
				},
				"members": map[string]any{
					targetUserID.String(): map[string]any{"roles": []string{}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal reset payload: %v", err)
	}
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal reset interaction: %v", err)
	}
	return &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}
}

func TestEventHandler_ConcurrentMessagesEnforceCooldownAndPreserveAllUpdates(t *testing.T) {
	c, gdb := setupLevelConcurrentTestDB(t)

	guildID := snowflake.ID(71001)
	channelID := snowflake.ID(71002)
	userID := snowflake.ID(71003)
	syncedAt := time.Now().Add(-1 * time.Hour)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "ConcurrentMsgGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: userID}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := gdb.Create(&models.Member{
		GuildID:        guildID,
		UserID:         userID,
		LastXP:         time.Now().Add(-10 * time.Minute),
		SearchSyncedAt: &syncedAt,
	}).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}

	client := newMockRestClient(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	client.Caches.AddChannel(newTestGuildTextChannel(t, guildID, channelID))

	const msgCount = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, msgCount)

	for i := range msgCount {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			content := fmt.Sprintf("concurrent-message-%d", idx)
			ev := newGuildMessageCreateEvent(client, guildID, channelID, userID, snowflake.ID(72000+idx), content)
			if err := eventHandler(c, ev); err != nil {
				errCh <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("eventHandler returned unexpected error: %v", err)
	}

	var stored models.Member
	if err := gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error; err != nil {
		t.Fatalf("reload member: %v", err)
	}
	if stored.MessageCount != msgCount {
		t.Fatalf("expected MessageCount=%d with no lost updates, got %d", msgCount, stored.MessageCount)
	}
	if stored.XP < 15 || stored.XP > 30 {
		t.Fatalf("expected XP in [15, 30] (3-minute cooldown enforced once), got %d", stored.XP)
	}
	if len(stored.LastMessageHashes) != msgCount {
		t.Fatalf("expected %d stored message hashes, got %d: %v", msgCount, len(stored.LastMessageHashes), stored.LastMessageHashes)
	}
	for i := range msgCount {
		want := messageHash(fmt.Sprintf("concurrent-message-%d", i))
		if !slices.Contains(stored.LastMessageHashes, want) {
			t.Fatalf("missing hash for message %d (%s) in %v", i, want, stored.LastMessageHashes)
		}
	}
}

func TestTransferHandler_ConcurrentTransfersFromSameSourceNoDuplication(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupLevelConcurrentTestDB(t)

	guildID := snowflake.ID(72001)
	fromID := snowflake.ID(72101)
	toAID := snowflake.ID(72102)
	toBID := snowflake.ID(72103)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "ConcurrentTransferGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	_ = seedMember(t, gdb, guildID, fromID, xppoint.XP(600))
	_ = seedMember(t, gdb, guildID, toAID, xppoint.XP(100))
	_ = seedMember(t, gdb, guildID, toBID, xppoint.XP(50))

	client := newMockRestClient(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	client.Caches.AddGuild(discord.CacheGuild{ID: guildID, Name: "ConcurrentTransferGuild"})

	evA, _ := makeTransferEvent(t, client, guildID, fromID, toAID)
	evB, _ := makeTransferEvent(t, client, guildID, fromID, toBID)

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for _, ev := range []*events.ApplicationCommandInteractionCreate{evA, evB} {
		wg.Add(1)
		go func(e *events.ApplicationCommandInteractionCreate) {
			defer wg.Done()
			<-start
			if err := transferHandler(c, e); err != nil {
				errCh <- err
			}
		}(ev)
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("transferHandler failed: %v", err)
	}

	var storedFrom, storedA, storedB models.Member
	_ = gdb.First(&storedFrom, "guild_id = ? AND user_id = ?", guildID, fromID).Error
	_ = gdb.First(&storedA, "guild_id = ? AND user_id = ?", guildID, toAID).Error
	_ = gdb.First(&storedB, "guild_id = ? AND user_id = ?", guildID, toBID).Error

	if storedFrom.XP != 0 {
		t.Fatalf("expected source XP=0, got %d", storedFrom.XP)
	}
	total := uint64(storedFrom.XP) + uint64(storedA.XP) + uint64(storedB.XP)
	if total != 750 {
		t.Fatalf("expected conserved total XP=750, got %d (from=%d, A=%d, B=%d)", total, storedFrom.XP, storedA.XP, storedB.XP)
	}
}

func TestTransferHandler_ConcurrentOppositeDirectionNoDeadlock(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupLevelConcurrentTestDB(t)

	guildID := snowflake.ID(73001)
	userA := snowflake.ID(73101)
	userB := snowflake.ID(73102)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "DeadlockFreeGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	_ = seedMember(t, gdb, guildID, userA, xppoint.XP(500))
	_ = seedMember(t, gdb, guildID, userB, xppoint.XP(300))

	client := newMockRestClient(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	client.Caches.AddGuild(discord.CacheGuild{ID: guildID, Name: "DeadlockFreeGuild"})

	const pairs = 6
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, pairs*2)

	for range pairs {
		evAB, _ := makeTransferEvent(t, client, guildID, userA, userB)
		evBA, _ := makeTransferEvent(t, client, guildID, userB, userA)
		for _, ev := range []*events.ApplicationCommandInteractionCreate{evAB, evBA} {
			wg.Add(1)
			go func(e *events.ApplicationCommandInteractionCreate) {
				defer wg.Done()
				<-start
				if err := transferHandler(c, e); err != nil {
					errCh <- err
				}
			}(ev)
		}
	}
	close(start)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("opposite-direction concurrent transfers deadlocked")
	}
	close(errCh)
	for err := range errCh {
		t.Fatalf("transferHandler error: %v", err)
	}

	var storedA, storedB models.Member
	_ = gdb.First(&storedA, "guild_id = ? AND user_id = ?", guildID, userA).Error
	_ = gdb.First(&storedB, "guild_id = ? AND user_id = ?", guildID, userB).Error
	if total := uint64(storedA.XP) + uint64(storedB.XP); total != 800 {
		t.Fatalf("expected conserved total XP=800, got %d (A=%d, B=%d)", total, storedA.XP, storedB.XP)
	}
}

func TestResetHandler_ConcurrentWithMessagesDoesNotResurrectOldXP(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupLevelConcurrentTestDB(t)

	guildID := snowflake.ID(74001)
	channelID := snowflake.ID(74002)
	userID := snowflake.ID(74003)
	syncedAt := time.Now().Add(-1 * time.Hour)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "ResetRaceGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: userID}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := gdb.Create(&models.Member{
		GuildID:        guildID,
		UserID:         userID,
		XP:             xppoint.XP(5000),
		LastXP:         time.Now().Add(-10 * time.Minute),
		SearchSyncedAt: &syncedAt,
	}).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}

	client := newMockRestClient(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	client.Caches.AddChannel(newTestGuildTextChannel(t, guildID, channelID))

	resetEv := makeResetEvent(t, client, guildID, userID)

	const msgCount = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, msgCount+1)

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if err := resetHandler(c, resetEv); err != nil {
			errCh <- err
		}
	}()

	for i := range msgCount {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			ev := newGuildMessageCreateEvent(client, guildID, channelID, userID, snowflake.ID(74500+idx), fmt.Sprintf("reset-race-msg-%d", idx))
			if err := eventHandler(c, ev); err != nil {
				errCh <- err
			}
		}(i)
	}

	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("unexpected error during reset+message race: %v", err)
	}

	var stored models.Member
	if err := gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error; err != nil {
		t.Fatalf("reload member: %v", err)
	}
	// Reset must never be overwritten with pre-reset 5000 XP; after reset at most one message's XP (<=30) can be added.
	if stored.XP > 30 {
		t.Fatalf("pre-reset XP resurrected: expected XP <= 30, got %d", stored.XP)
	}
}

func TestTransferHandler_CreateMessageFailureDoesNotRollbackXPOrRoles(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupLevelConcurrentTestDB(t)

	guildID := snowflake.ID(75001)
	fromID := snowflake.ID(75101)
	toID := snowflake.ID(75102)
	role1 := snowflake.ID(75201)
	role2 := snowflake.ID(75202)

	g := &models.Guild{
		ID:             guildID,
		Name:           "TransferMsgFailGuild",
		LevelUpMessage: "Congrats {user} -> {after_level}",
		LevelRole: map[int]snowflake.ID{
			1: role1,
			2: role2,
		},
	}
	if err := gdb.Create(g).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	// 600 XP -> Level 2 (L1=175, L2=400, L3=675)
	_ = seedMember(t, gdb, guildID, fromID, xppoint.XP(600))
	_ = seedMember(t, gdb, guildID, toID, xppoint.XP(0))

	var mu sync.Mutex
	var grantedRoles []string
	var msgAttempts int

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/roles/"):
			parts := strings.Split(req.URL.Path, "/")
			grantedRoles = append(grantedRoles, parts[len(parts)-1])
			return jsonResponse(http.StatusNoContent, ""), nil
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/messages"):
			msgAttempts++
			return jsonResponse(http.StatusInternalServerError, `{"message":"channel send failed"}`), nil
		default:
			return jsonResponse(http.StatusOK, `{}`), nil
		}
	}))
	client.Caches.AddGuild(discord.CacheGuild{ID: guildID, Name: "TransferMsgFailGuild"})

	ev, gotEmbeds := makeTransferEvent(t, client, guildID, fromID, toID)
	if err := transferHandler(c, ev); err != nil {
		t.Fatalf("transferHandler failed on post-commit notification error: %v", err)
	}
	if len(*gotEmbeds) != 3 {
		t.Fatalf("expected 3 transfer response embeds, got %d", len(*gotEmbeds))
	}

	var storedFrom, storedTo models.Member
	_ = gdb.First(&storedFrom, "guild_id = ? AND user_id = ?", guildID, fromID).Error
	_ = gdb.First(&storedTo, "guild_id = ? AND user_id = ?", guildID, toID).Error

	if storedFrom.XP != 0 {
		t.Fatalf("expected committed fromUser XP=0, got %d", storedFrom.XP)
	}
	if storedTo.XP != 600 {
		t.Fatalf("expected committed toUser XP=600 (not rolled back), got %d", storedTo.XP)
	}
	if storedTo.LastNotifiedLevel == nil || *storedTo.LastNotifiedLevel != 2 {
		t.Fatalf("expected toUser LastNotifiedLevel=2, got %v", storedTo.LastNotifiedLevel)
	}
	if msgAttempts != 1 {
		t.Fatalf("expected 1 CreateMessage attempt, got %d", msgAttempts)
	}
	wantRoles := []string{role1.String(), role2.String()}
	if !slices.Equal(grantedRoles, wantRoles) {
		t.Fatalf("expected roles %v granted, got %v", wantRoles, grantedRoles)
	}
}

func TestAddXp_PartialRoleGrantFailurePreservesXPAndRetriesRemainingRoles(t *testing.T) {
	_, gdb := setupLevelConcurrentTestDB(t)

	guildID := snowflake.ID(76001)
	channelID := snowflake.ID(76002)
	userID := snowflake.ID(76003)
	role1 := snowflake.ID(76101)
	role2 := snowflake.ID(76102)
	role3 := snowflake.ID(76103)

	g := &models.Guild{
		ID:             guildID,
		Name:           "PartialRoleGuild",
		LevelUpMessage: "Level {after_level}",
		LevelRole: map[int]snowflake.ID{
			1: role1,
			2: role2,
			3: role3,
		},
	}
	_ = gdb.Create(g).Error
	m := seedMember(t, gdb, guildID, userID, xppoint.XP(0))

	var failRole2 atomic.Bool
	failRole2.Store(true)
	var mu sync.Mutex
	var grantedRoles []string

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/roles/"):
			parts := strings.Split(req.URL.Path, "/")
			rID := parts[len(parts)-1]
			if rID == role2.String() && failRole2.Load() {
				return jsonResponse(http.StatusInternalServerError, `{"message":"temporary failure"}`), nil
			}
			grantedRoles = append(grantedRoles, rID)
			return jsonResponse(http.StatusNoContent, ""), nil
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/messages"):
			return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
		default:
			return jsonResponse(http.StatusOK, `{}`), nil
		}
	}))

	// 700 XP -> Level 3 (L1=175, L2=400, L3=675). Role 1 succeeds, Role 2 fails.
	if _, err := addXp(context.Background(), 700, client, m, g, channelID, "alice", true, gdb); err != nil {
		t.Fatalf("first addXp failed: %v", err)
	}

	var stored models.Member
	_ = gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error
	if stored.XP != 700 {
		t.Fatalf("expected committed XP=700 preserved, got %d", stored.XP)
	}
	if stored.LastNotifiedLevel == nil || *stored.LastNotifiedLevel != 1 {
		t.Fatalf("expected LastNotifiedLevel=1 (highest granted role), got %v", stored.LastNotifiedLevel)
	}

	// Next XP update retries remaining roles (role2, role3) without re-granting role1.
	failRole2.Store(false)
	if _, err := addXp(context.Background(), 10, client, &stored, g, channelID, "alice", true, gdb); err != nil {
		t.Fatalf("second addXp failed: %v", err)
	}

	_ = gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error
	if stored.XP != 710 {
		t.Fatalf("expected XP=710, got %d", stored.XP)
	}
	if stored.LastNotifiedLevel == nil || *stored.LastNotifiedLevel != 3 {
		t.Fatalf("expected LastNotifiedLevel=3 after retry, got %v", stored.LastNotifiedLevel)
	}
	wantRoles := []string{role1.String(), role2.String(), role3.String()}
	if !slices.Equal(grantedRoles, wantRoles) {
		t.Fatalf("expected granted roles %v, got %v", wantRoles, grantedRoles)
	}
}

func TestAddXp_FirstRoleFailureWithNilLastNotifiedLevelRetriesNextUpdate(t *testing.T) {
	_, gdb := setupLevelConcurrentTestDB(t)

	guildID := snowflake.ID(77001)
	channelID := snowflake.ID(77002)
	userID := snowflake.ID(77003)
	role1 := snowflake.ID(77101)

	g := &models.Guild{
		ID:             guildID,
		Name:           "NilNotifiedRetryGuild",
		LevelUpMessage: "Level {after_level}",
		LevelRole:      map[int]snowflake.ID{1: role1},
	}
	_ = gdb.Create(g).Error
	m := seedMember(t, gdb, guildID, userID, xppoint.XP(165))

	var failRole atomic.Bool
	failRole.Store(true)
	var roleGrants atomic.Int32

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/roles/"):
			if failRole.Load() {
				return jsonResponse(http.StatusInternalServerError, `{"message":"fail"}`), nil
			}
			roleGrants.Add(1)
			return jsonResponse(http.StatusNoContent, ""), nil
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/messages"):
			return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
		default:
			return jsonResponse(http.StatusOK, `{}`), nil
		}
	}))

	if _, err := addXp(context.Background(), 20, client, m, g, channelID, "bob", true, gdb); err != nil {
		t.Fatalf("first addXp failed: %v", err)
	}

	var stored models.Member
	_ = gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error
	if stored.XP != 185 {
		t.Fatalf("expected XP=185, got %d", stored.XP)
	}
	if stored.LastNotifiedLevel == nil || *stored.LastNotifiedLevel != 0 {
		t.Fatalf("expected LastNotifiedLevel=0 baseline so retry occurs, got %v", stored.LastNotifiedLevel)
	}

	failRole.Store(false)
	if _, err := addXp(context.Background(), 10, client, &stored, g, channelID, "bob", true, gdb); err != nil {
		t.Fatalf("retry addXp failed: %v", err)
	}

	_ = gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, userID).Error
	if stored.LastNotifiedLevel == nil || *stored.LastNotifiedLevel != 1 {
		t.Fatalf("expected LastNotifiedLevel=1 after retry, got %v", stored.LastNotifiedLevel)
	}
	if roleGrants.Load() != 1 {
		t.Fatalf("expected role1 to be granted once on retry, got %d", roleGrants.Load())
	}
}

func TestLevelWrites_PreserveMemberPermission(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupLevelConcurrentTestDB(t)

	guildID := snowflake.ID(78001)
	channelID := snowflake.ID(78002)
	userA := snowflake.ID(78101)
	userB := snowflake.ID(78102)

	g := &models.Guild{ID: guildID, Name: "PermPreserveGuild"}
	_ = gdb.Create(g).Error
	_ = gdb.Create(&models.User{ID: userA}).Error
	_ = gdb.Create(&models.User{ID: userB}).Error

	var perm permissions.Permission
	perm.Set("custom.perm", true)

	_ = gdb.Create(&models.Member{
		GuildID:    guildID,
		UserID:     userA,
		Permission: perm,
		XP:         xppoint.XP(100),
		LastXP:     time.Now().Add(-10 * time.Minute),
	}).Error
	_ = gdb.Create(&models.Member{
		GuildID:    guildID,
		UserID:     userB,
		Permission: perm,
		XP:         xppoint.XP(50),
	}).Error

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/messages/search") {
			return jsonResponse(http.StatusOK, `{"total_results":15,"messages":[]}`), nil
		}
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	client.Caches.AddGuild(discord.CacheGuild{ID: guildID, Name: "PermPreserveGuild"})
	client.Caches.AddChannel(newTestGuildTextChannel(t, guildID, channelID))

	assertPermIntact := func(label string, uid snowflake.ID) {
		t.Helper()
		var stored models.Member
		if err := gdb.First(&stored, "guild_id = ? AND user_id = ?", guildID, uid).Error; err != nil {
			t.Fatalf("%s: reload member: %v", label, err)
		}
		if !stored.Permission.Enabled("custom.perm") {
			t.Fatalf("%s: member Permission was overwritten/lost: %+v", label, stored.Permission)
		}
	}

	// 1. syncMemberFromMessageSearch + eventHandler
	evMsg := newGuildMessageCreateEvent(client, guildID, channelID, userA, snowflake.ID(78901), "perm test msg")
	if err := eventHandler(c, evMsg); err != nil {
		t.Fatalf("eventHandler failed: %v", err)
	}
	assertPermIntact("eventHandler+sync", userA)

	// 2. transferHandler
	evTransfer, _ := makeTransferEvent(t, client, guildID, userA, userB)
	if err := transferHandler(c, evTransfer); err != nil {
		t.Fatalf("transferHandler failed: %v", err)
	}
	assertPermIntact("transferHandler(from)", userA)
	assertPermIntact("transferHandler(to)", userB)

	// 3. setMemberXP (MEE6 import write path)
	if err := setMemberXP(gdb, guildID, userA, xppoint.XP(999)); err != nil {
		t.Fatalf("setMemberXP failed: %v", err)
	}
	assertPermIntact("setMemberXP", userA)

	// 4. resetHandler
	evReset := makeResetEvent(t, client, guildID, userA)
	if err := resetHandler(c, evReset); err != nil {
		t.Fatalf("resetHandler failed: %v", err)
	}
	assertPermIntact("resetHandler", userA)
}

func TestSyncMemberFromMessageSearch_DoesNotHoldWriteLockDuringSearch(t *testing.T) {
	c, gdb := setupLevelConcurrentTestDB(t)

	guildID := snowflake.ID(79001)
	userID := snowflake.ID(79002)

	g := &models.Guild{ID: guildID, Name: "NonBlockingSyncGuild"}
	_ = gdb.Create(g).Error
	m := seedMember(t, gdb, guildID, userID, xppoint.XP(0))

	searchStarted := make(chan struct{})
	releaseSearch := make(chan struct{})

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/messages/search") {
			close(searchStarted)
			<-releaseSearch
			return jsonResponse(http.StatusOK, `{"total_results":10,"messages":[]}`), nil
		}
		return jsonResponse(http.StatusOK, `{}`), nil
	}))

	syncDone := make(chan *models.Member, 1)
	go func() {
		syncDone <- syncMemberFromMessageSearch(context.Background(), c, client, g, m, 0)
	}()

	<-searchStarted

	// While SearchGuildMessages is in flight, a member write must not be blocked by DB/write locks.
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- setMemberXP(gdb, guildID, userID, xppoint.XP(500))
	}()

	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("setMemberXP failed while search in flight: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseSearch)
		t.Fatal("DB write was blocked while SearchGuildMessages was in flight")
	}

	close(releaseSearch)
	res := <-syncDone
	// Max-merge must preserve the higher XP=500 written concurrently during search (10*15=150 < 500).
	if res.XP != 500 {
		t.Fatalf("expected max-merge to preserve XP=500, got %d", res.XP)
	}
}
