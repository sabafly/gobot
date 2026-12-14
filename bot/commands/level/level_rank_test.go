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
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/permissions"
	"github.com/sabafly/gobot/internal/xppoint"
)

func seedMember(t *testing.T, db *gorm.DB, guildID, userID snowflake.ID, xp xppoint.XP) *models.Member {
	t.Helper()
	if err := db.FirstOrCreate(&models.User{ID: userID}, models.User{ID: userID}).Error; err != nil {
		t.Fatalf("create user %d: %v", userID, err)
	}
	m := &models.Member{
		GuildID: guildID,
		UserID:  userID,
		XP:      xp,
	}
	if err := db.Create(m).Error; err != nil {
		t.Fatalf("create member %d: %v", userID, err)
	}
	return m
}

func TestMemberRankIndex_DistinctXPOrdering(t *testing.T) {
	_, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(30001)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "OrderGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	mLow := seedMember(t, gdb, guildID, snowflake.ID(40001), xppoint.XP(100))
	mHigh := seedMember(t, gdb, guildID, snowflake.ID(40002), xppoint.XP(900))
	mMid := seedMember(t, gdb, guildID, snowflake.ID(40003), xppoint.XP(450))
	mZero := seedMember(t, gdb, guildID, snowflake.ID(40004), xppoint.XP(0))

	cases := []struct {
		name   string
		member *models.Member
		want   int
	}{
		{name: "highest XP is rank 0", member: mHigh, want: 0},
		{name: "second XP is rank 1", member: mMid, want: 1},
		{name: "third XP is rank 2", member: mLow, want: 2},
		{name: "zero XP is rank 3", member: mZero, want: 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := memberRankIndex(gdb, guildID, tc.member)
			if err != nil {
				t.Fatalf("memberRankIndex failed: %v", err)
			}
			if got != tc.want {
				t.Fatalf("memberRankIndex(%d) = %d, want %d", tc.member.ID, got, tc.want)
			}
		})
	}
}

func TestMemberRankIndex_EqualXPTieBreakingMatchesLeaderboardOrder(t *testing.T) {
	_, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(30002)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TieGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	mTop := seedMember(t, gdb, guildID, snowflake.ID(41001), xppoint.XP(1000))
	mTie1 := seedMember(t, gdb, guildID, snowflake.ID(41002), xppoint.XP(500))
	mTie2 := seedMember(t, gdb, guildID, snowflake.ID(41003), xppoint.XP(500))
	mTie3 := seedMember(t, gdb, guildID, snowflake.ID(41004), xppoint.XP(500))
	mBottom := seedMember(t, gdb, guildID, snowflake.ID(41005), xppoint.XP(100))

	var ordered []models.Member
	if err := gdb.Where("guild_id = ?", guildID).Order("xp desc, id asc").Find(&ordered).Error; err != nil {
		t.Fatalf("query ordered members: %v", err)
	}

	expectedOrder := []*models.Member{mTop, mTie1, mTie2, mTie3, mBottom}
	if len(ordered) != len(expectedOrder) {
		t.Fatalf("expected %d ordered members, got %d", len(expectedOrder), len(ordered))
	}

	for wantIndex, wantMember := range expectedOrder {
		if ordered[wantIndex].ID != wantMember.ID {
			t.Fatalf("leaderboard position %d has member ID %d, want %d", wantIndex, ordered[wantIndex].ID, wantMember.ID)
		}
		gotIndex, err := memberRankIndex(gdb, guildID, wantMember)
		if err != nil {
			t.Fatalf("memberRankIndex for member %d failed: %v", wantMember.ID, err)
		}
		if gotIndex != wantIndex {
			t.Fatalf("memberRankIndex for member %d = %d, want %d", wantMember.ID, gotIndex, wantIndex)
		}
	}
}

func TestMemberRankIndex_MultiGuildIsolation(t *testing.T) {
	_, gdb := setupLevelTestDB(t)

	guildA := snowflake.ID(30003)
	guildB := snowflake.ID(30004)
	if err := gdb.Create(&models.Guild{ID: guildA, Name: "GuildA"}).Error; err != nil {
		t.Fatalf("create guildA: %v", err)
	}
	if err := gdb.Create(&models.Guild{ID: guildB, Name: "GuildB"}).Error; err != nil {
		t.Fatalf("create guildB: %v", err)
	}

	// Guild B has members with higher and equal XP and lower IDs.
	_ = seedMember(t, gdb, guildB, snowflake.ID(42001), xppoint.XP(99999))
	_ = seedMember(t, gdb, guildB, snowflake.ID(42002), xppoint.XP(500))

	mA1 := seedMember(t, gdb, guildA, snowflake.ID(42001), xppoint.XP(500))
	mA2 := seedMember(t, gdb, guildA, snowflake.ID(42003), xppoint.XP(200))

	if got, err := memberRankIndex(gdb, guildA, mA1); err != nil || got != 0 {
		t.Fatalf("guildA top member: got (%d, %v), want (0, nil)", got, err)
	}
	if got, err := memberRankIndex(gdb, guildA, mA2); err != nil || got != 1 {
		t.Fatalf("guildA second member: got (%d, %v), want (1, nil)", got, err)
	}
}

func TestTransferHandler_PostTransferRanks(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(30005)
	fromUserID := snowflake.ID(43001)
	midUserID := snowflake.ID(43002)
	toUserID := snowflake.ID(43003)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TransferGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	_ = seedMember(t, gdb, guildID, fromUserID, xppoint.XP(600))
	_ = seedMember(t, gdb, guildID, midUserID, xppoint.XP(400))
	_ = seedMember(t, gdb, guildID, toUserID, xppoint.XP(100))

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
	}))
	client.Caches.AddGuild(discord.CacheGuild{ID: guildID, Name: "TransferGuild"})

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
		t.Fatalf("marshal payload: %v", err)
	}
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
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

	if err := transferHandler(c, ev); err != nil {
		t.Fatalf("transferHandler failed: %v", err)
	}

	// After transfer: toUser has 700 XP (#1), midUser has 400 XP (#2), fromUser has 0 XP (#3).
	if len(gotEmbeds) != 3 {
		t.Fatalf("expected 3 embeds, got %d", len(gotEmbeds))
	}
	if got := gotEmbeds[0].Fields[0].Value; got != "**#3**" {
		t.Fatalf("fromUser rank embed = %q, want %q", got, "**#3**")
	}
	if got := gotEmbeds[1].Fields[0].Value; got != "**#1**" {
		t.Fatalf("toUser rank embed = %q, want %q", got, "**#1**")
	}

	var storedFrom, storedMid, storedTo models.Member
	if err := gdb.First(&storedFrom, "guild_id = ? AND user_id = ?", guildID, fromUserID).Error; err != nil {
		t.Fatalf("reload fromUser: %v", err)
	}
	if err := gdb.First(&storedMid, "guild_id = ? AND user_id = ?", guildID, midUserID).Error; err != nil {
		t.Fatalf("reload midUser: %v", err)
	}
	if err := gdb.First(&storedTo, "guild_id = ? AND user_id = ?", guildID, toUserID).Error; err != nil {
		t.Fatalf("reload toUser: %v", err)
	}

	if got, err := memberRankIndex(gdb, guildID, &storedTo); err != nil || got != 0 {
		t.Fatalf("post-transfer toUser rank: got (%d, %v), want (0, nil)", got, err)
	}
	if got, err := memberRankIndex(gdb, guildID, &storedMid); err != nil || got != 1 {
		t.Fatalf("post-transfer midUser rank: got (%d, %v), want (1, nil)", got, err)
	}
	if got, err := memberRankIndex(gdb, guildID, &storedFrom); err != nil || got != 2 {
		t.Fatalf("post-transfer fromUser rank: got (%d, %v), want (2, nil)", got, err)
	}
}

func TestMemberRankIndex_SingleScalarRowAndZeroJSONUnmarshals(t *testing.T) {
	_, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(30006)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "RegressionGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	var target *models.Member
	for i := range 25 {
		m := seedMember(t, gdb, guildID, snowflake.ID(44000+i), xppoint.XP(i*100))
		if i == 10 {
			target = m
		}
	}

	// Corrupt JSON columns for all rows in SQLite. Any code path that hydrates models.Member
	// (such as Find(&members)) will attempt to JSON-unmarshal Permission/LastMessageHashes and fail,
	// whereas a scalar SQL COUNT(*) query performs 0 JSON unmarshals.
	if err := gdb.Exec("UPDATE members SET permission = '{invalid-json', last_message_hashes = '[invalid-json' WHERE guild_id = ?", guildID).Error; err != nil {
		t.Fatalf("corrupt json columns: %v", err)
	}

	var fullLoad []models.Member
	if err := gdb.Where("guild_id = ?", guildID).Order("xp desc").Find(&fullLoad).Error; err == nil {
		t.Fatal("expected Find(&members) to fail on invalid JSON columns, proving it unmarshals member JSON")
	}

	var (
		queryCount   int
		rowsAffected int64
		executedSQL  string
		destType     string
	)
	if err := gdb.Callback().Query().After("gorm:query").Register("test:count_rank_query", func(tx *gorm.DB) {
		queryCount++
		rowsAffected = tx.Statement.RowsAffected
		executedSQL = tx.Statement.SQL.String()
		destType = fmt.Sprintf("%T", tx.Statement.Dest)
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}

	got, err := memberRankIndex(gdb, guildID, target)
	if err != nil {
		t.Fatalf("memberRankIndex failed (unexpected JSON unmarshal or query error): %v", err)
	}
	if got != 14 {
		t.Fatalf("memberRankIndex = %d, want 14", got)
	}
	if queryCount != 1 {
		t.Fatalf("expected 1 SQL query, got %d", queryCount)
	}
	if rowsAffected != 1 {
		t.Fatalf("expected 1 scalar row transferred, got %d", rowsAffected)
	}
	if !strings.Contains(strings.ToLower(executedSQL), "count(") {
		t.Fatalf("expected SQL COUNT query, got %q", executedSQL)
	}
	if destType != "*int64" {
		t.Fatalf("expected scalar *int64 destination, got %s", destType)
	}
}

func BenchmarkMemberRank(b *testing.B) {
	const memberCount = 5000

	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		b.Fatalf("open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Member{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			b.Fatalf("create table for %T: %v", model, err)
		}
	}

	guildID := snowflake.ID(50001)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "BenchGuild"}).Error; err != nil {
		b.Fatalf("create guild: %v", err)
	}

	hashes := make([]string, 10)
	for i := range hashes {
		hashes[i] = fmt.Sprintf("%040x", i+1)
	}
	var perm permissions.Permission
	perm.Set("level.rank", true)
	perm.Set("level.leaderboard", true)
	perm.Set("level.transfer", false)

	users := make([]models.User, memberCount)
	members := make([]models.Member, memberCount)
	for i := range memberCount {
		uid := snowflake.ID(60000 + i)
		users[i] = models.User{ID: uid}
		members[i] = models.Member{
			GuildID:           guildID,
			UserID:            uid,
			Permission:        perm,
			XP:                xppoint.XP((i * 37) % 10000),
			LastMessageHashes: hashes,
		}
	}
	if err := gdb.CreateInBatches(users, 500).Error; err != nil {
		b.Fatalf("seed users: %v", err)
	}
	if err := gdb.CreateInBatches(members, 500).Error; err != nil {
		b.Fatalf("seed members: %v", err)
	}

	target := &members[memberCount/2]

	b.Run("Before_FindAllMembers", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			var all []models.Member
			if err := gdb.Where("guild_id = ?", guildID).Order("xp desc").Find(&all).Error; err != nil {
				b.Fatalf("Find failed: %v", err)
			}
			ids := make([]int, len(all))
			for i, mem := range all {
				ids[i] = mem.ID
			}
			if idx := slices.Index(ids, target.ID); idx < 0 {
				b.Fatalf("member %d not found", target.ID)
			}
		}
		b.ReportMetric(float64(memberCount), "rows/op")
		b.ReportMetric(float64(memberCount*2), "json_unmarshals/op")
	})

	b.Run("After_SQLCount", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			idx, err := memberRankIndex(gdb, guildID, target)
			if err != nil {
				b.Fatalf("memberRankIndex failed: %v", err)
			}
			if idx < 0 {
				b.Fatalf("invalid rank index: %d", idx)
			}
		}
		b.ReportMetric(1, "rows/op")
		b.ReportMetric(0, "json_unmarshals/op")
	})
}
