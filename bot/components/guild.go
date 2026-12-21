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

package components

import (
	"context"
	"errors"
	"log/slog"

	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/permissions"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (c *Components) OnGuildReady() func(event *events.GuildReady) {
	return func(event *events.GuildReady) {
		c.handleGuildReadyOrJoin("ギルド準備完了", event.Client(), event.GuildID, event.Guild)
	}
}

func (c *Components) OnGuildJoin() func(event *events.GuildJoin) {
	return func(event *events.GuildJoin) {
		c.handleGuildReadyOrJoin("ギルド参加", event.Client(), event.GuildID, event.Guild)
	}
}

func (c *Components) handleGuildReadyOrJoin(eventName string, client *bot.Client, guildID snowflake.ID, guild discord.CacheGuild) {
	slog.Info(eventName, "id", guild.ID, "member_count", guild.MemberCount, "name", guild.Name)
	if guildID == 0 {
		guildID = guild.ID
	}

	u, ok := c.resolveGuildOwner(eventName, client, guildID, guild.OwnerID)
	if !ok {
		return
	}

	if _, err := c.GuildCreate(c.Ctx(), u.ID, &guild.Guild); err != nil {
		slog.Error("ギルドの作成に失敗", "err", err)
		return
	}

	if slog.Default().Enabled(c.Ctx(), slog.LevelDebug) {
		var ownedGuilds []models.Guild
		c.GormDB().Where("owner_id = ?", u.ID).Find(&ownedGuilds)

		// For joined guilds, need a join query via Members
		var joinedMembers []models.Member
		c.GormDB().Preload("Guild").Where("user_id = ?", u.ID).Find(&joinedMembers)
		var joinedGuilds []models.Guild
		for _, m := range joinedMembers {
			joinedGuilds = append(joinedGuilds, m.Guild)
		}

		slog.Debug("ギルドオーナー情報", "id", u.ID, "name", u.Name, "own_guilds", ownedGuilds, "guilds", joinedGuilds)
	}
}

func (c *Components) resolveGuildOwner(eventName string, client *bot.Client, guildID, ownerID snowflake.ID) (*models.User, bool) {
	if client != nil && client.Caches != nil {
		if member, ok := client.Caches.Member(guildID, ownerID); ok {
			u, err := c.UserCreate(c.Ctx(), member.User)
			if err != nil {
				slog.Error(eventName+" オーナーの初期化に失敗", "err", err)
				return nil, false
			}
			return u, true
		}
	}

	var existing models.User
	err := c.GormDB().Where("id = ?", ownerID).First(&existing).Error
	if err == nil {
		return &existing, true
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		slog.Error(eventName+" オーナーの取得に失敗", "err", err)
		return nil, false
	}

	if client == nil || client.Rest == nil {
		slog.Error(eventName+" オーナーの取得に失敗", "err", errors.New("discord rest client is not initialized"))
		return nil, false
	}

	member, err := client.Rest.GetMember(guildID, ownerID)
	if err != nil {
		slog.Error(eventName+" オーナーの取得に失敗", "err", err)
		return nil, false
	}
	if member == nil {
		slog.Error(eventName+" オーナーの取得に失敗", "err", errors.New("guild owner member response is nil"))
		return nil, false
	}

	if client.Caches != nil {
		if member.GuildID == 0 {
			member.GuildID = guildID
		}
		client.Caches.AddMember(*member)
	}

	u, err := c.UserCreate(c.Ctx(), member.User)
	if err != nil {
		slog.Error(eventName+" オーナーの初期化に失敗", "err", err)
		return nil, false
	}
	return u, true
}

func (c *Components) OnGuildLeave() func(event *events.GuildLeave) {
	return func(event *events.GuildLeave) {
		slog.Info("ギルド脱退", "id", event.Guild.ID, "name", event.Guild.Name)

		// Use transaction for deletion
		if err := c.GormDB().Transaction(func(tx *gorm.DB) error {
			// Explicitly delete guild-scoped word suffixes rather than nullifying guild_id.
			if tx.Migrator().HasTable(&models.WordSuffix{}) {
				if err := tx.Where("guild_id = ?", event.Guild.ID).Delete(&models.WordSuffix{}).Error; err != nil {
					slog.Error("ギルド脱退 ワードサフィックス削除に失敗", "err", err)
					return err
				}
			}
			if _, err := database.DeleteGuildsWithDependentsTx(tx, []snowflake.ID{event.Guild.ID}); err != nil {
				slog.Error("ギルド脱退 ギルド削除に失敗", "err", err)
				return err
			}
			return nil
		}); err != nil {
			slog.Error("ギルド脱退 データベースからの削除に失敗", "err", err)
			return
		}
		c.EvictGuildLocaleOverride(event.Guild.ID)
		c.EvictMessagePinPresenceByGuild(event.Guild.ID)
	}
}

func (c *Components) GuildCreate(ctx context.Context, ownerID snowflake.ID, g *discord.Guild) (*models.Guild, error) {
	var guild models.Guild
	err := c.GormDB().Where("id = ?", g.ID).First(&guild).Error
	if err == nil {
		return &guild, nil
	}
	if err != gorm.ErrRecordNotFound {
		return nil, err
	}

	slog.Debug("新規ギルド作成", "gid", g.ID)
	guild = models.Guild{
		ID:          g.ID,
		Name:        g.Name,
		OwnerID:     &ownerID,
		Permissions: make(map[snowflake.ID]permissions.Permission),
	}
	if err := c.GormDB().Create(&guild).Error; err != nil {
		return nil, err
	}
	return &guild, nil
}

func (c *Components) GuildCreateID(ctx context.Context, gid snowflake.ID) (*models.Guild, error) {
	var guild models.Guild
	if err := c.GormDB().Where("id = ?", gid).First(&guild).Error; err != nil {
		return nil, err
	}
	return &guild, nil
}

func (c *Components) GuildRequest(client *bot.Client, gid snowflake.ID) (*discord.Guild, error) {
	if g, ok := client.Caches.Guild(gid); ok {
		return &g.Guild, nil
	}
	g, err := client.Rest.GetGuild(gid, true)
	if err != nil {
		return nil, err
	}
	return &g.Guild, nil
}

func (c *Components) InitializeGuild(ctx context.Context, guild discord.Guild) error {
	g := models.Guild{
		ID:          guild.ID,
		OwnerID:     &guild.OwnerID,
		Permissions: make(map[snowflake.ID]permissions.Permission),
	}
	if err := c.GormDB().Where(models.Guild{
		ID:      guild.ID,
		OwnerID: &guild.OwnerID,
	}).FirstOrCreate(&g).Error; err != nil {
		return err
	}
	return nil
}

func (c *Components) OnGuildUpdate() func(event *events.GuildUpdate) {
	return func(event *events.GuildUpdate) {
		slog.Info("ギルド更新", "id", event.Guild.ID, "name", event.Guild.Name)
		if err := c.GormDB().Model(&models.Guild{}).Where("id = ?", event.Guild.ID).Update("name", event.Guild.Name).Error; err != nil {
			slog.Error("ギルドの名称更新に失敗", "err", err, "guild_id", event.Guild.ID)
		}
	}
}

// GuildLocaleOverride returns the explicit gobot locale override stored for guildID, or "".
func (c *Components) GuildLocaleOverride(ctx context.Context, guildID snowflake.ID) discord.Locale {
	if c == nil || c.gormDb == nil || c.gormDb.DB == nil || guildID == 0 {
		return ""
	}
	c.guildLocaleCacheMu.RLock()
	if c.guildLocaleCache != nil {
		if cached, ok := c.guildLocaleCache[guildID]; ok {
			c.guildLocaleCacheMu.RUnlock()
			return cached
		}
	}
	c.guildLocaleCacheMu.RUnlock()

	loc, err := database.LookupGuildLocaleOverride(ctx, c.gormDb.DB, guildID)
	if err != nil {
		return ""
	}
	c.guildLocaleCacheMu.Lock()
	if c.guildLocaleCache == nil {
		c.guildLocaleCache = make(map[snowflake.ID]discord.Locale)
	}
	c.guildLocaleCache[guildID] = loc
	c.guildLocaleCacheMu.Unlock()
	return loc
}

// SetGuildLocaleOverride sets or clears (when locale is empty) the explicit gobot locale override for guildID.
func (c *Components) SetGuildLocaleOverride(ctx context.Context, guildID snowflake.ID, locale discord.Locale) error {
	if c == nil || c.gormDb == nil || c.gormDb.DB == nil {
		return errors.New("database is not initialized")
	}
	if guildID == 0 {
		return errors.New("guild id is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if locale == discord.LocaleUnknown {
		locale = ""
	}
	db := c.gormDb.DB.WithContext(ctx)
	row := models.Guild{
		ID:             guildID,
		LocaleOverride: locale,
	}
	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"locale_override"}),
	}).Create(&row).Error; err != nil {
		return err
	}
	c.guildLocaleCacheMu.Lock()
	if c.guildLocaleCache == nil {
		c.guildLocaleCache = make(map[snowflake.ID]discord.Locale)
	}
	c.guildLocaleCache[guildID] = locale
	c.guildLocaleCacheMu.Unlock()
	return nil
}

// EvictGuildLocaleOverride removes cached locale overrides for the given guild IDs.
func (c *Components) EvictGuildLocaleOverride(guildIDs ...snowflake.ID) {
	if c == nil || len(guildIDs) == 0 {
		return
	}
	c.guildLocaleCacheMu.Lock()
	if c.guildLocaleCache != nil {
		for _, id := range guildIDs {
			delete(c.guildLocaleCache, id)
		}
	}
	c.guildLocaleCacheMu.Unlock()
}

// ResolveGuildLocale returns the effective locale for guildID:
// DB override -> cached Discord PreferredLocale -> fallback -> i18n.DefaultLocale().
func (c *Components) ResolveGuildLocale(ctx context.Context, client *bot.Client, guildID snowflake.ID, fallback discord.Locale) discord.Locale {
	return c.ResolveGuildLocaleWithInteraction(ctx, client, guildID, nil, fallback)
}

// ResolveGuildLocaleLazy returns the effective locale for guildID without requiring
// the caller to pre-load models.Guild:
// DB override (cached) -> cached Discord PreferredLocale -> DB guilds.locale (queried lazily on miss) -> i18n.DefaultLocale().
func (c *Components) ResolveGuildLocaleLazy(ctx context.Context, client *bot.Client, guildID snowflake.ID) discord.Locale {
	if ov := c.GuildLocaleOverride(ctx, guildID); ov != "" && ov != discord.LocaleUnknown {
		return ov
	}
	if client != nil && client.Caches != nil && guildID != 0 {
		if g, ok := client.Caches.Guild(guildID); ok && g.PreferredLocale != "" && g.PreferredLocale != discord.LocaleUnknown.Code() {
			return discord.Locale(g.PreferredLocale)
		}
	}
	if c != nil && c.gormDb != nil && c.gormDb.DB != nil && guildID != 0 {
		if loc, err := database.LookupGuildLocale(ctx, c.gormDb.DB, guildID); err == nil && loc != "" && loc != discord.LocaleUnknown {
			return loc
		}
	}
	return i18n.DefaultLocale()
}

// ResolveGuildLocaleWithInteraction returns the effective locale for guildID:
// DB override -> cached Discord PreferredLocale -> interactionGuildLocale -> fallback -> i18n.DefaultLocale().
func (c *Components) ResolveGuildLocaleWithInteraction(
	ctx context.Context,
	client *bot.Client,
	guildID snowflake.ID,
	interactionGuildLocale *discord.Locale,
	fallback discord.Locale,
) discord.Locale {
	if ov := c.GuildLocaleOverride(ctx, guildID); ov != "" && ov != discord.LocaleUnknown {
		return ov
	}
	if client != nil && client.Caches != nil && guildID != 0 {
		if g, ok := client.Caches.Guild(guildID); ok && g.PreferredLocale != "" && g.PreferredLocale != discord.LocaleUnknown.Code() {
			return discord.Locale(g.PreferredLocale)
		}
	}
	if interactionGuildLocale != nil && *interactionGuildLocale != "" && *interactionGuildLocale != discord.LocaleUnknown {
		return *interactionGuildLocale
	}
	if fallback != "" && fallback != discord.LocaleUnknown {
		return fallback
	}
	return i18n.DefaultLocale()
}
