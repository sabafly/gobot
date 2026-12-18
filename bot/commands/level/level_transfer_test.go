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
	"net/http"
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
	"gorm.io/driver/mysql"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/xppoint"
)

func setupConcurrentLevelTestDB(t *testing.T) (*components.Components, *gorm.DB) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "level_transfer.db") + "?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Member{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return c, gdb
}

func newConcurrentMockRestClient(t *testing.T, rt http.RoundTripper) *bot.Client {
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

func makeLevelTransferEvent(
	t *testing.T,
	client *bot.Client,
	guildID, invokerID snowflake.ID,
	invokerPerms discord.Permissions,
	fromID, toID snowflake.ID,
	fromName, toName string,
	onRespond func(discord.MessageCreate),
) *events.ApplicationCommandInteractionCreate {
	t.Helper()
	resolvedUsers := map[string]any{
		fromID.String(): map[string]any{"id": fromID.String(), "username": fromName},
		toID.String():   map[string]any{"id": toID.String(), "username": toName},
	}
	resolvedMembers := map[string]any{
		fromID.String(): map[string]any{"roles": []string{}},
		toID.String():   map[string]any{"roles": []string{}},
	}
	payload, err := json.Marshal(map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "transfer-token",
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": invokerID.String(), "username": "moderator"},
			"permissions": strconv.FormatInt(int64(invokerPerms), 10),
			"roles":       []string{},
		},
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
							"name":  "from",
							"type":  discord.ApplicationCommandOptionTypeUser,
							"value": fromID.String(),
						},
						{
							"name":  "to",
							"type":  discord.ApplicationCommandOptionTypeUser,
							"value": toID.String(),
						},
					},
				},
			},
			"resolved": map[string]any{
				"users":   resolvedUsers,
				"members": resolvedMembers,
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
	return &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			if msg, ok := data.(discord.MessageCreate); ok && onRespond != nil {
				onRespond(msg)
			}
			return nil
		},
	}
}

func TestTransferHandler_ConcurrentSameSourceConservesXP(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupConcurrentLevelTestDB(t)

	guildID := snowflake.ID(60001)
	modID := snowflake.ID(61000)
	userAID := snowflake.ID(61001)
	userBID := snowflake.ID(61002)
	userCID := snowflake.ID(61003)
	level1RoleID := snowflake.ID(62001)
	const initialXP = xppoint.XP(1000)

	g := &models.Guild{
		ID:             guildID,
		Name:           "ConcurrentTransferGuild",
		LevelUpMessage: "{user} leveled up to {after_level}!",
		LevelRole:      map[int]snowflake.ID{1: level1RoleID},
	}
	if err := gdb.Create(g).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	_ = seedMember(t, gdb, guildID, modID, xppoint.XP(0))
	_ = seedMember(t, gdb, guildID, userAID, initialXP)
	_ = seedMember(t, gdb, guildID, userBID, xppoint.XP(0))
	_ = seedMember(t, gdb, guildID, userCID, xppoint.XP(0))

	var roleGrants atomic.Int32
	var levelUpMessages atomic.Int32
	client := newConcurrentMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/roles/"):
			roleGrants.Add(1)
			return jsonResponse(http.StatusNoContent, ""), nil
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/messages"):
			levelUpMessages.Add(1)
			return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
		default:
			return jsonResponse(http.StatusOK, `{}`), nil
		}
	}))
	client.Caches.AddGuild(discord.CacheGuild{ID: guildID, Name: g.Name})

	modPerms := discord.PermissionManageGuild.Add(discord.PermissionModerateMembers)
	var respMu sync.Mutex
	var responses []discord.MessageCreate
	recordResp := func(msg discord.MessageCreate) {
		respMu.Lock()
		defer respMu.Unlock()
		responses = append(responses, msg)
	}

	ev1 := makeLevelTransferEvent(t, client, guildID, modID, modPerms, userAID, userBID, "userA", "userB", recordResp)
	ev2 := makeLevelTransferEvent(t, client, guildID, modID, modPerms, userAID, userCID, "userA", "userC", recordResp)

	handler := Command(c).CommandHandler()
	start := make(chan struct{})
	var errs [2]error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		errs[0] = handler(ev1)
	}()
	go func() {
		defer wg.Done()
		<-start
		errs[1] = handler(ev2)
	}()
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("transfer goroutine %d returned error: %v", i, err)
		}
	}

	var mA, mB, mC models.Member
	if err := gdb.Where("guild_id = ? AND user_id = ?", guildID, userAID).First(&mA).Error; err != nil {
		t.Fatalf("reload userA: %v", err)
	}
	if err := gdb.Where("guild_id = ? AND user_id = ?", guildID, userBID).First(&mB).Error; err != nil {
		t.Fatalf("reload userB: %v", err)
	}
	if err := gdb.Where("guild_id = ? AND user_id = ?", guildID, userCID).First(&mC).Error; err != nil {
		t.Fatalf("reload userC: %v", err)
	}

	if mA.XP != 0 {
		t.Fatalf("expected userA.XP == 0, got %d", mA.XP)
	}
	if totalXP := mA.XP + mB.XP + mC.XP; totalXP != initialXP {
		t.Fatalf("XP conservation violated: userA=%d, userB=%d, userC=%d (total=%d, want=%d)",
			mA.XP, mB.XP, mC.XP, totalXP, initialXP)
	}
	gotExpectedSplit := (mB.XP == initialXP && mC.XP == 0) || (mB.XP == 0 && mC.XP == initialXP)
	if !gotExpectedSplit {
		t.Fatalf("expected exactly one recipient to receive %d XP, got userB=%d, userC=%d", initialXP, mB.XP, mC.XP)
	}
	if got := roleGrants.Load(); got != 1 {
		t.Fatalf("expected exactly 1 level reward role grant, got %d", got)
	}
	if got := levelUpMessages.Load(); got != 1 {
		t.Fatalf("expected exactly 1 level-up notification message, got %d", got)
	}
	if len(responses) != 2 {
		t.Fatalf("expected 2 interaction responses, got %d", len(responses))
	}
	for i, msg := range responses {
		if len(msg.Embeds) != 3 {
			t.Fatalf("response %d: expected 3 embeds (success), got %d: %+v", i, len(msg.Embeds), msg.Embeds)
		}
	}
}

func TestTransferHandler_ConcurrentOppositeTransfersNoDeadlock(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupConcurrentLevelTestDB(t)

	guildID := snowflake.ID(60002)
	modID := snowflake.ID(62000)
	userAID := snowflake.ID(62001)
	userBID := snowflake.ID(62002)
	const totalInitialXP = xppoint.XP(1000)

	g := &models.Guild{
		ID:             guildID,
		Name:           "OppositeTransferGuild",
		LevelUpMessage: "{user} leveled up to {after_level}!",
	}
	if err := gdb.Create(g).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	_ = seedMember(t, gdb, guildID, modID, xppoint.XP(0))
	_ = seedMember(t, gdb, guildID, userAID, xppoint.XP(600))
	_ = seedMember(t, gdb, guildID, userBID, xppoint.XP(400))

	client := newConcurrentMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	client.Caches.AddGuild(discord.CacheGuild{ID: guildID, Name: g.Name})

	modPerms := discord.PermissionManageGuild.Add(discord.PermissionModerateMembers)
	handler := Command(c).CommandHandler()

	const rounds = 10
	done := make(chan error, 1)
	go func() {
		for round := range rounds {
			evAB := makeLevelTransferEvent(t, client, guildID, modID, modPerms, userAID, userBID, "userA", "userB", nil)
			evBA := makeLevelTransferEvent(t, client, guildID, modID, modPerms, userBID, userAID, "userB", "userA", nil)

			start := make(chan struct{})
			var errs [2]error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				errs[0] = handler(evAB)
			}()
			go func() {
				defer wg.Done()
				<-start
				errs[1] = handler(evBA)
			}()
			close(start)
			wg.Wait()

			if errs[0] != nil {
				done <- errs[0]
				return
			}
			if errs[1] != nil {
				done <- errs[1]
				return
			}
			_ = round
		}
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("opposite transfer failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock detected during concurrent opposite transfers (A -> B and B -> A)")
	}

	var mA, mB models.Member
	if err := gdb.Where("guild_id = ? AND user_id = ?", guildID, userAID).First(&mA).Error; err != nil {
		t.Fatalf("reload userA: %v", err)
	}
	if err := gdb.Where("guild_id = ? AND user_id = ?", guildID, userBID).First(&mB).Error; err != nil {
		t.Fatalf("reload userB: %v", err)
	}
	if mA.XP+mB.XP != totalInitialXP {
		t.Fatalf("XP conservation violated after opposite transfers: userA=%d, userB=%d (total=%d, want=%d)",
			mA.XP, mB.XP, mA.XP+mB.XP, totalInitialXP)
	}
}

func TestTransferHandler_ZeroXPSkipsAddXp(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupConcurrentLevelTestDB(t)

	guildID := snowflake.ID(60003)
	modID := snowflake.ID(63000)
	fromID := snowflake.ID(63001)
	toID := snowflake.ID(63002)

	g := &models.Guild{
		ID:             guildID,
		Name:           "ZeroXPGuild",
		LevelUpMessage: "{user} leveled up to {after_level}!",
		LevelRole:      map[int]snowflake.ID{1: snowflake.ID(63999)},
	}
	if err := gdb.Create(g).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	_ = seedMember(t, gdb, guildID, modID, xppoint.XP(0))
	_ = seedMember(t, gdb, guildID, fromID, xppoint.XP(0))
	_ = seedMember(t, gdb, guildID, toID, xppoint.XP(500))

	var restCalls atomic.Int32
	client := newConcurrentMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		restCalls.Add(1)
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	client.Caches.AddGuild(discord.CacheGuild{ID: guildID, Name: g.Name})

	var gotEmbeds []discord.Embed
	modPerms := discord.PermissionManageGuild.Add(discord.PermissionModerateMembers)
	ev := makeLevelTransferEvent(t, client, guildID, modID, modPerms, fromID, toID, "fromUser", "toUser", func(msg discord.MessageCreate) {
		gotEmbeds = msg.Embeds
	})

	if err := transferHandler(c, ev); err != nil {
		t.Fatalf("transferHandler failed: %v", err)
	}

	if restCalls.Load() != 0 {
		t.Fatalf("expected no REST calls when transferring 0 XP, got %d", restCalls.Load())
	}
	if len(gotEmbeds) != 3 {
		t.Fatalf("expected 3 embeds, got %d", len(gotEmbeds))
	}
	if !strings.Contains(gotEmbeds[2].Title, "`0`xp") {
		t.Fatalf("expected summary embed title to contain `0`xp, got %q", gotEmbeds[2].Title)
	}

	var toMember models.Member
	if err := gdb.Where("guild_id = ? AND user_id = ?", guildID, toID).First(&toMember).Error; err != nil {
		t.Fatalf("reload toMember: %v", err)
	}
	if toMember.XP != xppoint.XP(500) {
		t.Fatalf("expected toMember.XP == 500, got %d", toMember.XP)
	}
	if toMember.MessageCount != 0 {
		t.Fatalf("expected toMember.MessageCount == 0 when addXp is skipped, got %d", toMember.MessageCount)
	}
}

type noopDryRunConnPool struct{}

func (noopDryRunConnPool) PrepareContext(context.Context, string) (*sql.Stmt, error) { return nil, nil }
func (noopDryRunConnPool) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, nil
}
func (noopDryRunConnPool) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, nil
}
func (noopDryRunConnPool) QueryRowContext(context.Context, string, ...any) *sql.Row { return nil }

func TestLockForUpdate_MySQLDryRun(t *testing.T) {
	gdb, err := gorm.Open(mysql.New(mysql.Config{
		Conn:                      noopDryRunConnPool{},
		SkipInitializeWithVersion: true,
	}), &gorm.Config{DryRun: true})
	if err != nil {
		t.Fatalf("failed to open dry-run mysql gorm DB: %v", err)
	}

	var m models.Member
	stmt := lockForUpdate(gdb).Where("guild_id = ? AND user_id = ?", snowflake.ID(1), snowflake.ID(2)).First(&m).Statement
	sqlStr := stmt.SQL.String()
	if !strings.Contains(sqlStr, "FOR UPDATE") {
		t.Fatalf("expected FOR UPDATE clause on mysql dialector, got SQL: %s", sqlStr)
	}
}
