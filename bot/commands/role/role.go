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
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/builtin"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/embeds"
	"github.com/sabafly/gobot/internal/emoji"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/ratelimit"
)

const rolePanelRestConcurrency = 4

// Definition returns the static command specification without requiring runtime dependencies.
func Definition() components.CommandDefinition {
	return generic.DefinitionFromCommand(components.CommandCategoryModeration, buildCommand)
}

func Command(c *components.Components) components.Command {
	return buildCommand().SetComponent(c)
}

func buildCommand() *generic.Command {
	return &generic.Command{
		Namespace: "role",
		CommandCreate: []discord.ApplicationCommandCreate{
			discord.SlashCommandCreate{
				Name:                     "role",
				Description:              "Manage roles and role panels",
				DescriptionLocalizations: i18n.TranslateTextMap("components.role.command.description"),
				Contexts: []discord.InteractionContextType{
					discord.InteractionContextTypeGuild,
				},
				Options: []discord.ApplicationCommandOption{
					discord.ApplicationCommandOptionSubCommandGroup{
						Name:                     "panel",
						Description:              "Manage role panels",
						DescriptionLocalizations: i18n.TranslateTextMap("components.role.panel.command.description"),
						Options: []discord.ApplicationCommandOptionSubCommand{
							{
								Name:                     "create",
								Description:              "create role panel",
								DescriptionLocalizations: i18n.TranslateTextMap("components.role.panel.create.command.description"),
							},
							{
								Name:                     "place",
								Description:              "place role panel",
								DescriptionLocalizations: i18n.TranslateTextMap("components.role.panel.place.command.description"),
								Options: []discord.ApplicationCommandOption{
									discord.ApplicationCommandOptionString{
										Name:                     "panel",
										Description:              "panel name or id",
										NameLocalizations:        i18n.TranslateTextMap("components.role.panel.place.command.options.panel.name"),
										DescriptionLocalizations: i18n.TranslateTextMap("components.role.panel.place.command.options.panel.description"),
										Required:                 true,
										Autocomplete:             true,
									},
								},
							},
							{
								Name:                     "edit",
								Description:              "edit role panel",
								DescriptionLocalizations: i18n.TranslateTextMap("components.role.panel.edit.command.description"),
								Options: []discord.ApplicationCommandOption{
									discord.ApplicationCommandOptionString{
										Name:                     "panel",
										Description:              "panel name or id",
										NameLocalizations:        i18n.TranslateTextMap("components.role.panel.edit.command.options.panel.name"),
										DescriptionLocalizations: i18n.TranslateTextMap("components.role.panel.edit.command.options.panel.description"),
										Required:                 true,
										Autocomplete:             true,
									},
								},
							},
							{
								Name:                     "delete",
								Description:              "delete role panel",
								DescriptionLocalizations: i18n.TranslateTextMap("components.role.panel.delete.command.description"),
								Options: []discord.ApplicationCommandOption{
									discord.ApplicationCommandOptionString{
										Name:                     "panel",
										Description:              "panel name or id",
										NameLocalizations:        i18n.TranslateTextMap("components.role.panel.delete.command.options.panel.name"),
										DescriptionLocalizations: i18n.TranslateTextMap("components.role.panel.delete.command.options.panel.description"),
										Required:                 true,
										Autocomplete:             true,
									},
								},
							},
						},
					},
				},
			},
		},
		CommandHandlers: map[string]generic.PermissionCommandHandler{
			"/role/panel/create": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("role.panel.create"),
				},
				DiscordPerm: discord.PermissionManageRoles,
				CommandHandler: func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
					if err := event.Modal(
						discordutil.NewModalCreateBuilder().
							SetTitle(i18n.TranslateText(event.Locale(), "components.role.panel.create.modal.title", nil)).
							SetCustomID("role:panel_create_modal").
							SetComponents(
								discord.NewLabel(i18n.TranslateText(event.Locale(), "components.role.panel.create.modal.input.1.label", nil),
									discord.TextInputComponent{
										CustomID:  "name",
										Style:     discord.TextInputStyleShort,
										MinLength: new(1),
										MaxLength: 32,
										Required:  true,
										Value:     i18n.TranslateText(event.Locale(), "components.role.panel.default_name", nil),
									}),
								discord.NewLabel(i18n.TranslateText(event.Locale(), "components.role.panel.create.modal.input.2.label", nil),
									discord.TextInputComponent{
										CustomID:  "description",
										Style:     discord.TextInputStyleParagraph,
										MaxLength: 140,
									},
								),
							).
							Build(),
					); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
			"/role/panel/edit": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("role.panel.edit"),
				},
				DiscordPerm: discord.PermissionManageRoles,
				CommandHandler: func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
					g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
					if err != nil {
						return errors.NewError(err)
					}
					panelID, err := uuid.Parse(event.SlashCommandInteractionData().String("panel"))
					if err != nil {
						return errors.NewError(err)
					}
					var rolePanel models.RolePanel
					if err := c.GormDB().Where("id = ? AND guild_id = ?", panelID, g.ID).First(&rolePanel).Error; err != nil {
						return errors.NewError(errors.ErrorMessage("errors.not_exist", event))
					}
					// if err := c.GormDB().Exec("DELETE FROM role_panel_edits WHERE parent_id = ?", rolePanel.ID).Error; err != nil {
					if err := c.GormDB().Where("parent_id = ?", rolePanel.ID).Delete(&models.RolePanelEdit{}).Error; err != nil {
						return errors.NewError(err)
					}
					var removeRoles []snowflake.ID
					var discordRoles []discord.Role
					for _, r := range rolePanel.Roles {
						if discordRoles == nil {
							discordRoles, err = event.Client().Rest.GetRoles(*event.GuildID())
							if err != nil {
								return errors.NewError(err)
							}
						}
						if !slices.ContainsFunc(discordRoles, func(role discord.Role) bool { return role.ID == r.ID }) {
							removeRoles = append(removeRoles, r.ID)
						}
					}
					for _, id := range removeRoles {
						rolePanel.Roles = slices.DeleteFunc(rolePanel.Roles, func(r models.Role) bool { return r.ID == id })
					}
					edit := models.RolePanelEdit{ID: uuid.New(), GuildID: g.ID, ParentID: rolePanel.ID, ChannelID: event.Channel().ID()}
					if err := c.GormDB().Create(&edit).Error; err != nil {
						return errors.NewError(err)
					}
					rolePanel.UpdatedAt = time.Now()
					if err := c.GormDB().Save(&rolePanel).Error; err != nil {
						return errors.NewError(err)
					}
					edit.Parent = rolePanel
					builder, err := rpEditBaseMessage(c, &rolePanel, &edit, event.Locale())
					if err != nil {
						return errors.NewError(err)
					}
					builder.SetFlags(discord.MessageFlagEphemeral)
					if err := event.CreateMessage(builder.BuildCreate()); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
			"/role/panel/place": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("role.panel.place"),
				},
				DiscordPerm: discord.PermissionManageRoles,
				CommandHandler: func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
					g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
					if err != nil {
						return errors.NewError(err)
					}
					panelID, err := uuid.Parse(event.SlashCommandInteractionData().String("panel"))
					if err != nil {
						return errors.NewError(err)
					}
					place, err := createPanelPlace(c.Ctx(), c, panelID, event.Channel().ID(), g)
					if err != nil {
						return errors.NewError(errors.ErrorMessage("errors.not_exist", event))
					}
					builder := rpPlaceBaseMenu(place, event.Locale())
					builder.SetFlags(discord.MessageFlagEphemeral)
					if err := event.CreateMessage(builder.BuildCreate()); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
			"/role/panel/delete": generic.PCommandHandler{
				Permission: []generic.Permission{
					generic.PermissionString("role.panel.delete"),
				},
				DiscordPerm: discord.PermissionManageRoles,
				CommandHandler: func(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
					g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
					if err != nil {
						return errors.NewError(err)
					}
					panelID, err := uuid.Parse(event.SlashCommandInteractionData().String("panel"))
					if err != nil {
						return errors.NewError(err)
					}
					var panel models.RolePanel
					if err := c.GormDB().Where("id = ? AND guild_id = ?", panelID, g.ID).First(&panel).Error; err != nil {
						return errors.NewError(errors.ErrorMessage("errors.not_exist", event))
					}
					if err := event.DeferCreateMessage(false); err != nil {
						return errors.NewError(err)
					}

					var places []models.RolePanelPlaced
					if err := c.GormDB().Transaction(func(tx *gorm.DB) error {
						if err := tx.Where("role_panel_id = ?", panel.ID).Find(&places).Error; err != nil {
							return err
						}
						if err := tx.Where("role_panel_id = ?", panel.ID).Delete(&models.RolePanelPlaced{}).Error; err != nil {
							return err
						}
						if err := tx.Where("parent_id = ?", panel.ID).Delete(&models.RolePanelEdit{}).Error; err != nil {
							return err
						}
						if err := tx.Delete(&panel).Error; err != nil {
							return err
						}
						return nil
					}); err != nil {
						return errors.NewError(err)
					}

					var eg errgroup.Group
					eg.SetLimit(rolePanelRestConcurrency)
					for _, place := range places {
						if place.MessageID == nil {
							continue
						}
						channelID, messageID := place.ChannelID, *place.MessageID
						eg.Go(func() error {
							if err := event.Client().Rest.DeleteMessage(channelID, messageID); err != nil {
								if isDiscordNotFoundError(err) {
									slog.Debug("Placed role panel message or channel already deleted", "panel_id", panel.ID, "channel_id", channelID, "message_id", messageID)
									return nil
								}
								slog.Error("Failed to delete message", "error", err, "panel_id", panel.ID, "channel_id", channelID, "message_id", messageID)
							}
							return nil
						})
					}
					_ = eg.Wait()

					builder := discordutil.NewMessageBuilder()
					builder.SetEmbeds(
						embeds.SetEmbedProperties(
							discord.NewEmbed().
								WithTitle(i18n.TranslateText(event.Locale(), "components.role.panel.delete.message.embed.title", nil)).
								WithDescription(i18n.TranslateText(event.Locale(), "components.role.panel.delete.message.embed.description", map[string]any{"role_panel": panel.Name})),
						))
					if _, err := event.Client().Rest.UpdateInteractionResponse(event.ApplicationID(), event.Token(), builder.BuildUpdate()); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
		},
		AutocompleteHandlers: map[string]generic.PermissionAutocompleteHandler{
			"/role/panel/place:panel":  generic.PAutocompleteHandler{Permission: []generic.Permission{generic.PermissionString("role.panel.place")}, DiscordPerm: discord.PermissionManageRoles, AutocompleteHandler: panelAutocomplete},
			"/role/panel/edit:panel":   generic.PAutocompleteHandler{Permission: []generic.Permission{generic.PermissionString("role.panel.edit")}, DiscordPerm: discord.PermissionManageRoles, AutocompleteHandler: panelAutocomplete},
			"/role/panel/delete:panel": generic.PAutocompleteHandler{Permission: []generic.Permission{generic.PermissionString("role.panel.delete")}, DiscordPerm: discord.PermissionManageRoles, AutocompleteHandler: panelAutocomplete},
		},
		ModalHandlers: map[string]generic.PermissionModalHandler{
			"role:panel_create_modal": generic.PModalHandler{
				Permission: []generic.Permission{
					generic.PermissionString("role.panel.create"),
				},
				DiscordPerm: discord.PermissionManageRoles,
				ModalHandler: func(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
					g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
					if err != nil {
						return errors.NewError(err)
					}
					rolePanel := models.RolePanel{ID: uuid.New(), Name: event.Data.Text("name"), Description: event.Data.Text("description"), GuildID: g.ID}
					if err := c.GormDB().Create(&rolePanel).Error; err != nil {
						return errors.NewError(err)
					}
					edit := models.RolePanelEdit{ID: uuid.New(), GuildID: g.ID, ParentID: rolePanel.ID, ChannelID: event.Channel().ID()}
					if err := c.GormDB().Create(&edit).Error; err != nil {
						return errors.NewError(err)
					}
					edit.Parent = rolePanel
					initialize(&edit, &rolePanel)
					builder, err := rpEditBaseMessage(c, &rolePanel, &edit, event.Locale())
					if err != nil {
						return errors.NewError(err)
					}
					builder.SetFlags(discord.MessageFlagEphemeral)
					if err := event.CreateMessage(builder.BuildCreate()); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
			"role:panel_edit_modal": generic.PModalHandler{
				Permission: []generic.Permission{
					generic.PermissionString("role.panel.edit"),
				},
				DiscordPerm: discord.PermissionManageRoles,
				ModalHandler: func(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
					args := strings.Split(event.Data.CustomID, ":")
					action := args[2]
					editID, err := uuid.Parse(args[3])
					if err != nil {
						return errors.NewError(errors.ErrorMessage("errors.timeout", event))
					}
					g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
					if err != nil {
						return errors.NewError(err)
					}
					var edit models.RolePanelEdit
					if err := c.GormDB().Where("id = ? AND guild_id = ?", editID, g.ID).First(&edit).Error; err != nil {
						return errors.NewError(errors.ErrorMessage("errors.timeout", event))
					}
					var panel models.RolePanel
					if err := c.GormDB().Where("id = ?", edit.ParentID).First(&panel).Error; err != nil {
						return errors.NewError(err)
					}
					initialize(&edit, &panel)
					switch action {
					case "change_name":
						name := event.Data.Text("name")
						edit.Modified, edit.Name = true, &name
					case "change_description":
						desc := event.Data.Text("description")
						edit.Modified, edit.Description = true, &desc
					case "set_display_name":
						if edit.SelectedRole != nil {
							idx := slices.IndexFunc(edit.Roles, func(r models.Role) bool { return r.ID == *edit.SelectedRole })
							if idx != -1 {
								edit.Roles[idx].Name, edit.Modified = event.Data.Text("display_name"), true
							}
						}
					}
					c.GormDB().Save(&edit)
					builder, err := rpEditBaseMessage(c, &panel, &edit, event.Locale())
					if err != nil {
						return errors.NewError(err)
					}
					builder.SetFlags(discord.MessageFlagEphemeral)
					if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
		},
		ComponentHandlers: map[string]generic.PermissionComponentHandler{
			"role:panel_edit_component": generic.PComponentHandler{
				Permission: []generic.Permission{
					generic.PermissionString("role.panel.edit"),
				},
				DiscordPerm: discord.PermissionManageRoles,
				ComponentHandler: func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
					args := strings.Split(event.Data.CustomID(), ":")
					action := args[2]
					editID, err := uuid.Parse(args[3])
					if err != nil {
						return errors.NewError(errors.ErrorMessage("errors.invalid_argument", event))
					}
					g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
					if err != nil {
						return errors.NewError(err)
					}
					var edit models.RolePanelEdit
					if err := c.GormDB().Where("id = ? AND guild_id = ?", editID, g.ID).First(&edit).Error; err != nil {
						return errors.NewError(errors.ErrorMessage("errors.timeout", event))
					}
					var panel models.RolePanel
					if err := c.GormDB().Where("id = ?", edit.ParentID).First(&panel).Error; err != nil {
						return errors.NewError(err)
					}
					initialize(&edit, &panel)
					switch action {
					case "change_name", "change_description":
						nameVal, descVal := "", ""
						if edit.Name != nil {
							nameVal = *edit.Name
						}
						if edit.Description != nil {
							descVal = *edit.Description
						}
						titleKey := "components.role.panel.edit.action.change_description.title"
						if action == "change_name" {
							titleKey = "components.role.panel.edit.action.change_name.title"
						}
						modal := discordutil.NewModalCreateBuilder().SetTitle(i18n.TranslateText(event.Locale(), titleKey, nil)).SetCustomID(fmt.Sprintf("role:panel_edit_modal:%s:%s", action, edit.ID)).SetComponents(builtin.Or(action == "change_name", discord.NewLabel(i18n.TranslateText(event.Locale(), "components.role.panel.edit.change_name.modal.input.name.label", nil), discord.TextInputComponent{CustomID: "name", Style: discord.TextInputStyleShort, MinLength: new(1), MaxLength: 32, Required: true, Value: nameVal}), discord.NewLabel(i18n.TranslateText(event.Locale(), "components.role.panel.edit.change_description.modal.input.description.label", nil), discord.TextInputComponent{CustomID: "description", Style: discord.TextInputStyleParagraph, MaxLength: 140, Value: descVal}))).Build()
						if err := event.Modal(modal); err != nil {
							return errors.NewError(err)
						}
					case "modify_roles":
						builder := rpEditModifyRolesMessage(&edit, event.Locale())
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					case "base_menu":
						builder, err := rpEditBaseMessage(c, &panel, &edit, event.Locale())
						if err != nil {
							return errors.NewError(err)
						}
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					case "add_role":
						selectedRoles := event.RoleSelectMenuInteractionData().Resolved.Roles
						checker, err := discordutil.NewRoleHierarchyChecker(event.Client(), *event.GuildID(), event.User().ID, event.Member())
						if err != nil {
							return errors.NewError(errors.ErrorMessage("errors.invalid.self", event))
						}
						var deletedRole []snowflake.ID
						var rolesToAdd []models.Role
						for i, r := range selectedRoles {
							if slices.ContainsFunc(edit.Roles, func(r1 models.Role) bool { return r1.ID == r.ID }) {
								continue
							}
							if !checker.CanAssign(r) {
								delete(selectedRoles, i)
								deletedRole = append(deletedRole, i)
								continue
							}
							rolesToAdd = append(rolesToAdd, models.Role{ID: r.ID, Name: r.Name})
						}
						if len(deletedRole) > 0 {
							var s strings.Builder
							for _, id := range deletedRole {
								fmt.Fprintf(&s, "- %s\r", discord.RoleMention(id))
							}
							embed := discord.NewEmbed().WithTitle(i18n.TranslateText(event.Locale(), "components.role.panel.edit.add_role.deleted_role.embed.title", nil)).WithDescriptionf("%s\n"+s.String(), i18n.TranslateText(event.Locale(), "components.role.panel.edit.add_role.deleted_role.embed.description", nil))
							if err := event.CreateMessage(discordutil.NewMessageBuilder().
								SetEmbeds(embeds.SetEmbedProperties(embed)).
								SetFlags(discord.MessageFlagEphemeral).
								BuildCreate()); err != nil {
								return errors.NewError(err)
							}
							return nil
						}
						edit.Roles = append(edit.Roles, rolesToAdd...)
						edit.Roles = slices.DeleteFunc(edit.Roles, func(r models.Role) bool { _, ok := selectedRoles[r.ID]; return !ok })
						edit.Modified = true
						c.GormDB().Save(&edit)
						builder, err := rpEditBaseMessage(c, &panel, &edit, event.Locale())
						if err != nil {
							return errors.NewError(err)
						}
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					case "select_role":
						var id *snowflake.ID
						if values := event.StringSelectMenuInteractionData().Values; len(values) > 0 {
							id = new(snowflake.MustParse(values[0]))
						}
						edit.SelectedRole = id
						c.GormDB().Save(&edit)
						builder, err := rpEditBaseMessage(c, &panel, &edit, event.Locale())
						if err != nil {
							return errors.NewError(err)
						}
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					case "delete":
						if edit.SelectedRole != nil {
							edit.Roles = slices.DeleteFunc(edit.Roles, func(r models.Role) bool { return r.ID == *edit.SelectedRole })
							edit.Modified = true
							c.GormDB().Save(&edit)
						}
						builder, err := rpEditBaseMessage(c, &panel, &edit, event.Locale())
						if err != nil {
							return errors.NewError(err)
						}
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					case "move_up", "move_down":
						if edit.SelectedRole != nil {
							idx := slices.IndexFunc(edit.Roles, func(r models.Role) bool { return r.ID == *edit.SelectedRole })
							mv := builtin.Or(action == "move_up", -1, 1)
							if idx+mv >= 0 && idx+mv < len(edit.Roles) {
								edit.Roles[idx+mv], edit.Roles[idx], edit.Modified = edit.Roles[idx], edit.Roles[idx+mv], true
								c.GormDB().Save(&edit)
							}
						}
						builder, err := rpEditBaseMessage(c, &panel, &edit, event.Locale())
						if err != nil {
							return errors.NewError(err)
						}
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					case "set_display_name":
						if edit.SelectedRole != nil {
							idx := slices.IndexFunc(edit.Roles, func(r models.Role) bool { return r.ID == *edit.SelectedRole })
							if idx != -1 {
								modal := discordutil.NewModalCreateBuilder().SetTitle(i18n.TranslateText(event.Locale(), "components.role.panel.edit.set_display.name.modal.title", nil)).SetCustomID(fmt.Sprintf("role:panel_edit_modal:set_display_name:%s", edit.ID)).SetComponents(discord.NewLabel(i18n.TranslateText(event.Locale(), "components.role.panel.edit.set_display.name.modal.input.display_name.label", nil), discord.TextInputComponent{CustomID: "display_name", Style: discord.TextInputStyleShort, MinLength: new(1), MaxLength: 100, Required: true, Value: edit.Roles[idx].Name})).Build()
								if err := event.Modal(modal); err != nil {
									return errors.NewError(err)
								}
							}
						}
					case "set_emoji":
						if edit.SelectedRole != nil {
							token := event.Token()
							edit.EmojiAuthor = new(event.User().ID)
							edit.Token = &token
							c.GormDB().Save(&edit)
						}
						builder := rpEditSetEmojiMessage(&edit, event.Locale())
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					case "cancel_emoji", "reset_emoji":
						edit.EmojiAuthor, edit.Token = nil, nil
						if action == "reset_emoji" && edit.SelectedRole != nil {
							idx := slices.IndexFunc(edit.Roles, func(r models.Role) bool { return r.ID == *edit.SelectedRole })
							if idx != -1 {
								edit.Roles[idx].Emoji, edit.Modified = nil, true
							}
						}
						if err := c.GormDB().Save(&edit).Error; err != nil {
							return errors.NewError(err)
						}
						builder, err := rpEditBaseMessage(c, &panel, &edit, event.Locale())
						if err != nil {
							return errors.NewError(err)
						}
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					case "save_change":
						edit.Modified = false
						if err := c.GormDB().Save(&edit).Error; err != nil {
							return errors.NewError(err)
						}
						if edit.Name != nil {
							panel.Name = *edit.Name
						}
						if edit.Description != nil {
							panel.Description = *edit.Description
						}
						panel.UpdatedAt = time.Now()
						if edit.Roles != nil {
							panel.Roles = edit.Roles
						}
						if err := c.GormDB().Save(&panel).Error; err != nil {
							return errors.NewError(err)
						}
						builder, err := rpEditBaseMessage(c, &panel, &edit, event.Locale())
						if err != nil {
							return errors.NewError(err)
						}
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					case "apply_change":
						if len(panel.Roles) < 1 {
							return errors.NewError(errors.ErrorMessage("errors.ratelimited", event))
						}
						var ok bool
						if err := c.GormDB().Transaction(func(tx *gorm.DB) error {
							var guild models.Guild
							if err := database.LockForUpdate(tx).Where("id = ?", g.ID).First(&guild).Error; err != nil {
								return err
							}
							guild.RolePanelEditTimes, ok = ratelimit.CheckLimit(guild.RolePanelEditTimes, []ratelimit.Rule{{Limit: 3, Unit: time.Minute * 10}, {Limit: 5, Unit: time.Minute * 30}})
							if !ok {
								return nil
							}
							return tx.Model(&models.Guild{}).
								Where("id = ?", g.ID).
								Select("role_panel_edit_times").
								Updates(&models.Guild{RolePanelEditTimes: guild.RolePanelEditTimes}).Error
						}); err != nil {
							return errors.NewError(err)
						}
						if !ok {
							return errors.NewError(errors.ErrorMessage("errors.ratelimited", event))
						}
						panel.AppliedAt = time.Now()
						c.GormDB().Save(&panel)
						c.GormDB().Where("(message_id IS NULL OR type = '') AND guild_id = ?", g.ID).Delete(&models.RolePanelPlaced{})
						go updateRolePanel(context.Background(), &panel, event.Locale(), event.Client(), true, c)
						builder, err := rpEditBaseMessage(c, &panel, &edit, event.Locale())
						if err != nil {
							return errors.NewError(err)
						}
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					case "place":
						place, err := createPanelPlace(c.Ctx(), c, panel.ID, event.Channel().ID(), g)
						if err != nil {
							return errors.NewError(errors.ErrorMessage("errors.not_exist", event))
						}
						builder := rpPlaceBaseMenu(place, event.Locale())
						builder.SetFlags(discord.MessageFlagEphemeral)
						if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
					}
					return nil
				},
			},
			"role:panel_place_component": generic.PComponentHandler{
				Permission: []generic.Permission{
					generic.PermissionString("role.panel.place"),
				},
				DiscordPerm: discord.PermissionManageRoles,
				ComponentHandler: func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
					args := strings.Split(event.Data.CustomID(), ":")
					action, placeID := args[2], uuid.MustParse(args[3])
					g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
					if err != nil {
						return errors.NewError(err)
					}
					var place models.RolePanelPlaced
					if err := c.GormDB().Where("id = ? AND guild_id = ?", placeID, g.ID).First(&place).Error; err != nil {
						return errors.NewError(errors.ErrorMessage("errors.timeout", event))
					}
					var panel models.RolePanel
					if err := c.GormDB().Where("id = ?", place.RolePanelID).First(&panel).Error; err != nil {
						return errors.NewError(err)
					}
					switch action {
					case "type":
						place.Type = event.StringSelectMenuInteractionData().Values[0]
					case "button_type":
						var t = discord.ButtonStylePrimary
						switch event.StringSelectMenuInteractionData().Values[0] {
						case "green":
							t = discord.ButtonStyleSuccess
						case "blue":
							t = discord.ButtonStylePrimary
						case "red":
							t = discord.ButtonStyleDanger
						case "gray":
							t = discord.ButtonStyleSecondary
						}
						place.ButtonType = t
					case "show_name":
						place.ShowName = !place.ShowName
					case "folding_select_menu":
						place.FoldingSelectMenu = !place.FoldingSelectMenu
					case "hide_notice":
						place.HideNotice = !place.HideNotice
					case "use_display_name":
						place.UseDisplayName = !place.UseDisplayName
					case "create":
						if len(panel.Roles) < 1 {
							return errors.NewError(errors.ErrorMessage("errors.not_exist", event))
						}
						if err := event.DeferUpdateMessage(); err != nil {
							return errors.NewError(err)
						}
						if err := rolePanelPlace(c.Ctx(), &place, event.Locale(), event.Client(), true, c); err != nil {
							return errors.NewError(err)
						}
						embed := discord.NewEmbed().WithTitle(i18n.TranslateText(event.Locale(), "components.role.panel.create.message", nil)).WithDescription(i18n.TranslateText(event.Locale(), "components.role.panel.create.description", nil))
						if _, err := event.Client().Rest.UpdateInteractionResponse(event.ApplicationID(), event.Token(), discordutil.NewMessageBuilder().
							SetEmbeds(embeds.SetEmbedProperties(embed)).
							BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
						return nil
					}
					c.GormDB().Save(&place)
					builder := rpPlaceBaseMenu(&place, event.Locale())
					builder.SetFlags(discord.MessageFlagEphemeral)
					if err := event.UpdateMessage(builder.BuildUpdate()); err != nil {
						return errors.NewError(err)
					}
					return nil
				},
			},
			"role:panel_use": generic.ComponentHandler(func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
				args := strings.Split(event.Data.CustomID(), ":")
				action, placeID := args[2], uuid.MustParse(args[3])
				g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
				if err != nil {
					return errors.NewError(err)
				}
				var place models.RolePanelPlaced
				if err := c.GormDB().Where("id = ? AND guild_id = ?", placeID, g.ID).First(&place).Error; err != nil {
					_ = event.Client().Rest.DeleteMessage(event.Channel().ID(), event.Message.ID)
					return errors.NewError(errors.ErrorMessage("errors.deleted", event))
				}
				switch action {
				case "button":
					roleID := snowflake.MustParse(args[4])
					if !slices.ContainsFunc(place.Roles, func(r models.Role) bool { return r.ID == roleID }) {
						if err := event.UpdateMessage(rpPlacedMessage(&place, event.Locale()).BuildUpdate()); err != nil {
							return errors.NewError(err)
						}
						return nil
					}
					if _, ok := event.Client().Caches.Role(*event.GuildID(), roleID); !ok {
						_ = event.DeferUpdateMessage()
						return nil
					}
					contain := slices.Contains(event.Member().RoleIDs, roleID)
					reason := rest.WithReason(fmt.Sprintf("Role Panel \"%s\" (%s)", place.Name, place.ID))
					if contain {
						if err := event.Client().Rest.RemoveMemberRole(g.ID, event.User().ID, roleID, reason); err != nil {
							return errors.NewError(errors.ErrorMessage("errors.fail.role.panel", event))
						}
					} else {
						if err := event.Client().Rest.AddMemberRole(g.ID, event.User().ID, roleID, reason); err != nil {
							return errors.NewError(errors.ErrorMessage("errors.fail.role.panel", event))
						}
					}
					useTitleKey := "components.role.panel.use.removed"
					useDescKey := "components.role.panel.use.removed.description"
					if !contain {
						useTitleKey = "components.role.panel.use.added"
						useDescKey = "components.role.panel.use.added.description"
					}
					embed := discord.NewEmbed().WithTitle(i18n.TranslateText(event.Locale(), useTitleKey, nil)).WithDescription(i18n.TranslateText(event.Locale(), useDescKey, map[string]any{"role": discord.RoleMention(roleID)}))
					if err := event.CreateMessage(discordutil.NewMessageBuilder().
						SetEmbeds(embeds.SetEmbedProperties(embed)).
						SetFlags(discord.MessageFlagEphemeral).
						BuildCreate()); err != nil {
						return errors.NewError(err)
					}
				case "select_menu_fold":
					options := make([]discord.StringSelectMenuOption, len(place.Roles))
					for i, role := range place.Roles {
						emojiVal := role.Emoji
						if emojiVal == nil {
							emojiVal = &discord.ComponentEmoji{Name: discordutil.Index2Emoji(i)}
						}
						options[i] = discord.StringSelectMenuOption{Label: role.Name, Value: role.ID.String(), Emoji: emojiVal, Default: slices.Contains(event.Member().RoleIDs, role.ID)}
					}
					if err := event.CreateMessage(discordutil.NewMessageBuilder().SetComponents(discord.NewActionRow(discord.StringSelectMenuComponent{CustomID: fmt.Sprintf("role:panel_use:select_menu:%s", place.ID.String()), Placeholder: i18n.TranslateText(event.Locale(), "components.role.panel.components.select_menu.placeholder", nil), MinValues: new(0), MaxValues: len(place.Roles), Options: options})).SetFlags(discord.MessageFlagEphemeral).BuildCreate()); err != nil {
						return errors.NewError(err)
					}
				case "select_menu":
					if err := event.DeferCreateMessage(true); err != nil {
						return errors.NewError(err)
					}
					var selectedRoles []snowflake.ID
					for _, v := range event.StringSelectMenuInteractionData().Values {
						selectedRoles = append(selectedRoles, snowflake.MustParse(v))
					}
					type roleUpdateOutcome uint8
					const (
						roleOutcomeNone roleUpdateOutcome = iota
						roleOutcomeAdded
						roleOutcomeUnchanged
						roleOutcomeRemoved
						roleOutcomeFailed
					)
					outcomes := make([]roleUpdateOutcome, len(place.Roles))
					guildID := *event.GuildID()
					userID := event.User().ID
					reason := rest.WithReason(fmt.Sprintf("Role Panel \"%s\" (%s)", place.Name, place.ID))
					var eg errgroup.Group
					eg.SetLimit(rolePanelRestConcurrency)
					for i, role := range place.Roles {
						hasRole := slices.Contains(event.Member().RoleIDs, role.ID)
						if slices.Contains(selectedRoles, role.ID) {
							if hasRole {
								outcomes[i] = roleOutcomeUnchanged
							} else if _, ok := event.Client().Caches.Role(guildID, role.ID); ok {
								idx, roleID := i, role.ID
								eg.Go(func() error {
									if err := event.Client().Rest.AddMemberRole(guildID, userID, roleID, reason); err != nil {
										slog.Warn("Failed to add member role", "error", err, "guild_id", guildID, "user_id", userID, "role_id", roleID, "place_id", place.ID)
										outcomes[idx] = roleOutcomeFailed
									} else {
										outcomes[idx] = roleOutcomeAdded
									}
									return nil
								})
							}
						} else if hasRole {
							if _, ok := event.Client().Caches.Role(guildID, role.ID); ok {
								idx, roleID := i, role.ID
								eg.Go(func() error {
									if err := event.Client().Rest.RemoveMemberRole(guildID, userID, roleID, reason); err != nil {
										slog.Warn("Failed to remove member role", "error", err, "guild_id", guildID, "user_id", userID, "role_id", roleID, "place_id", place.ID)
										outcomes[idx] = roleOutcomeFailed
									} else {
										outcomes[idx] = roleOutcomeRemoved
									}
									return nil
								})
							}
						}
					}
					_ = eg.Wait()

					var addRoles, removedRoles, unchangedRole, failedRoles []snowflake.ID
					for i, role := range place.Roles {
						switch outcomes[i] {
						case roleOutcomeAdded:
							addRoles = append(addRoles, role.ID)
						case roleOutcomeUnchanged:
							unchangedRole = append(unchangedRole, role.ID)
						case roleOutcomeRemoved:
							removedRoles = append(removedRoles, role.ID)
						case roleOutcomeFailed:
							failedRoles = append(failedRoles, role.ID)
						}
					}
					embed := discord.NewEmbed().WithTitle(i18n.TranslateText(event.Locale(), "components.role.panel.use.changed", nil))
					var fields []discord.EmbedField
					if len(addRoles) > 0 {
						var s strings.Builder
						for _, id := range addRoles {
							fmt.Fprintf(&s, "%s\n", discord.RoleMention(id))
						}
						fields = append(fields, discord.EmbedField{Name: i18n.TranslateText(event.Locale(), "components.role.panel.use.changed.add", nil), Value: s.String()})
					}
					if len(unchangedRole) > 0 {
						var s strings.Builder
						for _, id := range unchangedRole {
							fmt.Fprintf(&s, "%s\n", discord.RoleMention(id))
						}
						fields = append(fields, discord.EmbedField{Name: i18n.TranslateText(event.Locale(), "components.role.panel.use.changed.unchanged", nil), Value: s.String()})
					}
					if len(removedRoles) > 0 {
						var s strings.Builder
						for _, id := range removedRoles {
							fmt.Fprintf(&s, "%s\n", discord.RoleMention(id))
						}
						fields = append(fields, discord.EmbedField{Name: i18n.TranslateText(event.Locale(), "components.role.panel.use.changed.remove", nil), Value: s.String()})
					}
					if len(failedRoles) > 0 {
						var s strings.Builder
						for _, id := range failedRoles {
							fmt.Fprintf(&s, "%s\n", discord.RoleMention(id))
						}
						fields = append(fields, discord.EmbedField{Name: i18n.TranslateText(event.Locale(), "components.role.panel.use.changed.failed", nil), Value: s.String()})
					}
					if len(fields) > 0 {
						embed = embed.WithFields(fields...)
					}
					builder := discordutil.NewMessageBuilder().SetEmbeds(embeds.SetEmbedProperties(embed)).SetFlags(discord.MessageFlagEphemeral)
					if _, err := event.Client().Rest.UpdateInteractionResponse(event.ApplicationID(), event.Token(), builder.BuildUpdate()); err != nil {
						return errors.NewError(err)
					}
				}
				return nil
			}),
		},
		EventHandler: func(c *components.Components, event bot.Event) errors.Error {
			switch event := event.(type) {
			case *events.GuildMessageCreate:
				if event.Message.Author.Bot || event.Message.Author.System {
					return nil
				}
				if !emoji.MatchString(event.Message.Content) {
					return nil
				}
				var edits []models.RolePanelEdit
				c.GormDB().Where("channel_id = ? AND emoji_author = ? AND token IS NOT NULL", event.ChannelID, event.Message.Author.ID).Find(&edits)
				if len(edits) == 0 {
					return nil
				}
				emojis := emoji.FindAllString(event.Message.Content)
				if len(emojis) < 1 {
					return nil
				}
				componentEmoji := discordutil.ParseComponentEmoji(emojis[0])
				var u *models.User
				for _, edit := range edits {
					if edit.Token == nil {
						continue
					}
					token := *edit.Token
					var panel models.RolePanel
					if err := c.GormDB().Where("id = ?", edit.ParentID).First(&panel).Error; err != nil {
						continue
					}
					if u == nil {
						var err error
						u, err = c.UserCreate(c.Ctx(), event.Message.Author)
						if err != nil {
							return errors.NewError(err)
						}
					}
					initialize(&edit, &panel)
					if edit.SelectedRole != nil {
						idx := slices.IndexFunc(edit.Roles, func(r models.Role) bool { return r.ID == *edit.SelectedRole })
						if idx != -1 {
							edit.Roles[idx].Emoji, edit.EmojiAuthor, edit.Token, edit.Modified = &componentEmoji, nil, nil, true
							c.GormDB().Save(&edit)
						}
					}
					_ = event.Client().Rest.AddReaction(event.ChannelID, event.MessageID, "✅")
					builder, err := rpEditBaseMessage(c, &panel, &edit, u.Locale)
					if err == nil {
						_, _ = event.Client().Rest.UpdateInteractionResponse(event.Client().ApplicationID, token, builder.SetFlags(discord.MessageFlagEphemeral).BuildUpdate())
					}
				}
			case *events.GuildMessageDelete:
				g, err := c.GuildCreateID(c.Ctx(), event.GuildID)
				if err != nil {
					return errors.NewError(err)
				}
				if err := c.GormDB().Where("guild_id = ? AND channel_id = ? AND message_id = ?", g.ID, event.ChannelID, event.MessageID).Delete(&models.RolePanelPlaced{}).Error; err != nil {
					return errors.NewError(err)
				}
			case *events.GuildMessageReactionAdd:
				if event.Member.User.Bot || event.Member.User.System {
					return nil
				}
				var place models.RolePanelPlaced
				if err := c.GormDB().Where("channel_id = ? AND message_id = ?", event.ChannelID, event.MessageID).First(&place).Error; err != nil {
					return nil
				}
				_ = event.Client().Rest.RemoveUserReaction(event.ChannelID, event.MessageID, event.Emoji.Reaction(), event.UserID)
				var u *models.User
				getUser := func() (*models.User, error) {
					if u != nil {
						return u, nil
					}
					var err error
					u, err = c.UserCreate(c.Ctx(), event.Member.User)
					return u, err
				}
				for i, role := range place.Roles {
					emojiVal := role.Emoji
					if emojiVal == nil {
						emojiVal = &discord.ComponentEmoji{Name: discordutil.Index2Emoji(i)}
					}
					if event.Emoji.Reaction() != discordutil.ReactionComponentEmoji(*emojiVal) {
						continue
					}
					if _, ok := event.Client().Caches.Role(event.GuildID, role.ID); !ok {
						return nil
					}
					contains := slices.Contains(event.Member.RoleIDs, role.ID)
					var err error
					if contains {
						err = event.Client().Rest.RemoveMemberRole(event.GuildID, event.UserID, role.ID)
					} else {
						err = event.Client().Rest.AddMemberRole(event.GuildID, event.UserID, role.ID)
					}
					if err != nil {
						user, userErr := getUser()
						if userErr != nil {
							return errors.NewError(userErr)
						}
						embed := discord.NewEmbed().WithTitlef("❗ %s", i18n.TranslateText(user.Locale, "errors.fail.role.panel", nil)).WithDescription(i18n.TranslateText(user.Locale, "errors.fail.role.panel.description", nil)).WithColor(0xff2121)
						m, err := event.Client().Rest.CreateMessage(event.ChannelID, discordutil.NewMessageBuilder().
							SetEmbeds(embeds.SetEmbedProperties(embed)).
							SetFlags(discord.MessageFlagEphemeral).
							BuildCreate())
						if err == nil {
							go func() {
								if err := discordutil.DeleteMessageAfter(event.Client(), event.ChannelID, m.ID, time.Second*10); err != nil {
									slog.Error("Failed to delete message", "err", err)
								}
							}()
						}
						return nil
					}
					if !place.HideNotice {
						user, userErr := getUser()
						if userErr != nil {
							return errors.NewError(userErr)
						}
						useTitleKey := "components.role.panel.use.removed"
						useDescKey := "components.role.panel.use.removed.description"
						if !contains {
							useTitleKey = "components.role.panel.use.added"
							useDescKey = "components.role.panel.use.added.description"
						}
						embed := discord.NewEmbed().
							WithTitle(i18n.TranslateText(user.Locale, useTitleKey, nil)).
							WithDescription(i18n.TranslateText(user.Locale, useDescKey, map[string]any{"role": discord.RoleMention(role.ID)}))
						m, err := event.Client().Rest.CreateMessage(event.ChannelID, discordutil.NewMessageBuilder().
							SetContent(discord.UserMention(event.UserID)).
							SetAllowedMentions(&discord.AllowedMentions{Users: []snowflake.ID{event.UserID}}).
							SetEmbeds(embeds.SetEmbedProperties(embed)).
							SetFlags(discord.MessageFlagEphemeral).
							BuildCreate())
						if err == nil {
							go func() {
								if err := discordutil.DeleteMessageAfter(event.Client(), event.ChannelID, m.ID, time.Second*10); err != nil {
									slog.Error("Failed to delete message", "err", err)
								}
							}()
						}
					}
				}
			}
			return nil
		}}
}

const (
	discordErrorCodeUnknownChannel rest.JSONErrorCode = 10003
	discordErrorCodeUnknownMessage rest.JSONErrorCode = 10008
)

func isDiscordNotFoundError(err error) bool {
	var restErr *rest.Error
	if !errors.As(err, &restErr) {
		return false
	}
	if restErr.Code == discordErrorCodeUnknownChannel || restErr.Code == discordErrorCodeUnknownMessage {
		return true
	}
	return restErr.Response != nil && restErr.Response.StatusCode == http.StatusNotFound
}

func UpdateRolePanel(ctx context.Context, place *models.RolePanelPlaced, locale discord.Locale, client *bot.Client, c *components.Components) {
	if err := rolePanelPlace(ctx, place, locale, client, true, c); err != nil {
		slog.Error("アップデートに失敗", "err", err)
	}
}

func updateRolePanel(ctx context.Context, panel *models.RolePanel, locale discord.Locale, client *bot.Client, react bool, c *components.Components) {
	var places []models.RolePanelPlaced
	if err := c.GormDB().Where("role_panel_id = ?", panel.ID).Find(&places).Error; err != nil {
		slog.Error("プレースの取得に失敗", "panel_id", panel.ID, "err", err)
		return
	}
	for _, place := range places {
		place.Name, place.Description, place.Roles, place.UpdatedAt = panel.Name, panel.Description, panel.Roles, time.Now()
		if err := c.GormDB().Save(&place).Error; err != nil {
			slog.Error("プレースの更新に失敗", "place_id", place.ID, "err", err)
			continue
		}
		if err := rolePanelPlace(ctx, &place, locale, client, react, c); err != nil {
			slog.Error("アップデートに失敗", "err", err)
		}
	}
}
