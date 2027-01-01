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
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/builtin"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/embeds"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/smap"
	"github.com/sabafly/gobot/internal/xppoint"
)

func requiredPointHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	mem, err := c.MemberCreate(c.Ctx(), event.User(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	levelNum := uint64(0)
	if l, ok := event.SlashCommandInteractionData().OptInt("level"); ok {
		levelNum = uint64(l)
	} else {
		levelNum = mem.XP.Level() + 1
	}
	embed := discord.NewEmbed().
		WithTitle(i18n.TranslateText(event.Locale(), "components.level.required-point.embed.title", map[string]any{"level": levelNum})).
		WithDescriptionf("# `%d`xp\n%s\n%s",
			xppoint.TotalPoint(levelNum),
			i18n.TranslateText(event.Locale(), "components.level.required-point.embed.description", map[string]any{"user": event.Member().EffectiveName(), "xp": mem.XP}),
			i18n.TranslateText(event.Locale(), "components.level.required-point.embed.description.diff", map[string]any{"xp": builtin.Or(xppoint.TotalPoint(levelNum) > uint64(mem.XP), xppoint.TotalPoint(levelNum)-uint64(mem.XP), 0)}),
		)

	if err := event.CreateMessage(discordutil.NewMessageBuilder().SetEmbeds(embeds.SetEmbedProperties(embed)).BuildCreate()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func memberRankIndex(db *gorm.DB, guildID snowflake.ID, member *models.Member) (int, error) {
	var count int64
	if err := db.Model(&models.Member{}).
		Where("guild_id = ? AND (xp > ? OR (xp = ? AND id < ?))", guildID, member.XP, member.XP, member.ID).
		Count(&count).Error; err != nil {
		return 0, err
	}
	return int(count), nil
}

func rankHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	target, ok := event.SlashCommandInteractionData().OptMember("target")
	if !ok {
		target = *event.Member()
	}
	if target.User.Bot || target.User.System {
		return errors.NewError(errors.ErrorMessage("errors.invalid.bot.target", event))
	}
	m, err := c.MemberCreate(c.Ctx(), target.User, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	useDefer := !g.LevelingDisabled && m.SearchSyncedAt == nil && event.Client() != nil && event.Client().Rest != nil
	if useDefer {
		if err := event.DeferCreateMessage(false); err != nil {
			return errors.NewError(err)
		}
		m = syncMemberFromMessageSearch(c.Ctx(), c, event.Client(), g, m, 0)
	}
	gl, err := c.GuildRequest(event.Client(), g.ID)
	if err != nil {
		if useDefer {
			slog.Error("ランク表示時のギルド情報取得に失敗しました", slog.Any("err", err), slog.Any("guild_id", g.ID))
			_, _ = event.Client().Rest.UpdateInteractionResponse(
				event.ApplicationID(),
				event.Token(),
				discordutil.NewMessageBuilder().SetContent(i18n.TranslateText(event.Locale(), "errors.generic.message")).BuildUpdate(),
			)
			return nil
		}
		return errors.NewError(err)
	}

	index, err := memberRankIndex(c.GormDB(), g.ID, m)
	if err != nil {
		if useDefer {
			slog.Error("ランク表示時のメンバー一覧取得に失敗しました", slog.Any("err", err), slog.Any("guild_id", g.ID))
			_, _ = event.Client().Rest.UpdateInteractionResponse(
				event.ApplicationID(),
				event.Token(),
				discordutil.NewMessageBuilder().SetContent(i18n.TranslateText(event.Locale(), "errors.generic.message")).BuildUpdate(),
			)
			return nil
		}
		return errors.NewError(err)
	}

	embed := levelMessage(g, gl, m, index, target.Member, event)

	if useDefer {
		if _, err := event.Client().Rest.UpdateInteractionResponse(
			event.ApplicationID(),
			event.Token(),
			discordutil.NewMessageBuilder().SetEmbeds(embeds.SetEmbedProperties(embed)).BuildUpdate(),
		); err != nil {
			return errors.NewError(err)
		}
		return nil
	}

	if err := event.CreateMessage(discordutil.NewMessageBuilder().SetEmbeds(embeds.SetEmbedProperties(embed)).BuildCreate()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func leaderboardHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	const pageCount = 25
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	gl, err := c.GuildRequest(event.Client(), g.ID)
	if err != nil {
		return errors.NewError(err)
	}
	page := max(event.SlashCommandInteractionData().Int("page"), 1)

	var count int64
	if err := c.GormDB().Model(&models.Member{}).Where("guild_id = ?", g.ID).Count(&count).Error; err != nil {
		return errors.NewError(err)
	}

	if int64(page) > (count+pageCount-1)/pageCount {
		return errors.NewError(errors.ErrorMessage("errors.invalid.page", event))
	}

	var members []models.Member
	if err := c.GormDB().Where("guild_id = ?", g.ID).Order("xp desc, id asc").Offset((page - 1) * pageCount).Limit(pageCount).Find(&members).Error; err != nil {
		return errors.NewError(err)
	}

	var leaderboard strings.Builder
	for i, m := range members {
		fmt.Fprintf(&leaderboard, "**#%d | %s XP: `%d` Level: `%d`**\n",
			i+1+((page-1)*pageCount),
			discord.UserMention(m.UserID),
			m.XP, m.XP.Level())
	}

	embed := discord.NewEmbed().
		WithAuthor(
			g.Name,
			"",
			builtin.NonNil(gl.IconURL()),
		).
		WithTitlef("🏆%s(%d/%d)",
			i18n.TranslateText(event.Locale(), "components.level.leaderboard.title", nil),
			page,
			(count+pageCount-1)/pageCount,
		).
		WithDescription(leaderboard.String())

	if err := event.CreateMessage(discordutil.NewMessageBuilder().SetEmbeds(embeds.SetEmbedProperties(embed)).BuildCreate()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func transferHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	gl, err := c.GuildRequest(event.Client(), g.ID)
	if err != nil {
		return errors.NewError(err)
	}

	to := event.SlashCommandInteractionData().Member("to")
	from, ok := event.SlashCommandInteractionData().OptMember("from")
	if !ok {
		from = *event.Member()
	}
	if from.User.Bot || from.User.System || to.User.Bot || to.User.System {
		return errors.NewError(errors.ErrorMessage("errors.invalid.bot.target", event))
	}
	if to.User.ID == from.User.ID {
		return errors.NewError(errors.ErrorMessage("errors.invalid.self.target", event))
	}

	firstID, secondID := from.User.ID, to.User.ID
	if secondID < firstID {
		firstID, secondID = secondID, firstID
	}
	unlockFirst := lockMemberSync(g.ID, firstID)
	unlockSecond := lockMemberSync(g.ID, secondID)

	if _, err := c.MemberCreate(c.Ctx(), from.User, g.ID); err != nil {
		unlockSecond()
		unlockFirst()
		return errors.NewError(err)
	}
	if _, err := c.MemberCreate(c.Ctx(), to.User, g.ID); err != nil {
		unlockSecond()
		unlockFirst()
		return errors.NewError(err)
	}

	var (
		fromUser *models.Member
		toUser   *models.Member
		movedXp  uint64
		dispatch *levelUpDispatch
	)

	unlockWrite := lockMembersForSQLite(c.GormDB(), g.ID, from.User.ID, to.User.ID)
	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		firstMember, err := loadLockedMember(tx, g.ID, firstID)
		if err != nil {
			return err
		}
		secondMember, err := loadLockedMember(tx, g.ID, secondID)
		if err != nil {
			return err
		}

		if firstID == from.User.ID {
			fromUser = firstMember
			toUser = secondMember
		} else {
			fromUser = secondMember
			toUser = firstMember
		}

		movedXp = uint64(fromUser.XP)
		if movedXp == 0 {
			return nil
		}

		res := tx.Model(&models.Member{}).
			Where("id = ? AND xp = ?", fromUser.ID, fromUser.XP).
			Updates(map[string]any{
				"xp":                  xppoint.XP(0),
				"last_notified_level": nil,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return fmt.Errorf("concurrent xp modification detected for member %d", fromUser.ID)
		}
		fromUser.XP = xppoint.XP(0)
		fromUser.LastNotifiedLevel = nil

		before, after := applyXpToMember(toUser, movedXp, true, time.Now())
		if err := updateMemberLevelFields(tx, toUser, "xp", "last_xp", "message_count", "last_notified_level"); err != nil {
			return err
		}
		if before < after {
			dispatch = &levelUpDispatch{
				guildID:   g.ID,
				userID:    toUser.UserID,
				channelID: event.Channel().ID(),
				username:  to.EffectiveName(),
				before:    before,
				after:     after,
				xp:        toUser.XP,
			}
		}
		return nil
	})
	unlockWrite()
	unlockSecond()
	unlockFirst()
	if txErr != nil {
		return errors.NewError(txErr)
	}

	if dispatch != nil {
		newNotified, err := dispatchLevelUp(c.GormDB(), event.Client(), g, dispatch)
		if newNotified != nil {
			toUser.LastNotifiedLevel = newNotified
		}
		if err != nil {
			slog.Error("XP移動後のレベルアップ処理に失敗", slog.Any("err", err), slog.Any("guild_id", g.ID), slog.Any("user_id", toUser.UserID))
		}
	}

	fromIndex, err := memberRankIndex(c.GormDB(), g.ID, fromUser)
	if err != nil {
		return errors.NewError(err)
	}
	toIndex, err := memberRankIndex(c.GormDB(), g.ID, toUser)
	if err != nil {
		return errors.NewError(err)
	}

	embedsList := []discord.Embed{
		levelMessage(g, gl, fromUser, fromIndex, from.Member, event),
		levelMessage(g, gl, toUser, toIndex, to.Member, event),
		discord.NewEmbed().WithTitlef("`%d`xp 移動しました", movedXp),
	}

	if err := event.CreateMessage(discordutil.NewMessageBuilder().SetEmbeds(embeds.SetEmbedsProperties(embedsList)...).BuildCreate()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func upMessageHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	actionRow := discord.NewLabel(
		i18n.TranslateText(event.Locale(), "components.level.up.message.modal.input.message", nil),
		discord.TextInputComponent{
			CustomID:    "message",
			Style:       discord.TextInputStyleParagraph,
			MinLength:   new(1),
			MaxLength:   140,
			Required:    true,
			Placeholder: i18n.TranslateText(event.Locale(), "components.level.up.message.modal.input.message.placeholder", nil),
			Value:       g.LevelUpMessage,
		},
	)

	if err := event.Modal(
		discordutil.NewModalCreateBuilder().
			SetTitle(i18n.TranslateText(event.Locale(), "components.level.up.message.modal.title", nil)).
			SetCustomID("level:up_message_modal").
			SetComponents(actionRow).
			Build(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func upMessageChannelHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	var levelUpChannel *snowflake.ID
	if channel, ok := event.SlashCommandInteractionData().OptChannel("channel"); ok {
		levelUpChannel = &channel.ID
	}
	if err := c.GormDB().Model(&models.Guild{}).
		Where("id = ?", g.ID).
		Select("level_up_channel").
		Updates(&models.Guild{LevelUpChannel: levelUpChannel}).Error; err != nil {
		return errors.NewError(err)
	}

	var channelText string
	if levelUpChannel != nil {
		channelText = discord.ChannelMention(builtin.NonNil(levelUpChannel))
	} else {
		channelText = i18n.TranslateText(event.Locale(), "components.level.up.message-channel.default", nil)
	}

	content := i18n.TranslateText(event.Locale(), "components.level.up.message-channel.message",
		map[string]any{
			"channel": channelText,
		},
	)

	if err := event.CreateMessage(
		discordutil.NewMessageBuilder().
			SetContent(content).
			BuildCreate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func excludeChannelAddHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	channel := event.SlashCommandInteractionData().Channel("channel")
	var alreadyExist bool
	if err := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var guild models.Guild
		if err := database.LockForUpdate(tx).Where("id = ?", g.ID).First(&guild).Error; err != nil {
			return err
		}
		if slices.Contains(guild.LevelUpExcludeChannel, channel.ID) {
			alreadyExist = true
			return nil
		}
		guild.LevelUpExcludeChannel = append(guild.LevelUpExcludeChannel, channel.ID)
		return tx.Model(&models.Guild{}).
			Where("id = ?", g.ID).
			Select("level_up_exclude_channel").
			Updates(&models.Guild{LevelUpExcludeChannel: guild.LevelUpExcludeChannel}).Error
	}); err != nil {
		return errors.NewError(err)
	}
	if alreadyExist {
		return errors.NewError(errors.ErrorMessage("errors.already_exist", event))
	}

	content := i18n.TranslateText(event.Locale(), "components.level.exclude-channel.add.message",
		map[string]any{"channel": discord.ChannelMention(channel.ID)},
	)

	if err := event.CreateMessage(
		discordutil.NewMessageBuilder().
			SetContent(content).
			BuildCreate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func excludeChannelRemoveHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	channel := event.SlashCommandInteractionData().Channel("channel")
	var notExist bool
	if err := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var guild models.Guild
		if err := database.LockForUpdate(tx).Where("id = ?", g.ID).First(&guild).Error; err != nil {
			return err
		}
		index := slices.Index(guild.LevelUpExcludeChannel, channel.ID)
		if index == -1 {
			notExist = true
			return nil
		}
		guild.LevelUpExcludeChannel = slices.Delete(guild.LevelUpExcludeChannel, index, index+1)
		return tx.Model(&models.Guild{}).
			Where("id = ?", g.ID).
			Select("level_up_exclude_channel").
			Updates(&models.Guild{LevelUpExcludeChannel: guild.LevelUpExcludeChannel}).Error
	}); err != nil {
		return errors.NewError(err)
	}
	if notExist {
		return errors.NewError(errors.ErrorMessage("errors.not_exist", event))
	}

	content := i18n.TranslateText(event.Locale(), "components.level.exclude-channel.remove.message",
		map[string]any{"channel": discord.ChannelMention(channel.ID)},
	)

	if err := event.CreateMessage(
		discordutil.NewMessageBuilder().
			SetContent(content).
			BuildCreate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func excludeChannelClearHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	if err := c.GormDB().Model(&models.Guild{}).
		Where("id = ?", g.ID).
		Select("level_up_exclude_channel").
		Updates(&models.Guild{LevelUpExcludeChannel: []snowflake.ID{}}).Error; err != nil {
		return errors.NewError(err)
	}

	content := i18n.TranslateText(event.Locale(), "components.level.exclude-channel.clear.message", nil)

	if err := event.CreateMessage(
		discordutil.NewMessageBuilder().
			SetContent(content).
			BuildCreate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func excludeChannelListHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	var listStr strings.Builder
	for i, id := range g.LevelUpExcludeChannel {
		fmt.Fprintf(&listStr, "%d. %s\n", i+1, discord.ChannelMention(id))
	}

	embed := discord.NewEmbed().
		WithTitle(i18n.TranslateText(event.Locale(), "components.level.exclude-channel.list.message", nil)).
		WithDescription(builtin.Or(listStr.String() != "", listStr.String(), "- "+i18n.TranslateText(event.Locale(), "components.level.exclude-channel.list.message.none", nil)))

	if err := event.CreateMessage(discordutil.NewMessageBuilder().SetEmbeds(embeds.SetEmbedProperties(embed)).BuildCreate()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

const (
	mee6MemberFetchConcurrency = 5
	maxMee6GetMemberAttempts   = 3
)

var (
	mee6LeaderboardBaseURL   = "https://mee6.xyz/api/plugins/levels/leaderboard"
	mee6MemberRetryBaseDelay = 500 * time.Millisecond
)

type mee6LeaderboardPlayer struct {
	userID snowflake.ID
	xp     xppoint.XP
}

func fetchMee6MemberWithRetry(ctx context.Context, client *bot.Client, guildID, userID snowflake.ID) (*discord.Member, bool, error) {
	var dm *discord.Member
	var getErr error
	for attempt := 1; attempt <= maxMee6GetMemberAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		dm, getErr = client.Rest.GetMember(guildID, userID, rest.WithCtx(ctx))
		if getErr == nil {
			return dm, false, nil
		}
		var restErr *rest.Error
		if errors.As(getErr, &restErr) && restErr.Response != nil && restErr.Response.StatusCode == http.StatusNotFound {
			return nil, true, nil
		}
		if attempt < maxMee6GetMemberAttempts {
			timer := time.NewTimer(time.Duration(attempt) * mee6MemberRetryBaseDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, false, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, false, getErr
}

func resolveMee6PageMembers(ctx context.Context, client *bot.Client, guildID snowflake.ID, players []mee6LeaderboardPlayer) ([]mee6ImportEntry, error) {
	if len(players) == 0 {
		return nil, nil
	}

	resolvedByID := make(map[snowflake.ID]*discord.Member, len(players))
	var misses []snowflake.ID
	seen := make(map[snowflake.ID]struct{}, len(players))

	for _, player := range players {
		if _, ok := seen[player.userID]; ok {
			continue
		}
		seen[player.userID] = struct{}{}

		if client != nil && client.Caches != nil {
			if cached, ok := client.Caches.Member(guildID, player.userID); ok {
				member := cached
				resolvedByID[player.userID] = &member
				continue
			}
		}
		misses = append(misses, player.userID)
	}

	if len(misses) > 0 {
		if client == nil || client.Rest == nil {
			return nil, fmt.Errorf("discord REST client is nil")
		}

		fetchCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		jobs := make(chan snowflake.ID, len(misses))
		for _, uid := range misses {
			jobs <- uid
		}
		close(jobs)

		var (
			mu       sync.Mutex
			errOnce  sync.Once
			fatalErr error
			wg       sync.WaitGroup
		)

		workerCount := min(mee6MemberFetchConcurrency, len(misses))
		for range workerCount {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for uid := range jobs {
					if fetchCtx.Err() != nil {
						return
					}
					dm, notFound, err := fetchMee6MemberWithRetry(fetchCtx, client, guildID, uid)
					if err != nil {
						errOnce.Do(func() {
							fatalErr = err
							cancel()
						})
						return
					}
					if notFound || dm == nil {
						continue
					}
					if client.Caches != nil {
						if dm.GuildID == 0 {
							dm.GuildID = guildID
						}
						client.Caches.AddMember(*dm)
					}
					mu.Lock()
					resolvedByID[uid] = dm
					mu.Unlock()
				}
			}()
		}
		wg.Wait()

		if fatalErr != nil {
			return nil, fatalErr
		}
	}

	entries := make([]mee6ImportEntry, 0, len(players))
	idxByUser := make(map[snowflake.ID]int, len(players))
	for _, player := range players {
		dm := resolvedByID[player.userID]
		if dm == nil || dm.User.Bot || dm.User.System {
			continue
		}
		entry := mee6ImportEntry{
			User: dm.User,
			XP:   player.xp,
		}
		if idx, ok := idxByUser[dm.User.ID]; ok {
			entries[idx] = entry
		} else {
			idxByUser[dm.User.ID] = len(entries)
			entries = append(entries, entry)
		}
	}

	return entries, nil
}

func importMee6Handler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	if g.LevelMee6Imported {
		return errors.NewError(errors.ErrorMessage("components.level.import-mee6.message.already", event))
	}

	if err := event.DeferCreateMessage(false); err != nil {
		return errors.NewError(err)
	}

	slog.Info("mee6インポート開始", slog.Any("gid", event.GuildID()))

	importedCount := 0
	url := fmt.Sprintf("%s/%s", strings.TrimRight(mee6LeaderboardBaseURL, "/"), event.GuildID().String())
	client := &http.Client{Timeout: 10 * time.Second}
	for page := 0; true; page++ {
		response, err := client.Get(fmt.Sprintf("%s?page=%d", url, page))
		if err != nil || response.StatusCode != http.StatusOK {
			sc := 0
			if response != nil {
				sc = response.StatusCode
				_ = response.Body.Close()
			}
			if sc == http.StatusUnauthorized {
				return errors.NewError(errors.ErrorMessage("components.level.import-mee6.message.unauthorized", event, errors.WithTemplate(map[string]any{"guild_id": event.GuildID().String()})))
			}
			if importedCount > 0 {
				break
			}
			if err != nil {
				return errors.NewError(err)
			}
			return errors.NewError(fmt.Errorf("mee6 API error: %d", sc))
		}
		var leaderboard struct {
			Players []struct {
				ID string `json:"id"`
				Xp int64  `json:"xp"`
			} `json:"players"`
		}
		if err := json.NewDecoder(response.Body).Decode(&leaderboard); err != nil {
			_ = response.Body.Close()
			return errors.NewError(err)
		}
		_ = response.Body.Close()
		if len(leaderboard.Players) < 1 {
			break
		}

		parsedPlayers := make([]mee6LeaderboardPlayer, len(leaderboard.Players))
		for i, player := range leaderboard.Players {
			pID, err := snowflake.Parse(player.ID)
			if err != nil {
				return errors.NewError(err)
			}
			parsedPlayers[i] = mee6LeaderboardPlayer{
				userID: pID,
				xp:     xppoint.XP(player.Xp),
			}
		}

		resolved, err := resolveMee6PageMembers(c.Ctx(), event.Client(), *event.GuildID(), parsedPlayers)
		if err != nil {
			return errors.NewError(err)
		}

		if err := upsertImportedMembersBatched(c.GormDB(), *event.GuildID(), resolved, mee6ImportBatchSize); err != nil {
			return errors.NewError(err)
		}
		importedCount += len(resolved)
	}

	if err := c.GormDB().Model(&models.Guild{}).
		Where("id = ?", g.ID).
		Select("level_mee6_imported").
		Updates(&models.Guild{LevelMee6Imported: true}).Error; err != nil {
		return errors.NewError(err)
	}

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().SetContent(fmt.Sprintf("# SUCCEED\n```| IMPORTED MEMBER COUNT | %d```", importedCount))); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func resetHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	target := event.SlashCommandInteractionData().Member("target")
	unlockSync := lockMemberSync(*event.GuildID(), target.User.ID)
	if _, err := c.MemberCreate(c.Ctx(), target.User, *event.GuildID()); err != nil {
		unlockSync()
		return errors.NewError(err)
	}
	unlockWrite := lockMembersForSQLite(c.GormDB(), *event.GuildID(), target.User.ID)
	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		locked, err := loadLockedMember(tx, *event.GuildID(), target.User.ID)
		if err != nil {
			return err
		}
		now := time.Now()
		locked.XP = xppoint.XP(0)
		locked.LastNotifiedLevel = nil
		locked.SearchSyncedAt = &now
		return updateMemberLevelFields(tx, locked, "xp", "last_notified_level", "search_synced_at")
	})
	unlockWrite()
	unlockSync()
	if txErr != nil {
		return errors.NewError(txErr)
	}

	content := i18n.TranslateText(event.Locale(), "components.level.reset.message",
		map[string]any{"user": discord.UserMention(target.User.ID)},
	)

	if err := event.CreateMessage(
		discordutil.NewMessageBuilder().
			SetContent(content).
			BuildCreate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func roleSetHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	levelNum := event.SlashCommandInteractionData().Int("level")
	role := event.SlashCommandInteractionData().Role("role")
	checker, err := discordutil.NewRoleHierarchyChecker(event.Client(), *event.GuildID(), event.User().ID, event.Member())
	if err != nil {
		return errors.NewError(errors.ErrorMessage("errors.invalid.self", event))
	}
	if !checker.CanAssign(role) {
		return errors.NewError(errors.ErrorMessage("errors.invalid.role", event))
	}
	var reachMax bool
	if err := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var guild models.Guild
		if err := database.LockForUpdate(tx).Where("id = ?", g.ID).First(&guild).Error; err != nil {
			return err
		}
		if len(guild.LevelRole) >= 20 {
			reachMax = true
			return nil
		}
		guild.LevelRole = builtin.NonNilMap(guild.LevelRole)
		guild.LevelRole[levelNum] = role.ID
		return tx.Model(&models.Guild{}).
			Where("id = ?", g.ID).
			Select("level_role").
			Updates(&models.Guild{LevelRole: guild.LevelRole}).Error
	}); err != nil {
		return errors.NewError(err)
	}
	if reachMax {
		return errors.NewError(errors.ErrorMessage("errors.create.reach_max", event))
	}

	embed := discord.NewEmbed().
		WithTitle(i18n.TranslateText(event.Locale(), "components.level.role.set.message.embed.title", nil)).
		WithDescription(
			i18n.TranslateText(event.Locale(), "components.level.role.set.message.embed.description",
				map[string]any{
					"level": strconv.Itoa(levelNum),
					"role":  discord.RoleMention(role.ID),
				},
			),
		)

	if err := event.CreateMessage(discordutil.NewMessageBuilder().SetEmbeds(embeds.SetEmbedProperties(embed)).BuildCreate()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func roleRemoveHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	levelNum := event.SlashCommandInteractionData().Int("level")
	var rID snowflake.ID
	var notExist bool
	if err := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var guild models.Guild
		if err := database.LockForUpdate(tx).Where("id = ?", g.ID).First(&guild).Error; err != nil {
			return err
		}
		guild.LevelRole = builtin.NonNilMap(guild.LevelRole)
		var ok bool
		rID, ok = guild.LevelRole[levelNum]
		if !ok {
			notExist = true
			return nil
		}
		delete(guild.LevelRole, levelNum)
		return tx.Model(&models.Guild{}).
			Where("id = ?", g.ID).
			Select("level_role").
			Updates(&models.Guild{LevelRole: guild.LevelRole}).Error
	}); err != nil {
		return errors.NewError(err)
	}
	if notExist {
		return errors.NewError(errors.ErrorMessage("errors.not_exist", event))
	}

	embed := discord.NewEmbed().
		WithTitle(i18n.TranslateText(event.Locale(), "components.level.role.remove.message.embed.title", nil)).
		WithDescription(
			i18n.TranslateText(event.Locale(), "components.level.role.remove.message.embed.description",
				map[string]any{
					"level": strconv.Itoa(levelNum),
					"role":  discord.RoleMention(rID),
				},
			),
		)

	if err := event.CreateMessage(discordutil.NewMessageBuilder().SetEmbeds(embeds.SetEmbedProperties(embed)).BuildCreate()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func roleListHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	g.LevelRole = builtin.NonNilMap(g.LevelRole)
	var listStr strings.Builder
	for k, v := range smap.MakeSortMap(g.LevelRole).Iter(cmp.Compare[int]) {
		listStr.WriteString("- " + i18n.TranslateText(event.Locale(), "components.level.role.list.message", map[string]any{"level": strconv.Itoa(k), "role": discord.RoleMention(v)}) + "\n")
	}

	embed := discord.NewEmbed().
		WithTitle(i18n.TranslateText(event.Locale(), "components.level.role.list.message.embed.title", nil)).
		WithDescription(builtin.Or(listStr.String() != "", listStr.String(), i18n.TranslateText(event.Locale(), "components.level.role.list.message.none", nil)))

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().SetEmbeds(embeds.SetEmbedProperties(embed))); err != nil {
		return errors.NewError(err)
	}
	return nil
}
