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

package discordutil

import (
	"errors"
	"fmt"
	"slices"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

func CompareRoles(a, b discord.Role) int {
	if a.Position < b.Position {
		return -1
	}
	if a.Position > b.Position {
		return 1
	}
	if a.ID < b.ID {
		return -1
	}
	if a.ID > b.ID {
		return 1
	}
	return 0
}

func GetHighestRole(roles []discord.Role) *discord.Role {
	slices.SortStableFunc(roles, func(a, b discord.Role) int {
		return CompareRoles(b, a)
	})
	if len(roles) < 1 {
		return nil
	}
	return &roles[0]
}

// RoleHierarchyChecker validates whether a candidate role can be assigned by the bot
// on behalf of a guild member, enforcing both bot and caller role hierarchy rules.
type RoleHierarchyChecker struct {
	client           *bot.Client
	guildID          snowflake.ID
	botHighest       discord.Role
	callerIsOwner    bool
	callerHighest    *discord.Role
	rolesByID        map[snowflake.ID]discord.Role
	restRolesFetched bool
}

// NewRoleHierarchyChecker resolves guild ownership, self member, and guild roles once
// per handler invocation, failing closed if required metadata cannot be resolved.
func NewRoleHierarchyChecker(client *bot.Client, guildID snowflake.ID, callerUserID snowflake.ID, callerMember *discord.ResolvedMember) (*RoleHierarchyChecker, error) {
	if client == nil || guildID == 0 || callerUserID == 0 || callerMember == nil {
		return nil, errors.New("missing guild, client, or caller metadata")
	}

	var ownerID snowflake.ID
	if client.Caches != nil {
		if guild, ok := client.Caches.Guild(guildID); ok && guild.OwnerID != 0 {
			ownerID = guild.OwnerID
		}
	}
	if ownerID == 0 {
		if client.Rest == nil {
			return nil, fmt.Errorf("guild %s not found in cache", guildID)
		}
		guild, err := client.Rest.GetGuild(guildID, false)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve guild %s: %w", guildID, err)
		}
		if guild == nil || guild.OwnerID == 0 {
			return nil, fmt.Errorf("guild %s owner ID is missing", guildID)
		}
		ownerID = guild.OwnerID
	}

	callerIsOwner := callerUserID == ownerID

	var (
		self      discord.Member
		selfValid bool
	)
	if client.Caches != nil {
		self, selfValid = client.Caches.SelfMember(guildID)
	}
	if !selfValid && client.Rest != nil {
		var selfID snowflake.ID
		if client.Caches != nil {
			if selfUser, ok := client.Caches.SelfUser(); ok {
				selfID = selfUser.ID
			}
		}
		if selfID == 0 {
			selfID = client.ApplicationID
		}
		if selfID != 0 {
			if m, err := client.Rest.GetMember(guildID, selfID); err == nil && m != nil {
				self = *m
				selfValid = true
			}
		}
	}
	if !selfValid {
		return nil, fmt.Errorf("self member not found in guild %s", guildID)
	}

	rolesByID := make(map[snowflake.ID]discord.Role)
	if client.Caches != nil {
		for r := range client.Caches.Roles(guildID) {
			rolesByID[r.ID] = r
		}
	}

	needsRestFetch := false
	for _, id := range self.RoleIDs {
		if _, ok := rolesByID[id]; !ok {
			needsRestFetch = true
			break
		}
	}
	if !needsRestFetch && !callerIsOwner {
		for _, id := range callerMember.RoleIDs {
			if _, ok := rolesByID[id]; !ok {
				needsRestFetch = true
				break
			}
		}
	}

	restRolesFetched := false
	if needsRestFetch {
		if client.Rest == nil {
			return nil, fmt.Errorf("guild %s roles missing from cache", guildID)
		}
		restRoles, err := client.Rest.GetRoles(guildID)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch roles for guild %s: %w", guildID, err)
		}
		for _, r := range restRoles {
			rolesByID[r.ID] = r
		}
		restRolesFetched = true
	}

	botRoles := make([]discord.Role, 0, len(self.RoleIDs))
	for _, id := range self.RoleIDs {
		if r, ok := rolesByID[id]; ok {
			botRoles = append(botRoles, r)
		}
	}
	botHighest := GetHighestRole(botRoles)
	if botHighest == nil {
		return nil, fmt.Errorf("bot has no resolvable roles in guild %s", guildID)
	}

	var callerHighest *discord.Role
	if !callerIsOwner {
		callerRoles := make([]discord.Role, 0, len(callerMember.RoleIDs))
		for _, id := range callerMember.RoleIDs {
			if r, ok := rolesByID[id]; ok {
				callerRoles = append(callerRoles, r)
			}
		}
		callerHighest = GetHighestRole(callerRoles)
	}

	return &RoleHierarchyChecker{
		client:           client,
		guildID:          guildID,
		botHighest:       *botHighest,
		callerIsOwner:    callerIsOwner,
		callerHighest:    callerHighest,
		rolesByID:        rolesByID,
		restRolesFetched: restRolesFetched,
	}, nil
}

// CanAssign reports whether the candidate role is assignable by both the bot and the caller.
func (c *RoleHierarchyChecker) CanAssign(role discord.Role) bool {
	if c == nil {
		return false
	}
	if role.Managed || role.ID == c.guildID {
		return false
	}
	if role.Position >= c.botHighest.Position || CompareRoles(role, c.botHighest) != -1 {
		return false
	}
	if !c.callerIsOwner {
		if c.callerHighest == nil {
			return false
		}
		if role.Position >= c.callerHighest.Position || CompareRoles(role, *c.callerHighest) != -1 {
			return false
		}
	}
	return true
}

// ResolveRole looks up a guild role from the cached role map, fetching guild roles via REST
// at most once if the role is not already cached.
func (c *RoleHierarchyChecker) ResolveRole(roleID snowflake.ID) (discord.Role, bool) {
	if c == nil {
		return discord.Role{}, false
	}
	if r, ok := c.rolesByID[roleID]; ok {
		return r, true
	}
	if !c.restRolesFetched && c.client != nil && c.client.Rest != nil {
		c.restRolesFetched = true
		if restRoles, err := c.client.Rest.GetRoles(c.guildID); err == nil {
			for _, r := range restRoles {
				c.rolesByID[r.ID] = r
			}
			r, ok := c.rolesByID[roleID]
			return r, ok
		}
	}
	return discord.Role{}, false
}
