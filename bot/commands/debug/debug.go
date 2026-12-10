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

package debug

import (
	"log/slog"
	"slices"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/omit"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
)

func isDebugUser(c *components.Components, userID snowflake.ID) bool {
	if c == nil {
		return false
	}
	return slices.Contains(c.Config().Debug.DebugUsers, userID)
}

func debugUserHandler(fn generic.EventHandler[*events.ApplicationCommandInteractionCreate]) generic.PermissionCommandHandler {
	return generic.CommandHandler(func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
		if !isDebugUser(c, event.User().ID) {
			if err := generic.NoPermissionMessage(event, []generic.Permission{generic.PermissionString("debug")}); err != nil {
				return errors.NewError(err)
			}
			return nil
		}
		return fn(c, event)
	})
}

// Definition returns the static command specification without requiring runtime dependencies.
func Definition() components.CommandDefinition {
	return generic.DefinitionFromCommand(components.CommandCategoryAdmin, buildCommand)
}

func Command(c *components.Components) *generic.Command {
	return buildCommand().SetComponent(c)
}

func buildCommand() *generic.Command {
	return &generic.Command{
		Namespace: "debug",
		Private:   true,
		CommandCreate: []discord.ApplicationCommandCreate{
			discord.SlashCommandCreate{
				Name:        "debug",
				Description: "debug",
				Contexts: []discord.InteractionContextType{
					discord.InteractionContextTypeGuild,
				},
				DefaultMemberPermissions: omit.NewPtr(discord.PermissionAdministrator),
				Options: []discord.ApplicationCommandOption{
					discord.ApplicationCommandOptionSubCommandGroup{
						Name:        "translate",
						Description: "translate",
						Options: []discord.ApplicationCommandOptionSubCommand{
							{
								Name:        "get",
								Description: "get translate",
								Options: []discord.ApplicationCommandOption{
									discord.ApplicationCommandOptionString{
										Name:        "key",
										Description: "translate key",
										Required:    true,
									},
									discord.ApplicationCommandOptionString{
										Name:        "locale",
										Description: "locale",
										Required:    true,
									},
								},
							},
							{
								Name:        "reload",
								Description: "reload translate",
							},
						},
					},
					discord.ApplicationCommandOptionSubCommandGroup{
						Name:        "guild",
						Description: "guild",
						Options: []discord.ApplicationCommandOptionSubCommand{
							{
								Name:        "leave",
								Description: "leave",
								Options: []discord.ApplicationCommandOption{
									discord.ApplicationCommandOptionString{
										Name:        "guild",
										Description: "guild",
										Required:    true,
									},
								},
							},
						},
					},
				},
			},
		},
		CommandHandlers: map[string]generic.PermissionCommandHandler{
			"/debug/translate/get": debugUserHandler(func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
				key := event.SlashCommandInteractionData().String("key")
				locale := discord.Locale(event.SlashCommandInteractionData().String("locale"))
				if err := event.CreateMessage(
					discordutil.NewMessageBuilder().
						SetContent(i18n.TranslateText(locale, key)).
						BuildCreate(),
				); err != nil {
					return errors.NewError(err)
				}
				return nil
			}),
			"/debug/translate/reload": debugUserHandler(func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
				if err := i18n.LoadLocales(c.Config().LocaleDir); err != nil {
					slog.Error("ロケールファイルを読み込めません", "err", err)
					return errors.NewError(err)
				}
				if err := event.CreateMessage(
					discordutil.NewMessageBuilder().
						SetContent("OK").
						BuildCreate(),
				); err != nil {
					return errors.NewError(err)
				}
				return nil
			}),
			"/debug/guild/leave": debugUserHandler(func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
				guildID, err := snowflake.Parse(event.SlashCommandInteractionData().String("guild"))
				if err != nil || guildID == 0 {
					if err := event.CreateMessage(
						discordutil.NewMessageBuilder().
							SetContent("Invalid guild ID").
							SetFlags(discord.MessageFlagEphemeral).
							BuildCreate(),
					); err != nil {
						return errors.NewError(err)
					}
					return nil
				}
				if err := event.Client().Rest.LeaveGuild(guildID); err != nil {
					return errors.NewError(err)
				}
				if err := event.CreateMessage(
					discordutil.NewMessageBuilder().
						SetContent("OK").
						BuildCreate(),
				); err != nil {
					return errors.NewError(err)
				}
				return nil
			}),
		},
	}
}
