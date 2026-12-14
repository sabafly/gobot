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

package role

import (
	"regexp"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/builtin"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/emoji"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
)

// ImportDefinition returns the static command specification without requiring runtime dependencies.
func ImportDefinition() components.CommandDefinition {
	return generic.DefinitionFromCommand(components.CommandCategoryModeration, buildImportCommand)
}

func ImportCommand(c *components.Components) components.Command {
	return buildImportCommand().SetComponent(c)
}

func buildImportCommand() *generic.Command {
	return &generic.Command{
		Namespace: "import-rolepanel",
		CommandCreate: []discord.ApplicationCommandCreate{
			discord.MessageCommandCreate{
				Name:              "import-rolepanel",
				NameLocalizations: i18n.TranslateTextMap("components.role.panel.import.name"),
				Contexts: []discord.InteractionContextType{
					discord.InteractionContextTypeGuild,
				},
			},
		},
		CommandHandlers: map[string]generic.PermissionCommandHandler{
			"m/import-rolepanel": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("role.panel.import"),
				},
				DiscordPerm: discord.PermissionManageRoles,
				CommandHandler: func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
					if !check(event) {
						return errors.NewError(errors.ErrorMessage("errors.unsupported", event))
					}
					checker, err := discordutil.NewRoleHierarchyChecker(event.Client(), *event.GuildID(), event.User().ID, event.Member())
					if err != nil {
						return errors.NewError(errors.ErrorMessage("errors.invalid.self", event))
					}
					message := event.MessageCommandInteractionData().TargetMessage()
					lines := strings.Split(message.Embeds[0].Description, "\n")
					var roles []models.Role
					roleCount := 0
					rejectedCount := 0
					for _, v := range lines {
						if !roleRegexp.MatchString(v) {
							continue
						}
						var emojis []string
						if !emoji.MatchString(v) {
							emojis = append(emojis, discordutil.Number2Emoji(roleCount+1))
						} else {
							emojis = emoji.FindAllString(v)
						}
						componentEmoji := discordutil.ParseComponentEmoji(emojis[0])
						if _, ok := event.Client().Caches.Emoji(*event.GuildID(), componentEmoji.ID); !ok && componentEmoji.ID != 0 {
							componentEmoji = discordutil.ParseComponentEmoji(discordutil.Number2Emoji(roleCount + 1))
						}
						roleID, err := snowflake.Parse(roleIDRegexp.FindString(roleRegexp.FindString(v)))
						if err != nil {
							continue
						}
						role, ok := checker.ResolveRole(roleID)
						if !ok {
							continue
						}
						if !checker.CanAssign(role) {
							rejectedCount++
							continue
						}
						roleCount++
						roles = append(roles, models.Role{
							ID:    role.ID,
							Name:  role.Name,
							Emoji: &componentEmoji,
						})
					}
					if len(roles) < 1 {
						if rejectedCount > 0 {
							return errors.NewError(errors.ErrorMessage("errors.invalid.role", event))
						}
						return errors.NewError(errors.ErrorMessage("errors.unsupported", event))
					}

					g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
					if err != nil {
						return errors.NewError(err)
					}

					panel := models.RolePanel{
						Name:        builtin.Or(message.Embeds[0].Title != "", message.Embeds[0].Title, i18n.TranslateText(event.Locale(), "components.role.panel.default_name", nil)),
						Description: "",
						Roles:       roles,
						GuildID:     g.ID,
					}
					if err := c.GormDB().Create(&panel).Error; err != nil {
						return errors.NewError(err)
					}

					place := models.RolePanelPlaced{
						GuildID:     g.ID,
						ChannelID:   event.Channel().ID(),
						RolePanelID: panel.ID,
						Name:        panel.Name,
						Description: panel.Description,
						Roles:       panel.Roles,
						UpdatedAt:   time.Now(),
					}
					if err := c.GormDB().Create(&place).Error; err != nil {
						return errors.NewError(err)
					}

					if err := event.CreateMessage(
						rpPlaceBaseMenu(&place, event.Locale()).
							SetFlags(discord.MessageFlagEphemeral).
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

var roleRegexp = regexp.MustCompile("<@&([0-9]{18,20})>")
var roleIDRegexp = regexp.MustCompile("[0-9]{18,20}")

func check(event *events.ApplicationCommandInteractionCreate) bool {
	message := event.MessageCommandInteractionData().TargetMessage()
	var wid snowflake.ID
	if message.WebhookID != nil {
		wh, err := event.Client().Rest.GetWebhook(*message.WebhookID)
		if err != nil {
			return false
		} else if wh.Type() == discord.WebhookTypeIncoming && wh.(discord.IncomingWebhook).User.ID == 716496407212589087 {
			wid = message.Author.ID
		}
	}
	switch message.Author.ID {
	case 895912135039803402, 1138119538190340146, 1137367652482957313, 971523089550671953 /*役職パネルv3*/, 682774762837377045 /*役職パネルv2*/, 917780792032251904 /*役職ボット*/, 669817785932578826 /*陽菜*/, 716496407212589087, wid /*RT*/, 718760319207473152 /*SevenBot*/, 832614051514417202 /*Glow-bot*/ :
		if len(message.Embeds) < 1 {
			return false
		}
		lines := strings.Split(message.Embeds[0].Description, "\r")
		validLines := 0
		for _, v := range lines {
			if !roleRegexp.MatchString(v) {
				continue
			}
			validLines++
		}
		return validLines > 0
	default:
		return false
	}
}
