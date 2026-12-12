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

package setting

import (
	stderrors "errors"
	"log/slog"
	"sync"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/builtin"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/embeds"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
)

var (
	bumpLock sync.Mutex
	upLock   sync.Mutex
)

// Definition returns the static command specification without requiring runtime dependencies.
func Definition() components.CommandDefinition {
	return generic.DefinitionFromCommand(components.CommandCategoryModeration, buildCommand)
}

func Command(c *components.Components) components.Command {
	return buildCommand().SetComponent(c)
}

func buildCommand() *generic.Command {
	return &generic.Command{
		Namespace: "setting",
		CommandCreate: []discord.ApplicationCommandCreate{
			discord.SlashCommandCreate{
				Name:                     "settings",
				Description:              "View or modify server settings",
				DescriptionLocalizations: i18n.TranslateTextMap("components.settings"),
				Contexts: []discord.InteractionContextType{
					discord.InteractionContextTypeGuild,
				},
			},
		},
		CommandHandlers: map[string]generic.PermissionCommandHandler{
			"/settings": generic.CommandHandler(handleSettingsCommand),
		},
		ComponentHandlers: map[string]generic.PermissionComponentHandler{
			customIDTabGeneral: generic.ComponentHandler(handleTabSwitch(settingTabGeneral)),
			customIDTabBump:    generic.ComponentHandler(handleTabSwitch(settingTabBump)),
			customIDTabUp:      generic.ComponentHandler(handleTabSwitch(settingTabUp)),
			customIDLocaleSelect: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.locale")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleLocaleSelect,
			},
			customIDLevelingEnable: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.leveling.toggle")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleLevelingSet(true),
			},
			customIDLevelingDisable: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.leveling.toggle")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleLevelingSet(false),
			},
			customIDBumpEnable: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.bump.toggle")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleBumpSet(true),
			},
			customIDBumpDisable: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.bump.toggle")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleBumpSet(false),
			},
			customIDBumpMentionSelect: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.bump.mention")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleBumpMentionSelect,
			},
			customIDBumpMentionClear: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.bump.mention")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleBumpMentionClear,
			},
			customIDBumpMessageOpen: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.bump.message")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleOpenNoticeMessageModal(false),
			},
			customIDUpEnable: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.up.toggle")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleUpSet(true),
			},
			customIDUpDisable: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.up.toggle")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleUpSet(false),
			},
			customIDUpMentionSelect: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.up.mention")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleUpMentionSelect,
			},
			customIDUpMentionClear: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.up.mention")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleUpMentionClear,
			},
			customIDUpMessageOpen: generic.PComponentHandler{
				Permission:       []generic.Permission{generic.PermissionString("setting.up.message")},
				DiscordPerm:      discord.PermissionManageGuild,
				ComponentHandler: handleOpenNoticeMessageModal(true),
			},
		},
		ModalHandlers: map[string]generic.PermissionModalHandler{
			customIDBumpMessageModal: generic.PModalHandler{
				Permission:   []generic.Permission{generic.PermissionString("setting.bump.message")},
				DiscordPerm:  discord.PermissionManageGuild,
				ModalHandler: handleNoticeMessageModalSubmit(false),
			},
			customIDUpMessageModal: generic.PModalHandler{
				Permission:   []generic.Permission{generic.PermissionString("setting.up.message")},
				DiscordPerm:  discord.PermissionManageGuild,
				ModalHandler: handleNoticeMessageModalSubmit(true),
			},
		},

		EventHandler: func(c *components.Components, event bot.Event) errors.Error {
			if e, ok := event.(*events.GuildMessageUpdate); ok {
				msg := e.Message
				if msg.ID == 0 {
					msg.ID = e.MessageID
				}
				if msg.Author.ID == 0 && e.OldMessage.Author.ID != 0 {
					msg.Author = e.OldMessage.Author
				}
				if msg.ApplicationID == nil && e.OldMessage.ApplicationID != nil {
					msg.ApplicationID = e.OldMessage.ApplicationID
				}
				//nolint:staticcheck // SA1019: Message.Interaction is deprecated in disgo
				if msg.Interaction == nil && e.OldMessage.Interaction != nil {
					msg.Interaction = e.OldMessage.Interaction
				}
				if msg.CreatedAt.IsZero() && !e.OldMessage.CreatedAt.IsZero() {
					msg.CreatedAt = e.OldMessage.CreatedAt
				}
				if len(msg.Embeds) == 0 && len(e.OldMessage.Embeds) > 0 {
					msg.Embeds = e.OldMessage.Embeds
				}
				event = &events.GuildMessageCreate{
					GenericGuildMessage: &events.GenericGuildMessage{
						GenericEvent: e.GenericEvent,
						MessageID:    e.MessageID,
						Message:      msg,
						ChannelID:    e.ChannelID,
						GuildID:      e.GuildID,
					},
				}
			}
			switch event := event.(type) {
			case *events.GuildMessageCreate:
				//nolint:staticcheck // SA1019: Message.Interaction is deprecated in disgo
				if event.Message.Interaction == nil || event.Message.ApplicationID == nil {
					return nil
				}
				if event.Message.Author.ID != c.Config().BumpUserID && event.Message.Author.ID != c.Config().UpUserID {
					return nil
				}
				g, err := c.GuildCreateID(c.Ctx(), event.GuildID)
				if err != nil {
					return errors.NewError(err)
				}
				if g.BumpEnabled && event.Message.Author.ID == c.Config().BumpUserID {
					if err := bumpHandler(c, g, event); err != nil {
						return errors.NewError(err)
					}
				}
				if g.UpEnabled && event.Message.Author.ID == c.Config().UpUserID {
					if err := upHandler(c, g, event); err != nil {
						return errors.NewError(err)
					}
				}
				return nil
			}
			return nil
		},

		Schedulers: []components.Scheduler{
			{
				Duration: 10 * time.Second,
				Worker: func(c *components.Components, client *bot.Client) error {
					if c.GormDB() == nil {
						return nil
					}
					var schedules []models.BumpSchedule
					now := time.Now()
					if err := c.GormDB().Where("remind_at <= ?", now).Find(&schedules).Error; err != nil {
						return errors.NewError(err)
					}

					for _, s := range schedules {
						g, err := c.GuildCreateID(c.Ctx(), s.GuildID)
						if err != nil {
							if stderrors.Is(err, gorm.ErrRecordNotFound) {
								if delErr := c.GormDB().Delete(&s).Error; delErr != nil {
									slog.Error("存在しないギルドのBumpスケジュール削除に失敗", "id", s.ID, "err", delErr)
								}
							} else {
								slog.Error("ギルド取得に失敗したためBumpスケジュールを保持します", "guild_id", s.GuildID, "err", err)
							}
							continue
						}

						switch s.Type {
						case models.BumpTypeBump:
							if g.BumpEnabled {
								createNotice(g.BumpRemindMessageTitle, g.BumpRemindMessage, s.ChannelID, client,
									builtin.Or(g.BumpMention != nil, discord.RoleMention(builtin.NonNil(g.BumpMention)), ""))
							}
						case models.BumpTypeUp:
							if g.UpEnabled {
								createNotice(g.UpRemindMessageTitle, g.UpRemindMessage, s.ChannelID, client,
									builtin.Or(g.UpMention != nil, discord.RoleMention(builtin.NonNil(g.UpMention)), ""))
							}
						}

						if delErr := c.GormDB().Delete(&s).Error; delErr != nil {
							slog.Error("Bumpスケジュール削除に失敗", "id", s.ID, "err", delErr)
						}
					}

					return nil
				},
			},
		},
	}
}

func bumpHandler(c *components.Components, g *models.Guild, event *events.GuildMessageCreate) error {
	//nolint:staticcheck // SA1019: Message.Interaction is deprecated in disgo
	if event.Message.Interaction == nil || event.Message.Interaction.Name != "bump" {
		return nil
	}
	if len(event.Message.Embeds) < 1 || event.Message.Embeds[0].Image == nil || c.Config().BumpImage == nil || !c.Config().BumpImage.MatchString(event.Message.Embeds[0].Image.URL) {
		return nil
	}
	if !g.BumpEnabled {
		return nil
	}

	if c.GormDB() == nil {
		return nil
	}

	msgTime := event.Message.CreatedAt
	if msgTime.IsZero() {
		msgTime = event.Message.ID.Time()
	}
	if msgTime.IsZero() {
		msgTime = time.Now()
	}

	remindAt := msgTime.Add(time.Hour * 2)
	// Ignore stale events (e.g. Discord refreshing embeds on old messages after the reminder window has already passed)
	if !remindAt.After(time.Now()) {
		return nil
	}

	bumpLock.Lock()
	defer bumpLock.Unlock()

	// Avoid duplicate or out-of-order notifications if the same or a newer message was already processed
	var count int64
	if err := c.GormDB().Model(&models.BumpSchedule{}).
		Where("guild_id = ? AND type = ? AND message_id >= ?", event.GuildID, models.BumpTypeBump, event.Message.ID).
		Count(&count).Error; err == nil && count > 0 {
		return nil
	}

	// Remove any existing pending schedule for this guild and type
	if err := c.GormDB().Where("guild_id = ? AND type = ?", event.GuildID, models.BumpTypeBump).Delete(&models.BumpSchedule{}).Error; err != nil {
		slog.Error("既存のBumpスケジュール削除に失敗", "guild_id", event.GuildID, "err", err)
	}

	schedule := models.BumpSchedule{
		GuildID:   event.GuildID,
		Type:      models.BumpTypeBump,
		ChannelID: event.ChannelID,
		MessageID: event.Message.ID,
		RemindAt:  remindAt,
	}
	if err := c.GormDB().Create(&schedule).Error; err != nil {
		return errors.NewError(err)
	}

	var client *bot.Client
	if event.GenericEvent != nil {
		client = event.Client()
	}
	createNotice(g.BumpMessageTitle, g.BumpMessage, event.ChannelID, client, "")
	return nil
}

func upHandler(c *components.Components, g *models.Guild, event *events.GuildMessageCreate) error {
	//nolint:staticcheck // SA1019: Message.Interaction is deprecated in disgo
	if event.Message.Interaction == nil || event.Message.Interaction.Name != "up" {
		return nil
	}
	if len(event.Message.Embeds) < 1 || event.Message.Embeds[0].Color != c.Config().UpColor {
		return nil
	}
	if !g.UpEnabled {
		return nil
	}

	if c.GormDB() == nil {
		return nil
	}

	msgTime := event.Message.CreatedAt
	if msgTime.IsZero() {
		msgTime = event.Message.ID.Time()
	}
	if msgTime.IsZero() {
		msgTime = time.Now()
	}

	remindAt := msgTime.Add(time.Hour * 2)
	// Ignore stale events (e.g. Discord refreshing embeds on old messages after the reminder window has already passed)
	if !remindAt.After(time.Now()) {
		return nil
	}

	upLock.Lock()
	defer upLock.Unlock()

	// Avoid duplicate or out-of-order notifications if the same or a newer message was already processed
	var count int64
	if err := c.GormDB().Model(&models.BumpSchedule{}).
		Where("guild_id = ? AND type = ? AND message_id >= ?", event.GuildID, models.BumpTypeUp, event.Message.ID).
		Count(&count).Error; err == nil && count > 0 {
		return nil
	}

	// Remove any existing pending schedule for this guild and type
	if err := c.GormDB().Where("guild_id = ? AND type = ?", event.GuildID, models.BumpTypeUp).Delete(&models.BumpSchedule{}).Error; err != nil {
		slog.Error("既存のUPスケジュール削除に失敗", "guild_id", event.GuildID, "err", err)
	}

	schedule := models.BumpSchedule{
		GuildID:   event.GuildID,
		Type:      models.BumpTypeUp,
		ChannelID: event.ChannelID,
		MessageID: event.Message.ID,
		RemindAt:  remindAt,
	}
	if err := c.GormDB().Create(&schedule).Error; err != nil {
		return errors.NewError(err)
	}

	var client *bot.Client
	if event.GenericEvent != nil {
		client = event.Client()
	}
	createNotice(g.UpMessageTitle, g.UpMessage, event.ChannelID, client, "")
	return nil
}

func createNotice(title, message string, channelID snowflake.ID, client *bot.Client, content string) {
	if client == nil || client.Rest == nil {
		return
	}
	embed := embeds.SetEmbedProperties(
		discord.NewEmbed().
			WithTitle(title).
			WithDescription(message),
	)
	if _, err := client.Rest.CreateMessage(channelID,
		discordutil.NewMessageBuilder().
			SetContent(content).
			SetEmbeds(embed).
			BuildCreate(),
	); err != nil {
		slog.Error("通知作成に失敗", slog.Any("err", err))
		return
	}
}

const localeChoiceAuto = "auto"
