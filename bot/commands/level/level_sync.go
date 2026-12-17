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
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/builtin"
	"github.com/sabafly/gobot/internal/xppoint"
)

const (
	// initialXPPerMessage is a conservative XP-per-message estimate used when
	// initializing a member from historical Discord message search counts
	// (normal grants are 15-30 XP with a 3-minute cooldown).
	initialXPPerMessage     uint64 = 15
	memberSearchSyncTimeout        = 5 * time.Second
	discordSearchIndexing          = 110000
)

type memberSyncKey struct {
	guildID snowflake.ID
	userID  snowflake.ID
}

type memberSyncEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	memberSyncMu    sync.Mutex
	memberSyncLocks = make(map[memberSyncKey]*memberSyncEntry)
)

func lockMemberSync(guildID, userID snowflake.ID) func() {
	key := memberSyncKey{guildID: guildID, userID: userID}
	memberSyncMu.Lock()
	entry, ok := memberSyncLocks[key]
	if !ok {
		entry = &memberSyncEntry{}
		memberSyncLocks[key] = entry
	}
	entry.refs++
	memberSyncMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		memberSyncMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(memberSyncLocks, key)
		}
		memberSyncMu.Unlock()
	}
}

// syncMemberFromMessageSearch initializes an unsynced member's XP and MessageCount
// from Discord's Guild Message Search API. Existing values are never lowered (max merge).
// When maxID is non-zero, only messages before maxID are counted so the triggering
// message is not double-counted by subsequent addXp handling.
// Level-up notification messages are suppressed; only eligible level reward roles are granted.
// On API errors, role-grant failures, DB save failures, or while Discord is still indexing
// (HTTP 202), the original unmodified member is returned and SearchSyncedAt remains nil
// so a later event can retry cleanly.
func syncMemberFromMessageSearch(
	ctx context.Context,
	c *components.Components,
	client *bot.Client,
	g *models.Guild,
	m *models.Member,
	maxID snowflake.ID,
) *models.Member {
	if c == nil || c.GormDB() == nil || client == nil || client.Rest == nil || g == nil || m == nil {
		return m
	}
	if g.LevelingDisabled || m.SearchSyncedAt != nil {
		return m
	}

	unlock := lockMemberSync(g.ID, m.UserID)
	defer unlock()

	// Re-read the latest member row under the per-member lock to avoid duplicate API calls.
	var latest models.Member
	if err := c.GormDB().Where("guild_id = ? AND user_id = ?", g.ID, m.UserID).First(&latest).Error; err == nil {
		m = &latest
		if m.SearchSyncedAt != nil {
			return m
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, memberSearchSyncTimeout)
	defer cancel()

	res, err := client.Rest.SearchGuildMessages(reqCtx, g.ID, discord.GuildMessagesSearch{
		AuthorIDs:   []snowflake.ID{m.UserID},
		MaxID:       maxID,
		Limit:       1,
		IncludeNSFW: new(true),
	})
	if err != nil {
		slog.Warn("メッセージ検索によるメンバー初期化に失敗しました",
			slog.Any("err", err),
			slog.Any("guild_id", g.ID),
			slog.Any("user_id", m.UserID),
		)
		return m
	}
	if res == nil || res.DoingDeepHistoricalIndex || res.RetryAfter > 0 || res.Code == discordSearchIndexing {
		slog.Debug("ギルドのメッセージ検索インデックス構築中のため初期化をスキップしました",
			slog.Any("guild_id", g.ID),
			slog.Any("user_id", m.UserID),
		)
		return m
	}

	updated := *m
	msgCount := uint64(max(res.TotalResults, 0))
	estimatedXP := xppoint.XP(msgCount * initialXPPerMessage)

	before := builtin.NonNilOrDefault(updated.LastNotifiedLevel, updated.XP.Level())
	if estimatedXP > updated.XP {
		updated.XP = estimatedXP
	}
	if msgCount > updated.MessageCount {
		updated.MessageCount = msgCount
	}
	preTxAfter := updated.XP.Level()

	if before < preTxAfter && len(g.LevelRole) > 0 {
		var eligibleLevels []int
		for lvl := range g.LevelRole {
			if lvl > 0 && uint64(lvl) > before && uint64(lvl) <= preTxAfter {
				eligibleLevels = append(eligibleLevels, lvl)
			}
		}
		slices.Sort(eligibleLevels)
		for _, lvl := range eligibleLevels {
			if err := levelUp(g, uint64(lvl), client, g.ID, &updated); err != nil {
				slog.Warn("初期化時のレベルロール付与に失敗したため次回再試行します",
					slog.Any("err", err),
					slog.Any("guild_id", g.ID),
					slog.Any("user_id", updated.UserID),
					slog.Int("level", lvl),
				)
				return m
			}
		}
	}

	var persisted *models.Member
	unlockWrite := lockMembersForSQLite(c.GormDB(), g.ID, m.UserID)
	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		locked, err := loadLockedMember(tx, g.ID, m.UserID)
		if err != nil {
			return err
		}
		if locked.SearchSyncedAt != nil {
			persisted = locked
			return nil
		}
		if estimatedXP > locked.XP {
			locked.XP = estimatedXP
		}
		if msgCount > locked.MessageCount {
			locked.MessageCount = msgCount
		}
		notified := preTxAfter
		if locked.LastNotifiedLevel != nil && *locked.LastNotifiedLevel > notified {
			notified = *locked.LastNotifiedLevel
		}
		locked.LastNotifiedLevel = &notified
		now := time.Now()
		locked.SearchSyncedAt = &now
		if err := updateMemberLevelFields(tx, locked, "xp", "message_count", "last_notified_level", "search_synced_at"); err != nil {
			return err
		}
		persisted = locked
		return nil
	})
	unlockWrite()
	if txErr != nil {
		slog.Warn("メッセージ検索による初期化結果の保存に失敗しました",
			slog.Any("err", txErr),
			slog.Any("guild_id", g.ID),
			slog.Any("user_id", m.UserID),
		)
		return m
	}

	return persisted
}
