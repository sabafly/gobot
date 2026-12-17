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

package generic

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/i18n"
)

func NoPermissionMessage(event interface {
	CreateMessage(messageCreate discord.MessageCreate, opts ...rest.RequestOpt) error
	Locale() discord.Locale
}, perms []Permission) error {
	var permStr strings.Builder
	for _, p := range perms {
		fmt.Fprintf(&permStr, "`%s` ", p.PermString())
	}
	embed := discord.NewEmbed().
		WithTitle(fmt.Sprintf("⚠️ %s", i18n.TranslateText(event.Locale(), "errors.invalid.permission"))).
		WithDescription(i18n.TranslateText(event.Locale(), "errors.invalid.permission.description",
			map[string]any{"permission": permStr.String()},
		)).
		WithColor(0xEEE731)
	return event.CreateMessage(
		discordutil.NewMessageBuilder().
			SetEmbeds(embed).
			SetFlags(discord.MessageFlagEphemeral).
			BuildCreate(),
	)
}

func sortedMemberRoles(client *bot.Client, guildID snowflake.ID, roleIDs []snowflake.ID, includeEveryone bool) []discord.Role {
	if client == nil || client.Caches == nil {
		return nil
	}
	capHint := len(roleIDs)
	if includeEveryone {
		capHint++
	}
	memberRoles := make([]discord.Role, 0, capHint)
	seen := make(map[snowflake.ID]struct{}, capHint)
	for _, roleID := range roleIDs {
		if _, ok := seen[roleID]; ok {
			continue
		}
		seen[roleID] = struct{}{}
		if role, ok := client.Caches.Role(guildID, roleID); ok {
			memberRoles = append(memberRoles, role)
		}
	}
	if includeEveryone {
		if _, ok := seen[guildID]; !ok {
			if role, ok := client.Caches.Role(guildID, guildID); ok {
				memberRoles = append(memberRoles, role)
			}
		}
	}
	slices.SortStableFunc(memberRoles, discordutil.CompareRoles)
	return memberRoles
}

func roleAllowsPerm(g *models.Guild, memberRoles []discord.Role, p Permission) bool {
	permStr := p.PermString()
	for _, role := range slices.Backward(memberRoles) {
		l := g.Permissions[role.ID]
		if l.Enabled(permStr) {
			return true
		}
		if l.Disabled(permStr) {
			return false
		}
	}
	return p.Default()
}

func PermissionCheck(ctx context.Context, c *components.Components, g *models.Guild, client *bot.Client, m discord.ResolvedMember, guildID snowflake.ID, perms []Permission) bool {
	if len(perms) == 0 {
		return true
	}

	remainingPerms := perms
	var member models.Member
	if err := c.GormDB().Where("guild_id = ? AND user_id = ?", guildID, m.User.ID).First(&member).Error; err == nil {
		remainingPerms = make([]Permission, 0, len(perms))
		for _, p := range perms {
			if member.Permission.Enabled(p.PermString()) {
				return true
			}
			if member.Permission.Disabled(p.PermString()) {
				continue
			}
			remainingPerms = append(remainingPerms, p)
		}
		if len(remainingPerms) == 0 {
			return false
		}
	}

	memberRoles := sortedMemberRoles(client, guildID, m.RoleIDs, true)
	for _, p := range remainingPerms {
		if roleAllowsPerm(g, memberRoles, p) {
			return true
		}
	}
	return false
}

func RolePermissionCheck(g *models.Guild, guildID snowflake.ID, client *bot.Client, roleIds []snowflake.ID, perms []Permission) bool {
	if len(perms) == 0 {
		return true
	}

	memberRoles := sortedMemberRoles(client, guildID, roleIds, false)
	for _, p := range perms {
		if roleAllowsPerm(g, memberRoles, p) {
			return true
		}
	}

	return false
}

type PermCheckEvent interface {
	Member() *discord.ResolvedMember
	GuildID() *snowflake.ID
	User() discord.User
	Client() *bot.Client
}

// PermissionEvaluator caches guild, member override, and sorted member roles
// strictly for the lifetime of a single interaction request.
type PermissionEvaluator struct {
	ctx   context.Context
	event PermCheckEvent
	c     *components.Components
	dPerm discord.Permissions

	isDebugUser bool
	guildID     snowflake.ID
	hasGuildID  bool
	hasDPerm    bool

	guildLoaded bool
	guild       *models.Guild
	guildErr    error

	memberLoaded bool
	hasMemberRow bool
	member       models.Member

	rolesLoaded bool
	memberRoles []discord.Role
}

// NewPermissionEvaluator constructs a request-scoped evaluator for an interaction event.
func NewPermissionEvaluator(ctx context.Context, event PermCheckEvent, c *components.Components, dPerm discord.Permissions) *PermissionEvaluator {
	eval := &PermissionEvaluator{
		ctx:   ctx,
		event: event,
		c:     c,
		dPerm: dPerm,
	}
	if c != nil && slices.Contains(c.Config().Debug.DebugUsers, event.User().ID) {
		eval.isDebugUser = true
	}
	if gid := event.GuildID(); gid != nil {
		eval.guildID = *gid
		eval.hasGuildID = true
	}
	if dPerm != 0 && event.Member() != nil && event.Member().Permissions.Has(dPerm) {
		eval.hasDPerm = true
	}
	return eval
}

// Guild returns the guild record for the event, loading it from the database at most once.
func (e *PermissionEvaluator) Guild() (*models.Guild, error) {
	if !e.hasGuildID {
		return nil, fmt.Errorf("guild only")
	}
	if e.guildLoaded {
		return e.guild, e.guildErr
	}
	e.guildLoaded = true
	if e.c == nil || e.c.GormDB() == nil {
		e.guildErr = fmt.Errorf("database unavailable")
		return nil, e.guildErr
	}
	e.guild, e.guildErr = e.c.GuildCreateID(e.ctx, e.guildID)
	return e.guild, e.guildErr
}

func (e *PermissionEvaluator) loadGuildForCheck() (*models.Guild, error) {
	wasLoaded := e.guildLoaded
	g, err := e.Guild()
	if err != nil && !wasLoaded && e.c != nil && e.c.GormDB() != nil {
		slog.Warn("failed to GuildCreateID", "id", e.event.GuildID())
	}
	return g, err
}

func (e *PermissionEvaluator) loadMember() {
	if e.memberLoaded {
		return
	}
	e.memberLoaded = true
	if !e.hasGuildID || e.c == nil || e.c.GormDB() == nil {
		return
	}
	userID := e.event.User().ID
	if m := e.event.Member(); m != nil && m.User.ID != 0 {
		userID = m.User.ID
	}
	if err := e.c.GormDB().Where("guild_id = ? AND user_id = ?", e.guildID, userID).First(&e.member).Error; err == nil {
		e.hasMemberRow = true
	}
}

func (e *PermissionEvaluator) loadMemberRoles() []discord.Role {
	if e.rolesLoaded {
		return e.memberRoles
	}
	e.rolesLoaded = true
	var roleIDs []snowflake.ID
	if m := e.event.Member(); m != nil {
		roleIDs = m.RoleIDs
	}
	e.memberRoles = sortedMemberRoles(e.event.Client(), e.guildID, roleIDs, true)
	return e.memberRoles
}

// Allows reports whether the event user is permitted to exercise perm.
func (e *PermissionEvaluator) Allows(perm Permission) bool {
	if e.isDebugUser || !e.hasGuildID {
		return true
	}
	if e.hasDPerm {
		e.loadMember()
		return !e.hasMemberRow || !e.member.Permission.Disabled(perm.PermString())
	}
	g, err := e.loadGuildForCheck()
	if err != nil {
		return false
	}
	e.loadMember()
	permStr := perm.PermString()
	if e.hasMemberRow {
		if e.member.Permission.Enabled(permStr) {
			return true
		}
		if e.member.Permission.Disabled(permStr) {
			return false
		}
	}
	return roleAllowsPerm(g, e.loadMemberRoles(), perm)
}

// AllowsAny reports whether the event user is permitted to exercise at least one
// permission in perms (or returns true when perms is empty).
func (e *PermissionEvaluator) AllowsAny(perms []Permission) bool {
	if len(perms) == 0 {
		return true
	}
	if e.isDebugUser || !e.hasGuildID {
		return true
	}
	if e.hasDPerm {
		e.loadMember()
		if !e.hasMemberRow {
			return true
		}
		for _, p := range perms {
			if !e.member.Permission.Disabled(p.PermString()) {
				return true
			}
		}
		return false
	}
	g, err := e.loadGuildForCheck()
	if err != nil {
		return false
	}
	e.loadMember()
	if e.hasMemberRow {
		for _, p := range perms {
			if e.member.Permission.Enabled(p.PermString()) {
				return true
			}
		}
	}
	for _, p := range perms {
		if e.hasMemberRow && e.member.Permission.Disabled(p.PermString()) {
			continue
		}
		if roleAllowsPerm(g, e.loadMemberRoles(), p) {
			return true
		}
	}
	return false
}

func CheckEventPermission(ctx context.Context, event PermCheckEvent, c *components.Components, perms []Permission, dPerm discord.Permissions) bool {
	return NewPermissionEvaluator(ctx, event, c, dPerm).AllowsAny(perms)
}

func RequirePermissions(c *components.Components, dPerm discord.Permissions, perms ...Permission) handler.Middleware {
	return func(next handler.Handler) handler.Handler {
		return func(e *handler.InteractionEvent) error {
			if !CheckEventPermission(e.Ctx, e, c, perms, dPerm) {
				if e.Type() == discord.InteractionTypeAutocomplete {
					return e.AutocompleteResult(nil)
				}
				return NoPermissionMessage(e, perms)
			}
			return next(e)
		}
	}
}

func permissionCheck(ctx context.Context, event PermCheckEvent, c *components.Components, perms []Permission, dPerm discord.Permissions) bool {
	return CheckEventPermission(ctx, event, c, perms, dPerm)
}
