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

package permission

import (
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/internal/builtin"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/embeds"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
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
		Namespace: "permission",
		CommandCreate: []discord.ApplicationCommandCreate{
			discord.SlashCommandCreate{
				Name:                     "permission",
				Description:              "Manage member and role permissions",
				DescriptionLocalizations: i18n.TranslateTextMap("components.permission.command.description"),
				Contexts: []discord.InteractionContextType{
					discord.InteractionContextTypeGuild,
				},
				Options: []discord.ApplicationCommandOption{
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "set",
						Description:              "Set a permission for a member or role",
						DescriptionLocalizations: i18n.TranslateTextMap("components.permission.set.command.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionMentionable{
								Name:                     "target",
								Description:              "Target member or role",
								DescriptionLocalizations: i18n.TranslateTextMap("components.permission.command.options.target.description"),
								Required:                 true,
							},
							discord.ApplicationCommandOptionString{
								Name:                     "permission",
								Description:              "Permission node",
								DescriptionLocalizations: i18n.TranslateTextMap("components.permission.command.options.permission.description"),
								Required:                 true,
								MinLength:                new(1),
								MaxLength:                new(100),
							},
							discord.ApplicationCommandOptionBool{
								Name:                     "value",
								Description:              "Allow or deny (default: true)",
								DescriptionLocalizations: i18n.TranslateTextMap("components.permission.set.command.options.value.description"),
							},
						},
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "unset",
						Description:              "Unset a permission for a member or role",
						DescriptionLocalizations: i18n.TranslateTextMap("components.permission.unset.command.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionMentionable{
								Name:                     "target",
								Description:              "Target member or role",
								DescriptionLocalizations: i18n.TranslateTextMap("components.permission.command.options.target.description"),
								Required:                 true,
							},
							discord.ApplicationCommandOptionString{
								Name:                     "permission",
								Description:              "Permission node",
								DescriptionLocalizations: i18n.TranslateTextMap("components.permission.command.options.permission.description"),
								Required:                 true,
								MinLength:                new(1),
								MaxLength:                new(100),
							},
						},
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "check",
						Description:              "Check a permission for a member or role",
						DescriptionLocalizations: i18n.TranslateTextMap("components.permission.check.command.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionMentionable{
								Name:                     "target",
								Description:              "Target member or role",
								DescriptionLocalizations: i18n.TranslateTextMap("components.permission.command.options.target.description"),
								Required:                 true,
							},
							discord.ApplicationCommandOptionString{
								Name:                     "permission",
								Description:              "Permission node",
								DescriptionLocalizations: i18n.TranslateTextMap("components.permission.command.options.permission.description"),
								Required:                 true,
								MinLength:                new(1),
								MaxLength:                new(100),
							},
						},
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "list",
						Description:              "List permissions for a member or role",
						DescriptionLocalizations: i18n.TranslateTextMap("components.permission.list.command.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionMentionable{
								Name:                     "target",
								Description:              "Target member or role",
								DescriptionLocalizations: i18n.TranslateTextMap("components.permission.command.options.target.description"),
								Required:                 true,
							},
						},
					},
				},
			},
		},
		CommandHandlers: map[string]generic.PermissionCommandHandler{
			"/permission/set": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("permission.set"),
				},
				DiscordPerm: discord.PermissionAdministrator,
				CommandHandler: func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
					perm := event.SlashCommandInteractionData().String("permission")
					value, ok := event.SlashCommandInteractionData().OptBool("value")
					if !ok {
						value = true
					}
					var mention string
					if target, ok := event.SlashCommandInteractionData().OptMember("target"); ok {
						if target.User.Bot || target.User.System {
							return errors.NewError(errors.ErrorMessage("errors.invalid.bot.target", event))
						}
						t, err := c.MemberCreate(c.Ctx(), target.User, *event.GuildID())
						if err != nil {
							return errors.NewError(err)
						}
						t.Permission.Set(perm, value)
						if err := c.GormDB().Save(t).Error; err != nil {
							return errors.NewError(err)
						}
						mention = discord.UserMention(t.UserID)
					} else {
						role := event.SlashCommandInteractionData().Role("target")
						g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
						if err != nil {
							return errors.NewError(err)
						}
						p := g.Permissions[role.ID]
						p.Set(perm, value)
						g.Permissions[role.ID] = p
						if err := c.GormDB().Save(g).Error; err != nil {
							return errors.NewError(err)
						}
						mention = discord.RoleMention(role.ID)
					}
					embed := embeds.SetEmbedProperties(
						discord.NewEmbed().
							WithTitle(i18n.TranslateText(event.Locale(), "components.permission.set.message.embed.title")).
							WithDescriptionf("%s```yaml\n%s: %t\n```",
								mention, perm, value,
							),
					)
					if err := event.CreateMessage(
						discordutil.NewMessageBuilder().
							SetEmbeds(embed).
							BuildCreate(),
					); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
			"/permission/unset": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("permission.unset"),
				},
				DiscordPerm: discord.PermissionAdministrator,
				CommandHandler: func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
					var mention string
					perm := event.SlashCommandInteractionData().String("permission")
					if target, ok := event.SlashCommandInteractionData().OptMember("target"); ok {
						if target.User.Bot || target.User.System {
							return errors.NewError(errors.ErrorMessage("errors.invalid.bot.target", event))
						}
						t, err := c.MemberCreate(c.Ctx(), target.User, *event.GuildID())
						if err != nil {
							return errors.NewError(err)
						}
						t.Permission.UnSet(perm)
						if err := c.GormDB().Save(t).Error; err != nil {
							return errors.NewError(err)
						}
						mention = discord.UserMention(t.UserID)
					} else {
						role := event.SlashCommandInteractionData().Role("target")
						g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
						if err != nil {
							return errors.NewError(err)
						}
						p := g.Permissions[role.ID]
						p.UnSet(perm)
						g.Permissions[role.ID] = p
						if err := c.GormDB().Save(g).Error; err != nil {
							return errors.NewError(err)
						}
						mention = discord.RoleMention(role.ID)
					}
					embed := embeds.SetEmbedProperties(
						discord.NewEmbed().
							WithTitle(i18n.TranslateText(event.Locale(), "components.permission.unset.message.embed.title")).
							WithDescriptionf("%s```yaml\n%s\n```",
								mention, perm,
							),
					)
					if err := event.CreateMessage(
						discordutil.NewMessageBuilder().
							SetEmbeds(embed).
							BuildCreate(),
					); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
			"/permission/check": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("permission.check"),
				},
				DiscordPerm: discord.PermissionAdministrator,
				CommandHandler: func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
					g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
					if err != nil {
						return errors.NewError(err)
					}
					var mention string
					var p bool
					perm := event.SlashCommandInteractionData().String("permission")
					if target, ok := event.SlashCommandInteractionData().OptMember("target"); ok {
						if target.User.Bot || target.User.System {
							return errors.NewError(errors.ErrorMessage("errors.invalid.bot.target", event))
						}
						t, err := c.MemberCreate(c.Ctx(), target.User, *event.GuildID())
						if err != nil {
							return errors.NewError(err)
						}
						mention = discord.UserMention(t.UserID)
						p = generic.PermissionCheck(c.Ctx(), c, g, event.Client(), target, *event.GuildID(), []generic.Permission{generic.PermissionString(perm)})
					} else {
						role := event.SlashCommandInteractionData().Role("target")
						mention = discord.RoleMention(role.ID)
						p = generic.RolePermissionCheck(g, *event.GuildID(), event.Client(), []snowflake.ID{role.ID}, []generic.Permission{generic.PermissionString(perm)})
					}
					embed := embeds.SetEmbedProperties(
						discord.NewEmbed().
							WithTitle(i18n.TranslateText(event.Locale(), "components.permission.check.message.embed.title")).
							WithDescriptionf("%s```yaml\n%s: %t\n```",
								mention, perm, p,
							),
					)
					if err := event.CreateMessage(
						discordutil.NewMessageBuilder().
							SetEmbeds(embed).
							BuildCreate(),
					); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
			"/permission/list": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("permission.check"),
				},
				DiscordPerm: discord.PermissionAdministrator,
				CommandHandler: func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
					var str, mention string
					if target, ok := event.SlashCommandInteractionData().OptMember("target"); ok {
						if target.User.Bot || target.User.System {
							return errors.NewError(errors.ErrorMessage("errors.invalid.bot.target", event))
						}
						t, err := c.MemberCreate(c.Ctx(), target.User, *event.GuildID())
						if err != nil {
							return errors.NewError(err)
						}
						mention, str = discord.UserMention(t.UserID), t.Permission.String()
					} else {
						role := event.SlashCommandInteractionData().Role("target")
						g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
						if err != nil {
							return errors.NewError(err)
						}
						mention, str = discord.RoleMention(role.ID), g.Permissions[role.ID].String()
					}
					embed := embeds.SetEmbedProperties(
						discord.NewEmbed().
							WithTitle(i18n.TranslateText(event.Locale(), "components.permission.list.message.embed.title")).
							WithDescriptionf("%s```yaml\n%s```",
								mention,
								builtin.Or(str != "", str, "Empty"),
							),
					)
					if err := event.CreateMessage(
						discordutil.NewMessageBuilder().
							SetEmbeds(embed).
							BuildCreate(),
					); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
		},
	}
}
