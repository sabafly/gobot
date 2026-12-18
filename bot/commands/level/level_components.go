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
	"crypto/sha1"
	"encoding/hex"
	"log/slog"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/commands/currency"
	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/embeds"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
)

func upMessageModalHandler(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	msg := event.Data.Text("message")
	if err := c.GormDB().Model(&models.Guild{}).
		Where("id = ?", g.ID).
		Select("level_up_message").
		Updates(&models.Guild{LevelUpMessage: msg}).Error; err != nil {
		return errors.NewError(err)
	}

	embed := discord.NewEmbed().
		WithTitle(i18n.TranslateText(event.Locale(), "components.level.up.message.message", nil)).
		WithDescription(msg)

	if err := event.CreateMessage(
		discordutil.NewMessageBuilder().
			SetEmbeds(embeds.SetEmbedProperties(embed)).
			BuildCreate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func eventHandler(c *components.Components, event bot.Event) errors.Error {
	switch event := event.(type) {
	case *events.GuildMessageCreate:
		if event.Message.Author.Bot || event.Message.Author.System || event.Message.Type.System() {
			return nil
		}
		if event.Message.Type != discord.MessageTypeDefault && event.Message.Type != discord.MessageTypeReply {
			return nil
		}
		g, err := c.GuildCreateID(c.Ctx(), event.GuildID)
		if err != nil || g.LevelingDisabled || slices.Contains(g.LevelUpExcludeChannel, event.ChannelID) {
			return nil
		}
		var channel discord.GuildChannel
		ch, ok := event.Channel()
		if !ok {
			ch2, _ := event.Client().Rest.GetChannel(event.ChannelID)
			channel, _ = ch2.(discord.GuildChannel)
		} else {
			channel = ch
		}
		if channel != nil && channel.ParentID() != nil && slices.Contains(g.LevelUpExcludeChannel, *channel.ParentID()) {
			return nil
		}
		m, err := c.MemberCreate(c.Ctx(), event.Message.Author, event.GuildID)
		if err != nil {
			return errors.NewError(err)
		}
		hash := sha1.Sum([]byte(event.Message.Content))
		hashStr := hex.EncodeToString(hash[:])
		if slices.Contains(m.LastMessageHashes, hashStr) {
			return nil
		}

		if m.SearchSyncedAt == nil {
			m = syncMemberFromMessageSearch(c.Ctx(), c, event.Client(), g, m, event.MessageID)
			if slices.Contains(m.LastMessageHashes, hashStr) {
				return nil
			}
		}

		xpGain := rand.N[uint64](16) + 15
		var (
			duplicate bool
			dispatch  *levelUpDispatch
		)
		unlock := lockMembersForSQLite(c.GormDB(), g.ID, m.UserID)
		txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
			locked, err := loadLockedMember(tx, g.ID, m.UserID)
			if err != nil {
				return err
			}
			if slices.Contains(locked.LastMessageHashes, hashStr) {
				duplicate = true
				return nil
			}
			if len(locked.LastMessageHashes) >= 10 {
				locked.LastMessageHashes = slices.Delete(locked.LastMessageHashes, 0, 1)
			}
			locked.LastMessageHashes = append(locked.LastMessageHashes, hashStr)

			before, after := applyXpToMember(locked, xpGain, false, time.Now())
			if err := updateMemberLevelFields(tx, locked,
				"xp", "last_xp", "message_count", "last_notified_level", "last_message_hashes",
			); err != nil {
				return err
			}
			if before < after {
				dispatch = &levelUpDispatch{
					guildID:   g.ID,
					userID:    locked.UserID,
					channelID: event.ChannelID,
					username:  event.Message.Author.EffectiveName(),
					before:    before,
					after:     after,
					xp:        locked.XP,
				}
			}
			return nil
		})
		unlock()
		if txErr != nil {
			return errors.NewError(txErr)
		}
		if duplicate {
			return nil
		}

		if dispatch != nil {
			if _, err := dispatchLevelUp(c.GormDB(), event.Client(), g, dispatch); err != nil {
				return errors.NewError(err)
			}
		}

		if err := currency.AddCurrency(c, m.UserID, g.ID, rand.Int64N(2)*50); err != nil {
			slog.Error("ポイント追加に失敗", slog.Any("err", err), slog.Any("user_id", m.UserID), slog.Any("guild_id", g.ID))
		}

	}
	return nil
}
