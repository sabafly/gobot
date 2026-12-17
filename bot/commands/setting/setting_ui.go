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
	"strings"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/builtin"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
)

const (
	settingTabGeneral = "general"
	settingTabBump    = "bump"
	settingTabUp      = "up"

	customIDTabGeneral        = "setting:tab:general"
	customIDTabBump           = "setting:tab:bump"
	customIDTabUp             = "setting:tab:up"
	customIDLocaleSelect      = "setting:locale_select"
	customIDLevelingEnable    = "setting:leveling_enable"
	customIDLevelingDisable   = "setting:leveling_disable"
	customIDBumpEnable        = "setting:bump_enable"
	customIDBumpDisable       = "setting:bump_disable"
	customIDBumpMentionSelect = "setting:bump_mention_select"
	customIDBumpMentionClear  = "setting:bump_mention_clear"
	customIDBumpMessageOpen   = "setting:bump_message_open"
	customIDUpEnable          = "setting:up_enable"
	customIDUpDisable         = "setting:up_disable"
	customIDUpMentionSelect   = "setting:up_mention_select"
	customIDUpMentionClear    = "setting:up_mention_clear"
	customIDUpMessageOpen     = "setting:up_message_open"
	customIDBumpMessageModal  = "setting:bump_message"
	customIDUpMessageModal    = "setting:up_message"
)

func renderGuildSettingsScreen(
	c *components.Components,
	client *bot.Client,
	userLocale discord.Locale,
	guildLocale *discord.Locale,
	g *models.Guild,
	activeTab string,
) []discord.LayoutComponent {
	if activeTab != settingTabBump && activeTab != settingTabUp {
		activeTab = settingTabGeneral
	}

	guildName := g.Name
	if strings.TrimSpace(guildName) == "" {
		guildName = g.ID.String()
	}

	tabBtnStyle := func(tab string) discord.ButtonStyle {
		if tab == activeTab {
			return discord.ButtonStylePrimary
		}
		return discord.ButtonStyleSecondary
	}

	tabRow := discord.NewActionRow(
		discord.NewButton(tabBtnStyle(settingTabGeneral), i18n.TranslateText(userLocale, "components.setting.ui.tab.general"), customIDTabGeneral, "", 0),
		discord.NewButton(tabBtnStyle(settingTabBump), i18n.TranslateText(userLocale, "components.setting.ui.tab.bump"), customIDTabBump, "", 0),
		discord.NewButton(tabBtnStyle(settingTabUp), i18n.TranslateText(userLocale, "components.setting.ui.tab.up"), customIDTabUp, "", 0),
	)

	items := []discord.ContainerSubComponent{
		discord.NewTextDisplay("# " + i18n.TranslateText(userLocale, "components.setting.ui.title", map[string]any{
			"guild_name": guildName,
		})),
		tabRow,
		discord.NewSmallSeparator(),
	}

	switch activeTab {
	case settingTabGeneral:
		localeView := formatGuildLocaleView(c, client, userLocale, guildLocale, g)
		levelEnabled := !g.LevelingDisabled
		levelStatus := builtin.Or(levelEnabled,
			i18n.TranslateText(userLocale, "general.state.enabled"),
			i18n.TranslateText(userLocale, "general.state.disabled"),
		)
		levelBtnLabel := builtin.Or(levelEnabled,
			i18n.TranslateText(userLocale, "components.setting.ui.button.disable"),
			i18n.TranslateText(userLocale, "components.setting.ui.button.enable"),
		)
		levelBtnStyle := builtin.Or(levelEnabled, discord.ButtonStyleDanger, discord.ButtonStyleSuccess)
		levelBtnID := builtin.Or(levelEnabled, customIDLevelingDisable, customIDLevelingEnable)

		items = append(items,
			discord.NewTextDisplay(i18n.TranslateText(userLocale, "components.setting.ui.section.locale")+"\n"+
				i18n.TranslateText(userLocale, "components.setting.ui.locale.current", map[string]any{
					"locale": localeView,
				})),
			discord.NewActionRow(
				discord.NewStringSelectMenu(
					customIDLocaleSelect,
					i18n.TranslateText(userLocale, "components.setting.ui.locale.placeholder"),
					buildLocaleSelectOptions(userLocale, g.LocaleOverride)...,
				),
			),
			discord.NewSmallSeparator(),
			discord.NewTextDisplay(i18n.TranslateText(userLocale, "components.setting.ui.section.leveling")),
			discord.NewSection(
				discord.NewTextDisplay(i18n.TranslateText(userLocale, "components.setting.ui.leveling.status", map[string]any{
					"status": levelStatus,
				})),
			).WithAccessory(
				discord.NewButton(levelBtnStyle, levelBtnLabel, levelBtnID, "", 0),
			),
		)

	case settingTabBump:
		items = append(items, buildNoticeTabComponents(
			userLocale,
			false,
			g.BumpEnabled,
			g.BumpMention,
			g.BumpMessageTitle,
			g.BumpMessage,
			g.BumpRemindMessageTitle,
			g.BumpRemindMessage,
			customIDBumpEnable,
			customIDBumpDisable,
			customIDBumpMentionSelect,
			customIDBumpMentionClear,
			customIDBumpMessageOpen,
		)...)

	case settingTabUp:
		items = append(items, buildNoticeTabComponents(
			userLocale,
			true,
			g.UpEnabled,
			g.UpMention,
			g.UpMessageTitle,
			g.UpMessage,
			g.UpRemindMessageTitle,
			g.UpRemindMessage,
			customIDUpEnable,
			customIDUpDisable,
			customIDUpMentionSelect,
			customIDUpMentionClear,
			customIDUpMessageOpen,
		)...)
	}

	return []discord.LayoutComponent{
		discord.NewContainer(items...),
	}
}

func buildNoticeTabComponents(
	userLocale discord.Locale,
	isUp bool,
	enabled bool,
	mention *snowflake.ID,
	msgTitle, msgBody, remindTitle, remindBody string,
	enableID, disableID, mentionSelectID, mentionClearID, editMsgID string,
) []discord.ContainerSubComponent {
	statusStr := builtin.Or(enabled,
		i18n.TranslateText(userLocale, "general.state.enabled"),
		i18n.TranslateText(userLocale, "general.state.disabled"),
	)
	btnLabel := builtin.Or(enabled,
		i18n.TranslateText(userLocale, "components.setting.ui.button.disable"),
		i18n.TranslateText(userLocale, "components.setting.ui.button.enable"),
	)
	btnStyle := builtin.Or(enabled, discord.ButtonStyleDanger, discord.ButtonStyleSuccess)
	toggleID := builtin.Or(enabled, disableID, enableID)

	mentionStr := i18n.TranslateText(userLocale, "general.value.none")
	roleSelect := discord.NewRoleSelectMenu(mentionSelectID, i18n.TranslateText(userLocale, "components.setting.ui.mention.placeholder"))
	if mention != nil {
		mentionStr = discord.RoleMention(*mention)
		roleSelect = roleSelect.SetDefaultValues(*mention)
	}

	clearBtn := discord.NewButton(discord.ButtonStyleSecondary, i18n.TranslateText(userLocale, "components.setting.ui.button.clear_mention"), mentionClearID, "", 0)
	if mention == nil {
		clearBtn = clearBtn.AsDisabled()
	}
	editBtn := discord.NewButton(discord.ButtonStylePrimary, i18n.TranslateText(userLocale, "components.setting.ui.button.edit_message"), editMsgID, "", 0)

	previewText := i18n.TranslateText(userLocale, "components.setting.ui.message.preview", map[string]any{
		"title":        msgTitle,
		"body":         msgBody,
		"remind_title": remindTitle,
		"remind_body":  remindBody,
	})

	var sectionText, statusText, mentionText string
	if isUp {
		sectionText = i18n.TranslateText(userLocale, "components.setting.ui.section.up")
		statusText = i18n.TranslateText(userLocale, "components.setting.ui.up.status", map[string]any{
			"status": statusStr,
		})
		mentionText = i18n.TranslateText(userLocale, "components.setting.ui.up.mention", map[string]any{
			"mention": mentionStr,
		})
	} else {
		sectionText = i18n.TranslateText(userLocale, "components.setting.ui.section.bump")
		statusText = i18n.TranslateText(userLocale, "components.setting.ui.bump.status", map[string]any{
			"status": statusStr,
		})
		mentionText = i18n.TranslateText(userLocale, "components.setting.ui.bump.mention", map[string]any{
			"mention": mentionStr,
		})
	}

	return []discord.ContainerSubComponent{
		discord.NewTextDisplay(sectionText),
		discord.NewSection(
			discord.NewTextDisplay(statusText),
		).WithAccessory(
			discord.NewButton(btnStyle, btnLabel, toggleID, "", 0),
		),
		discord.NewTextDisplay(mentionText),
		discord.NewActionRow(roleSelect),
		discord.NewTextDisplay(previewText),
		discord.NewActionRow(editBtn, clearBtn),
	}
}

func buildLocaleSelectOptions(userLocale, currentOverride discord.Locale) []discord.StringSelectMenuOption {
	isAuto := currentOverride == "" || currentOverride == discord.LocaleUnknown
	opts := []discord.StringSelectMenuOption{
		discord.NewStringSelectMenuOption(
			i18n.TranslateText(userLocale, "components.setting.locale.choice.auto"),
			localeChoiceAuto,
		).WithDefault(isAuto),
	}
	locs := i18n.AvailableLocales()
	if len(locs) == 0 {
		locs = []discord.Locale{discord.LocaleJapanese, discord.LocaleEnglishUS}
	}
	seen := make(map[discord.Locale]struct{}, len(locs))
	for _, loc := range locs {
		if loc == "" || loc == discord.LocaleUnknown {
			continue
		}
		if _, ok := seen[loc]; ok {
			continue
		}
		seen[loc] = struct{}{}
		if len(opts) >= 25 {
			break
		}
		opts = append(opts, discord.NewStringSelectMenuOption(
			i18n.LocaleDisplayName(loc),
			loc.Code(),
		).WithDefault(!isAuto && currentOverride == loc))
	}
	return opts
}

func formatGuildLocaleView(c *components.Components, client *bot.Client, userLocale discord.Locale, guildLocale *discord.Locale, g *models.Guild) string {
	if g != nil && g.LocaleOverride != "" && g.LocaleOverride != discord.LocaleUnknown {
		return i18n.TranslateText(userLocale, "components.setting.locale.view.override", map[string]any{
			"locale": i18n.LocaleDisplayName(g.LocaleOverride),
		})
	}
	var effective discord.Locale
	if g != nil {
		effective = resolveAutoGuildLocale(client, g.ID, guildLocale, i18n.DefaultLocale())
	} else {
		effective = c.ResolveGuildLocaleWithInteraction(c.Ctx(), client, 0, guildLocale, i18n.DefaultLocale())
	}
	return i18n.TranslateText(userLocale, "components.setting.locale.view.auto", map[string]any{
		"locale": i18n.LocaleDisplayName(effective),
	})
}

func resolveAutoGuildLocale(client *bot.Client, guildID snowflake.ID, interactionGuildLocale *discord.Locale, fallback discord.Locale) discord.Locale {
	if client != nil && client.Caches != nil && guildID != 0 {
		if cg, ok := client.Caches.Guild(guildID); ok && cg.PreferredLocale != "" && cg.PreferredLocale != discord.LocaleUnknown.Code() {
			return discord.Locale(cg.PreferredLocale)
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

var (
	generalSettingsPerms = []generic.Permission{
		generic.PermissionString("setting.view"),
		generic.PermissionString("setting.locale"),
		generic.PermissionString("setting.leveling.toggle"),
	}
	bumpSettingsPerms = []generic.Permission{
		generic.PermissionString("setting.view"),
		generic.PermissionString("setting.bump.toggle"),
		generic.PermissionString("setting.bump.mention"),
		generic.PermissionString("setting.bump.message"),
	}
	upSettingsPerms = []generic.Permission{
		generic.PermissionString("setting.view"),
		generic.PermissionString("setting.up.toggle"),
		generic.PermissionString("setting.up.mention"),
		generic.PermissionString("setting.up.message"),
	}
	allSettingsAccessPerms = []generic.Permission{
		generic.PermissionString("setting.view"),
		generic.PermissionString("setting.locale"),
		generic.PermissionString("setting.leveling.toggle"),
		generic.PermissionString("setting.bump.toggle"),
		generic.PermissionString("setting.bump.mention"),
		generic.PermissionString("setting.bump.message"),
		generic.PermissionString("setting.up.toggle"),
		generic.PermissionString("setting.up.mention"),
		generic.PermissionString("setting.up.message"),
	}
)

func resolveInitialSettingsTab(eval *generic.PermissionEvaluator) string {
	if eval.AllowsAny(generalSettingsPerms) {
		return settingTabGeneral
	}
	if eval.AllowsAny(bumpSettingsPerms) {
		return settingTabBump
	}
	if eval.AllowsAny(upSettingsPerms) {
		return settingTabUp
	}
	return settingTabGeneral
}

func handleSettingsCommand(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(stderrors.New("guild only"))
	}
	eval := generic.NewPermissionEvaluator(c.Ctx(), event, c, discord.PermissionManageGuild)
	if !eval.AllowsAny(allSettingsAccessPerms) {
		_ = generic.NoPermissionMessage(event, []generic.Permission{generic.PermissionString("setting.view")})
		return nil
	}
	g, err := eval.Guild()
	if err != nil {
		return errors.NewError(err)
	}
	initialTab := resolveInitialSettingsTab(eval)
	screen := renderGuildSettingsScreen(c, event.Client(), event.Locale(), event.GuildLocale(), g, initialTab)
	if err := event.CreateMessage(
		discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(screen...).
			AddFlags(discord.MessageFlagEphemeral).
			BuildCreate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func handleTabSwitch(tab string) func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	return func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
		if event.GuildID() == nil {
			return errors.NewError(stderrors.New("guild only"))
		}
		eval := generic.NewPermissionEvaluator(c.Ctx(), event, c, discord.PermissionManageGuild)
		if !eval.AllowsAny(allSettingsAccessPerms) {
			_ = generic.NoPermissionMessage(event, []generic.Permission{generic.PermissionString("setting.view")})
			return nil
		}
		g, err := eval.Guild()
		if err != nil {
			return errors.NewError(err)
		}
		return updateSettingsComponentMessage(c, event, g, tab)
	}
}

func updateSettingsComponentMessage(c *components.Components, event *events.ComponentInteractionCreate, g *models.Guild, tab string) errors.Error {
	screen := renderGuildSettingsScreen(c, event.Client(), event.Locale(), event.GuildLocale(), g, tab)
	if err := event.UpdateMessage(
		discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(screen...).
			BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func handleLocaleSelect(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(stderrors.New("guild only"))
	}
	guildID := *event.GuildID()
	data, ok := event.Data.(discord.StringSelectMenuInteractionData)
	if !ok || len(data.Values) == 0 {
		return errors.NewError(stderrors.New("missing locale selection"))
	}
	trimmed := strings.TrimSpace(data.Values[0])
	isReset := trimmed == "" || trimmed == localeChoiceAuto

	var targetLocale discord.Locale
	if !isReset {
		loc := discord.Locale(trimmed)
		if !i18n.IsSupportedLocale(loc) {
			if err := event.CreateMessage(
				discordutil.NewMessageBuilder().
					SetContent(i18n.TranslateText(event.Locale(), "components.setting.locale.invalid")).
					SetFlags(discord.MessageFlagEphemeral).
					BuildCreate(),
			); err != nil {
				return errors.NewError(err)
			}
			return nil
		}
		targetLocale = loc
	}

	// Defer before performing database writes + locale change notifications when REST is available.
	useDefer := event.Client() != nil && event.Client().Rest != nil
	if useDefer {
		if err := event.DeferUpdateMessage(); err != nil {
			return errors.NewError(err)
		}
	}

	if err := c.SetGuildLocaleOverride(c.Ctx(), guildID, targetLocale); err != nil {
		if useDefer {
			slog.Error("failed to save guild locale override", "err", err, "guild_id", guildID)
			sendEphemeralLocaleFollowup(event, i18n.TranslateText(event.Locale(), "components.setting.locale.save_failed"))
			return nil
		}
		return errors.NewError(err)
	}

	if isReset {
		effective := c.ResolveGuildLocaleWithInteraction(c.Ctx(), event.Client(), guildID, event.GuildLocale(), i18n.DefaultLocale())
		c.NotifyGuildLocaleChanged(c.Ctx(), event.Client(), guildID, effective)
	} else {
		c.NotifyGuildLocaleChanged(c.Ctx(), event.Client(), guildID, targetLocale)
	}

	g, err := c.GuildCreateID(c.Ctx(), guildID)
	if err != nil {
		if useDefer {
			slog.Error("failed to reload guild after locale change", "err", err, "guild_id", guildID)
			sendEphemeralLocaleFollowup(event, i18n.TranslateText(event.Locale(), "components.setting.locale.refresh_failed"))
			return nil
		}
		return errors.NewError(err)
	}
	screen := renderGuildSettingsScreen(c, event.Client(), event.Locale(), event.GuildLocale(), g, settingTabGeneral)
	if useDefer {
		if _, err := event.Client().Rest.UpdateInteractionResponse(
			event.ApplicationID(),
			event.Token(),
			discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(screen...).
				BuildUpdate(),
		); err != nil {
			slog.Error("failed to update settings screen after locale change", "err", err, "guild_id", guildID)
			sendEphemeralLocaleFollowup(event, i18n.TranslateText(event.Locale(), "components.setting.locale.refresh_failed"))
			return nil
		}
		return nil
	}
	if err := event.UpdateMessage(
		discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(screen...).
			BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func sendEphemeralLocaleFollowup(event *events.ComponentInteractionCreate, msg string) {
	if event.Client() == nil || event.Client().Rest == nil {
		return
	}
	if _, err := event.Client().Rest.CreateFollowupMessage(
		event.ApplicationID(),
		event.Token(),
		discordutil.NewMessageBuilder().
			SetContent(msg).
			SetFlags(discord.MessageFlagEphemeral).
			BuildCreate(),
	); err != nil {
		slog.Warn("failed to send ephemeral locale followup", "err", err)
	}
}

func handleLevelingSet(enabled bool) func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	return func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
		if event.GuildID() == nil {
			return errors.NewError(stderrors.New("guild only"))
		}
		g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
		if err != nil {
			return errors.NewError(err)
		}
		g.LevelingDisabled = !enabled
		if err := c.GormDB().Model(&models.Guild{}).
			Where("id = ?", g.ID).
			Select("leveling_disabled").
			Updates(&models.Guild{LevelingDisabled: g.LevelingDisabled}).Error; err != nil {
			return errors.NewError(err)
		}
		return updateSettingsComponentMessage(c, event, g, settingTabGeneral)
	}
}

func handleBumpSet(enabled bool) func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	return func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
		if event.GuildID() == nil {
			return errors.NewError(stderrors.New("guild only"))
		}
		g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
		if err != nil {
			return errors.NewError(err)
		}
		g.BumpEnabled = enabled
		if err := c.GormDB().Model(&models.Guild{}).
			Where("id = ?", g.ID).
			Select("bump_enabled").
			Updates(&models.Guild{BumpEnabled: g.BumpEnabled}).Error; err != nil {
			return errors.NewError(err)
		}
		return updateSettingsComponentMessage(c, event, g, settingTabBump)
	}
}

func handleUpSet(enabled bool) func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	return func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
		if event.GuildID() == nil {
			return errors.NewError(stderrors.New("guild only"))
		}
		g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
		if err != nil {
			return errors.NewError(err)
		}
		g.UpEnabled = enabled
		if err := c.GormDB().Model(&models.Guild{}).
			Where("id = ?", g.ID).
			Select("up_enabled").
			Updates(&models.Guild{UpEnabled: g.UpEnabled}).Error; err != nil {
			return errors.NewError(err)
		}
		return updateSettingsComponentMessage(c, event, g, settingTabUp)
	}
}

func handleBumpMentionSelect(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(stderrors.New("guild only"))
	}
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	if data, ok := event.Data.(discord.RoleSelectMenuInteractionData); ok && len(data.Values) > 0 {
		id := data.Values[0]
		g.BumpMention = &id
	} else {
		g.BumpMention = nil
	}
	if err := c.GormDB().Model(&models.Guild{}).
		Where("id = ?", g.ID).
		Select("bump_mention").
		Updates(&models.Guild{BumpMention: g.BumpMention}).Error; err != nil {
		return errors.NewError(err)
	}
	return updateSettingsComponentMessage(c, event, g, settingTabBump)
}

func handleBumpMentionClear(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(stderrors.New("guild only"))
	}
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	g.BumpMention = nil
	if err := c.GormDB().Model(&models.Guild{}).
		Where("id = ?", g.ID).
		Select("bump_mention").
		Updates(&models.Guild{BumpMention: nil}).Error; err != nil {
		return errors.NewError(err)
	}
	return updateSettingsComponentMessage(c, event, g, settingTabBump)
}

func handleUpMentionSelect(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(stderrors.New("guild only"))
	}
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	if data, ok := event.Data.(discord.RoleSelectMenuInteractionData); ok && len(data.Values) > 0 {
		id := data.Values[0]
		g.UpMention = &id
	} else {
		g.UpMention = nil
	}
	if err := c.GormDB().Model(&models.Guild{}).
		Where("id = ?", g.ID).
		Select("up_mention").
		Updates(&models.Guild{UpMention: g.UpMention}).Error; err != nil {
		return errors.NewError(err)
	}
	return updateSettingsComponentMessage(c, event, g, settingTabUp)
}

func handleUpMentionClear(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(stderrors.New("guild only"))
	}
	g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	g.UpMention = nil
	if err := c.GormDB().Model(&models.Guild{}).
		Where("id = ?", g.ID).
		Select("up_mention").
		Updates(&models.Guild{UpMention: nil}).Error; err != nil {
		return errors.NewError(err)
	}
	return updateSettingsComponentMessage(c, event, g, settingTabUp)
}

func handleOpenNoticeMessageModal(isUp bool) func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	return func(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
		if event.GuildID() == nil {
			return errors.NewError(stderrors.New("guild only"))
		}
		g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
		if err != nil {
			return errors.NewError(err)
		}
		titleKey := "components.setting.bump.message.modal.title"
		modalID := customIDBumpMessageModal
		msgTitle, msgBody, remindTitle, remindBody := g.BumpMessageTitle, g.BumpMessage, g.BumpRemindMessageTitle, g.BumpRemindMessage
		if isUp {
			titleKey = "components.setting.up.message.modal.title"
			modalID = customIDUpMessageModal
			msgTitle, msgBody, remindTitle, remindBody = g.UpMessageTitle, g.UpMessage, g.UpRemindMessageTitle, g.UpRemindMessage
		}
		if err := event.Modal(
			discordutil.NewModalCreateBuilder().
				SetTitle(i18n.TranslateText(event.Locale(), titleKey)).
				SetCustomID(modalID).
				SetComponents(
					discord.NewLabel(i18n.TranslateText(event.Locale(), "components.setting.message.modal.message_title"),
						discord.TextInputComponent{
							CustomID:  "message_title",
							Style:     discord.TextInputStyleShort,
							MinLength: new(1),
							MaxLength: 30,
							Required:  true,
							Value:     msgTitle,
						},
					),
					discord.NewLabel(i18n.TranslateText(event.Locale(), "components.setting.message.modal.message"),
						discord.TextInputComponent{
							CustomID:  "message",
							Style:     discord.TextInputStyleParagraph,
							MinLength: new(1),
							MaxLength: 300,
							Required:  true,
							Value:     msgBody,
						},
					),
					discord.NewLabel(i18n.TranslateText(event.Locale(), "components.setting.message.modal.remind.message_title"),
						discord.TextInputComponent{
							CustomID:  "remind.message_title",
							Style:     discord.TextInputStyleShort,
							MinLength: new(1),
							MaxLength: 30,
							Required:  true,
							Value:     remindTitle,
						},
					),
					discord.NewLabel(i18n.TranslateText(event.Locale(), "components.setting.message.modal.remind.message"),
						discord.TextInputComponent{
							CustomID:  "remind.message",
							Style:     discord.TextInputStyleParagraph,
							MinLength: new(1),
							MaxLength: 300,
							Required:  true,
							Value:     remindBody,
						},
					),
				).
				Build(),
		); err != nil {
			return errors.NewError(err)
		}
		return nil
	}
}

func handleNoticeMessageModalSubmit(isUp bool) func(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	return func(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
		if event.GuildID() == nil {
			return errors.NewError(stderrors.New("guild only"))
		}
		g, err := c.GuildCreateID(c.Ctx(), *event.GuildID())
		if err != nil {
			return errors.NewError(err)
		}
		tab := settingTabBump
		if isUp {
			tab = settingTabUp
			g.UpMessageTitle = event.Data.Text("message_title")
			g.UpMessage = event.Data.Text("message")
			g.UpRemindMessageTitle = event.Data.Text("remind.message_title")
			g.UpRemindMessage = event.Data.Text("remind.message")
			if err := c.GormDB().Model(&models.Guild{}).
				Where("id = ?", g.ID).
				Select("up_message_title", "up_message", "up_remind_message_title", "up_remind_message").
				Updates(&models.Guild{
					UpMessageTitle:       g.UpMessageTitle,
					UpMessage:            g.UpMessage,
					UpRemindMessageTitle: g.UpRemindMessageTitle,
					UpRemindMessage:      g.UpRemindMessage,
				}).Error; err != nil {
				return errors.NewError(err)
			}
		} else {
			g.BumpMessageTitle = event.Data.Text("message_title")
			g.BumpMessage = event.Data.Text("message")
			g.BumpRemindMessageTitle = event.Data.Text("remind.message_title")
			g.BumpRemindMessage = event.Data.Text("remind.message")
			if err := c.GormDB().Model(&models.Guild{}).
				Where("id = ?", g.ID).
				Select("bump_message_title", "bump_message", "bump_remind_message_title", "bump_remind_message").
				Updates(&models.Guild{
					BumpMessageTitle:       g.BumpMessageTitle,
					BumpMessage:            g.BumpMessage,
					BumpRemindMessageTitle: g.BumpRemindMessageTitle,
					BumpRemindMessage:      g.BumpRemindMessage,
				}).Error; err != nil {
				return errors.NewError(err)
			}
		}
		screen := renderGuildSettingsScreen(c, event.Client(), event.Locale(), event.GuildLocale(), g, tab)
		if err := event.UpdateMessage(
			discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(screen...).
				BuildUpdate(),
		); err != nil {
			return errors.NewError(err)
		}
		return nil
	}
}
