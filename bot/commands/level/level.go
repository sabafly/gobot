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
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/builtin"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/xppoint"
)

// Definition returns the static command specification without requiring runtime dependencies.
func Definition() components.CommandDefinition {
	return generic.DefinitionFromCommand(components.CommandCategoryGeneral, buildCommand)
}

func Command(c *components.Components) components.Command {
	return buildCommand().SetComponent(c)
}

func buildCommand() *generic.Command {
	return &generic.Command{
		Namespace: "level",
		CommandCreate: []discord.ApplicationCommandCreate{
			discord.SlashCommandCreate{
				Name:                     "level",
				Description:              "Manage server leveling and XP",
				DescriptionLocalizations: i18n.TranslateTextMap("components.level.command.description"),
				Contexts: []discord.InteractionContextType{
					discord.InteractionContextTypeGuild,
				},
				Options: []discord.ApplicationCommandOption{
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "rank",
						Description:              "View your or another user's level and XP",
						DescriptionLocalizations: i18n.TranslateTextMap("components.level.rank.command.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionUser{
								Name:                     "target",
								Description:              "Target user",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.rank.command.options.target.description"),
							},
						},
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "leaderboard",
						Description:              "View the server level leaderboard",
						DescriptionLocalizations: i18n.TranslateTextMap("components.level.leaderboard.command.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionInt{
								Name:                     "page",
								Description:              "Page number",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.leaderboard.command.options.page.description"),
								Required:                 false,
								MinValue:                 new(1),
							},
						},
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "transfer",
						Description:              "Transfer XP to another user",
						DescriptionLocalizations: i18n.TranslateTextMap("components.level.transfer.command.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionUser{
								Name:                     "to",
								Description:              "User to transfer XP to",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.transfer.command.options.to.description"),
								Required:                 true,
							},
							discord.ApplicationCommandOptionUser{
								Name:                     "from",
								Description:              "User to transfer XP from",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.transfer.command.options.from.description"),
							},
						},
					},
					discord.ApplicationCommandOptionSubCommandGroup{
						Name:                     "up",
						Description:              "Configure level-up notifications",
						DescriptionLocalizations: i18n.TranslateTextMap("components.level.up.command.description"),
						Options: []discord.ApplicationCommandOptionSubCommand{
							{
								Name:                     "message",
								Description:              "Set the level-up message",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.up.message.command.description"),
							},
							{
								Name:                     "message-channel",
								Description:              "Set the level-up notification channel",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.up.message-channel.command.description"),
								Options: []discord.ApplicationCommandOption{
									discord.ApplicationCommandOptionChannel{
										Name:                     "channel",
										Description:              "Target channel",
										DescriptionLocalizations: i18n.TranslateTextMap("components.level.up.message-channel.command.options.channel.description"),
										Required:                 false,
										ChannelTypes: []discord.ChannelType{
											discord.ChannelTypeGuildText,
											discord.ChannelTypeGuildNews,
										},
									},
								},
							},
						},
					},
					discord.ApplicationCommandOptionSubCommandGroup{
						Name:                     "exclude-channel",
						Description:              "Manage channels excluded from XP gain",
						DescriptionLocalizations: i18n.TranslateTextMap("components.level.exclude-channel.command.description"),
						Options: []discord.ApplicationCommandOptionSubCommand{
							{
								Name:                     "add",
								Description:              "Add a channel excluded from XP gain",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.exclude-channel.add.command.description"),
								Options: []discord.ApplicationCommandOption{
									discord.ApplicationCommandOptionChannel{
										Name:                     "channel",
										Description:              "Channel to exclude",
										DescriptionLocalizations: i18n.TranslateTextMap("components.level.exclude-channel.add.command.options.channel.description"),
										Required:                 true,
										ChannelTypes: []discord.ChannelType{
											discord.ChannelTypeGuildText,
											discord.ChannelTypeGuildNews,
											discord.ChannelTypeGuildVoice,
											discord.ChannelTypeGuildForum,
											discord.ChannelTypeGuildStageVoice,
										},
									},
								},
							},
							{
								Name:                     "remove",
								Description:              "Remove a channel from the XP exclusion list",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.exclude-channel.remove.command.description"),
								Options: []discord.ApplicationCommandOption{
									discord.ApplicationCommandOptionChannel{
										Name:                     "channel",
										Description:              "Channel to remove from exclusions",
										DescriptionLocalizations: i18n.TranslateTextMap("components.level.exclude-channel.remove.command.options.channel.description"),
										Required:                 true,
										ChannelTypes: []discord.ChannelType{
											discord.ChannelTypeGuildText,
											discord.ChannelTypeGuildNews,
											discord.ChannelTypeGuildVoice,
											discord.ChannelTypeGuildForum,
											discord.ChannelTypeGuildStageVoice,
										},
									},
								},
							},
							{
								Name:                     "clear",
								Description:              "Clear all excluded channels",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.exclude-channel.clear.command.description"),
							},
							{
								Name:                     "list",
								Description:              "List all excluded channels",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.exclude-channel.list.command.description"),
							},
						},
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "import-mee6",
						Description:              "Import XP from MEE6",
						DescriptionLocalizations: i18n.TranslateTextMap("components.level.import-mee6.command.description"),
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "reset",
						Description:              "Reset a user's XP",
						DescriptionLocalizations: i18n.TranslateTextMap("components.level.reset.command.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionUser{
								Name:                     "target",
								Description:              "Target user",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.reset.command.options.target.description"),
								Required:                 true,
							},
						},
					},
					discord.ApplicationCommandOptionSubCommandGroup{
						Name:                     "role",
						Description:              "Manage level reward roles",
						DescriptionLocalizations: i18n.TranslateTextMap("components.level.role.command.description"),
						Options: []discord.ApplicationCommandOptionSubCommand{
							{
								Name:                     "set",
								Description:              "Set a reward role for a level",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.role.set.command.description"),
								Options: []discord.ApplicationCommandOption{
									discord.ApplicationCommandOptionInt{
										Name:                     "level",
										Description:              "Target level",
										DescriptionLocalizations: i18n.TranslateTextMap("components.level.role.set.command.options.level.description"),
										Required:                 true,
										MinValue:                 new(1),
										MaxValue:                 new(1000),
									},
									discord.ApplicationCommandOptionRole{
										Name:                     "role",
										Description:              "Role to assign",
										DescriptionLocalizations: i18n.TranslateTextMap("components.level.role.set.command.options.role.description"),
										Required:                 true,
									},
								},
							},
							{
								Name:                     "remove",
								Description:              "Remove a reward role for a level",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.role.remove.command.description"),
								Options: []discord.ApplicationCommandOption{
									discord.ApplicationCommandOptionInt{
										Name:                     "level",
										Description:              "Target level",
										DescriptionLocalizations: i18n.TranslateTextMap("components.level.role.remove.command.options.level.description"),
										Required:                 true,
										MinValue:                 new(1),
										MaxValue:                 new(1000),
									},
								},
							},
							{
								Name:                     "list",
								Description:              "List level reward roles",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.role.list.command.description"),
							},
						},
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "required-point",
						Description:              "Show XP required for a level",
						DescriptionLocalizations: i18n.TranslateTextMap("components.level.required-point.command.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionInt{
								Name:                     "level",
								Description:              "Target level",
								DescriptionLocalizations: i18n.TranslateTextMap("components.level.required-point.command.options.level.description"),
								MinValue:                 new(1),
							},
						},
					},
				},
			},
		},
		CommandHandlers: map[string]generic.PermissionCommandHandler{
			"/level/required-point": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionDefaultString("level.required-point"),
				},
				CommandHandler: requiredPointHandler,
			},
			"/level/rank": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionDefaultString("level.rank"),
				},
				CommandHandler: rankHandler,
			},
			"/level/leaderboard": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionDefaultString("level.leaderboard"),
				},
				CommandHandler: leaderboardHandler,
			},
			"/level/transfer": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.transfer"),
				},
				DiscordPerm:    discord.PermissionManageGuild.Add(discord.PermissionModerateMembers),
				CommandHandler: transferHandler,
			},
			"/level/up/message": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.up.message"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: upMessageHandler,
			},
			"/level/up/message-channel": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.message-channel"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: upMessageChannelHandler,
			},
			"/level/exclude-channel/add": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.exclude-channel.add"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: excludeChannelAddHandler,
			},
			"/level/exclude-channel/remove": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.exclude-channel.remove"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: excludeChannelRemoveHandler,
			},
			"/level/exclude-channel/clear": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.exclude-channel.clear"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: excludeChannelClearHandler,
			},
			"/level/import-mee6": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.import-mee6"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: importMee6Handler,
			},
			"/level/reset": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.reset"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: resetHandler,
			},
			"/level/exclude-channel/list": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.exclude-channel.list"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: excludeChannelListHandler,
			},
			"/level/role/set": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.role.set"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: roleSetHandler,
			},
			"/level/role/list": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.role.list"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: roleListHandler,
			},
			"/level/role/remove": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.role.remove"),
				},
				DiscordPerm:    discord.PermissionManageGuild,
				CommandHandler: roleRemoveHandler,
			},
		},
		ModalHandlers: map[string]generic.PermissionModalHandler{
			"level:up_message_modal": generic.PModalHandler{
				Permission: []generic.Permission{
					generic.PermissionString("level.up.message"),
				},
				DiscordPerm:  discord.PermissionManageGuild,
				ModalHandler: upMessageModalHandler,
			},
		},
		EventHandler: eventHandler,
	}
}

type levelUpDispatch struct {
	guildID   snowflake.ID
	userID    snowflake.ID
	channelID snowflake.ID
	username  string
	before    uint64
	after     uint64
	xp        xppoint.XP
}

func applyXpToMember(m *models.Member, xp uint64, ignoreCooldown bool, now time.Time) (before, after uint64) {
	before = builtin.NonNilOrDefault(m.LastNotifiedLevel, m.XP.Level())
	if ignoreCooldown || now.After(m.LastXP.Add(time.Minute*3)) {
		m.XP.Add(xp)
		m.LastXP = now
	}
	after = m.XP.Level()
	m.MessageCount++
	if before < after {
		// Record the pre-level-up baseline if LastNotifiedLevel was unset so that
		// a post-commit role grant failure retries from before on the next XP update.
		if m.LastNotifiedLevel == nil {
			b := before
			m.LastNotifiedLevel = &b
		}
	} else {
		m.LastNotifiedLevel = &after
	}
	return before, after
}

func dispatchLevelUp(db *gorm.DB, client *bot.Client, g *models.Guild, d *levelUpDispatch) (*uint64, error) {
	if d == nil || d.before >= d.after || client == nil || client.Rest == nil {
		return nil, nil
	}

	lastGranted := d.before
	roleFailed := false
	memberRef := &models.Member{UserID: d.userID}
	for lvl := d.before + 1; lvl <= d.after; lvl++ {
		if err := levelUp(g, lvl, client, d.guildID, memberRef); err != nil {
			roleFailed = true
			break
		}
		lastGranted = lvl
	}

	var updatedNotified *uint64
	if !roleFailed {
		if res, err := updateLastNotifiedLevel(db, d.guildID, d.userID, d.after); err != nil {
			return nil, err
		} else {
			updatedNotified = res
		}
	} else if lastGranted > d.before {
		if res, err := updateLastNotifiedLevel(db, d.guildID, d.userID, lastGranted); err != nil {
			return nil, err
		} else {
			updatedNotified = res
		}
	}

	replacer := strings.NewReplacer(
		"{user}", discord.UserMention(d.userID),
		"{username}", d.username,
		"{before_level}", strconv.FormatUint(d.before, 10),
		"{after_level}", strconv.FormatUint(d.after, 10),
		"{xp}", strconv.FormatUint(uint64(d.xp), 10),
	)
	content := replacer.Replace(g.LevelUpMessage)

	targetChannel := d.channelID
	if g.LevelUpChannel != nil && *g.LevelUpChannel != 0 {
		targetChannel = *g.LevelUpChannel
	}

	if _, err := client.Rest.CreateMessage(targetChannel, discordutil.NewMessageBuilder().
		SetContent(content).
		SetAllowedMentions(&discord.AllowedMentions{
			Parse: []discord.AllowedMentionType{},
			Users: []snowflake.ID{d.userID},
		}).
		BuildCreate()); err != nil {
		return updatedNotified, err
	}
	return updatedNotified, nil
}

func addXp(ctx context.Context, xp uint64, client *bot.Client, m *models.Member, g *models.Guild, channelID snowflake.ID, username string, ignoreCooldown bool, db *gorm.DB) (*models.Member, error) {
	unlock := lockMembersForSQLite(db, g.ID, m.UserID)
	var (
		updated  *models.Member
		dispatch *levelUpDispatch
	)
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := loadLockedMember(tx, g.ID, m.UserID)
		if err != nil {
			return err
		}
		before, after := applyXpToMember(locked, xp, ignoreCooldown, time.Now())
		if err := updateMemberLevelFields(tx, locked, "xp", "last_xp", "message_count", "last_notified_level"); err != nil {
			return err
		}
		updated = locked
		if before < after {
			dispatch = &levelUpDispatch{
				guildID:   g.ID,
				userID:    locked.UserID,
				channelID: channelID,
				username:  username,
				before:    before,
				after:     after,
				xp:        locked.XP,
			}
		}
		return nil
	})
	unlock()
	if err != nil {
		return m, err
	}

	if dispatch != nil {
		newNotified, err := dispatchLevelUp(db, client, g, dispatch)
		if newNotified != nil {
			updated.LastNotifiedLevel = newNotified
		}
		if err != nil {
			return updated, err
		}
	}
	return updated, nil
}

func levelUp(g *models.Guild, after uint64, client *bot.Client, guildID snowflake.ID, m *models.Member) error {
	rID, ok := g.LevelRole[int(after)]
	if ok {
		if err := client.Rest.AddMemberRole(guildID, m.UserID, rID); err != nil {
			slog.Error("レベルロール付与に失敗", slog.Any("err", err))
			return err
		}
	}

	return nil
}
