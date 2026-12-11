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
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
)

func makeLevelRoleSetEvent(
	t *testing.T,
	client *bot.Client,
	guildID snowflake.ID,
	callerID snowflake.ID,
	callerRoleIDs []snowflake.ID,
	callerPerms discord.Permissions,
	levelNum int,
	targetRole discord.Role,
) (*events.ApplicationCommandInteractionCreate, *discord.InteractionResponseData) {
	t.Helper()

	roleIDStrings := make([]string, len(callerRoleIDs))
	for i, id := range callerRoleIDs {
		roleIDStrings[i] = id.String()
	}

	payload, err := json.Marshal(map[string]any{
		"id":             "7000001",
		"application_id": client.ApplicationID.String(),
		"type":           int(discord.InteractionTypeApplicationCommand),
		"token":          "level-role-set-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"channel": map[string]any{
			"id":   "7000002",
			"type": 0,
		},
		"member": map[string]any{
			"user": map[string]any{
				"id":       callerID.String(),
				"username": "caller",
			},
			"roles":       roleIDStrings,
			"permissions": strconv.FormatInt(int64(callerPerms), 10),
		},
		"data": map[string]any{
			"id":   "7000003",
			"name": "level",
			"type": int(discord.ApplicationCommandTypeSlash),
			"options": []map[string]any{
				{
					"name": "role",
					"type": int(discord.ApplicationCommandOptionTypeSubCommandGroup),
					"options": []map[string]any{
						{
							"name": "set",
							"type": int(discord.ApplicationCommandOptionTypeSubCommand),
							"options": []map[string]any{
								{
									"name":  "level",
									"type":  int(discord.ApplicationCommandOptionTypeInt),
									"value": levelNum,
								},
								{
									"name":  "role",
									"type":  int(discord.ApplicationCommandOptionTypeRole),
									"value": targetRole.ID.String(),
								},
							},
						},
					},
				},
			},
			"resolved": map[string]any{
				"roles": map[string]any{
					targetRole.ID.String(): map[string]any{
						"id":       targetRole.ID.String(),
						"name":     targetRole.Name,
						"position": targetRole.Position,
						"managed":  targetRole.Managed,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
	}

	var respData discord.InteractionResponseData
	ev := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			respData = data
			return nil
		},
	}
	return ev, &respData
}

func TestLevelRoleSet_EnforcesCallerHierarchy(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}

	c, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(80001)
	ownerID := snowflake.ID(80002)
	modUserID := snowflake.ID(80003)
	botID := snowflake.ID(999000)

	everyoneRole := discord.Role{ID: guildID, GuildID: guildID, Name: "@everyone", Position: 0}
	memberRole := discord.Role{ID: snowflake.ID(81002), GuildID: guildID, Name: "MemberRole", Position: 2}
	managedRole := discord.Role{ID: snowflake.ID(81003), GuildID: guildID, Name: "ManagedRole", Position: 3, Managed: true}
	equalPosRole := discord.Role{ID: snowflake.ID(81004), GuildID: guildID, Name: "EqualPosRole", Position: 5}
	modRole := discord.Role{ID: snowflake.ID(81005), GuildID: guildID, Name: "ModRole", Position: 5}
	adminRole := discord.Role{ID: snowflake.ID(81010), GuildID: guildID, Name: "AdminRole", Position: 10}
	botRole := discord.Role{ID: snowflake.ID(81015), GuildID: guildID, Name: "BotRole", Position: 15}

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "HierarchyGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	client := newMockRestClient(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{}`), nil
	}))
	client.Caches.SetSelfUser(discord.OAuth2User{ID: botID})
	client.Caches.AddGuild(discord.CacheGuild{
		Guild: discord.Guild{ID: guildID, OwnerID: ownerID},
	})
	client.Caches.AddMember(discord.Member{
		GuildID: guildID,
		User:    discord.User{ID: botID},
		RoleIDs: []snowflake.ID{botRole.ID},
	})
	for _, r := range []discord.Role{everyoneRole, memberRole, managedRole, equalPosRole, modRole, adminRole, botRole} {
		client.Caches.AddRole(r)
	}

	levelCmd := Command(c)
	modPerms := discord.PermissionManageGuild | discord.PermissionManageRoles

	// Non-owner moderator targeting higher, equal, managed, and @everyone roles must be rejected.
	rejectedCases := []struct {
		name  string
		level int
		role  discord.Role
	}{
		{"higher admin role", 2, adminRole},
		{"equal role same ID", 3, modRole},
		{"equal position different ID", 4, equalPosRole},
		{"managed role", 5, managedRole},
		{"everyone role", 6, everyoneRole},
		{"bot role", 7, botRole},
	}
	for _, tc := range rejectedCases {
		t.Run("mod_reject_"+tc.name, func(t *testing.T) {
			ev, respData := makeLevelRoleSetEvent(t, client, guildID, modUserID, []snowflake.ID{modRole.ID}, modPerms, tc.level, tc.role)
			_ = levelCmd.CommandHandler()(ev)
			if *respData == nil {
				t.Fatalf("expected error response for %s", tc.name)
			}
			var gAfter models.Guild
			if dbErr := gdb.First(&gAfter, "id = ?", guildID).Error; dbErr != nil {
				t.Fatalf("reload guild: %v", dbErr)
			}
			if gAfter.LevelRole[tc.level] == tc.role.ID {
				t.Fatalf("expected LevelRole[%d] not to be persisted with %s", tc.level, tc.role.Name)
			}
		})
	}

	// Non-owner moderator targeting lower MemberRole (pos 2) succeeds.
	t.Run("mod_accept_lower_role", func(t *testing.T) {
		ev, _ := makeLevelRoleSetEvent(t, client, guildID, modUserID, []snowflake.ID{modRole.ID}, modPerms, 2, memberRole)
		if err := levelCmd.CommandHandler()(ev); err != nil {
			t.Fatalf("expected lower role to succeed, got: %v", err)
		}
		var gAfter models.Guild
		if dbErr := gdb.First(&gAfter, "id = ?", guildID).Error; dbErr != nil {
			t.Fatalf("reload guild: %v", dbErr)
		}
		if gAfter.LevelRole[2] != memberRole.ID {
			t.Fatalf("expected LevelRole[2] = %s, got %s", memberRole.ID, gAfter.LevelRole[2])
		}
	})

	// Guild owner targeting AdminRole (pos 10, below BotRole pos 15) succeeds.
	t.Run("owner_accept_admin_role", func(t *testing.T) {
		ev, _ := makeLevelRoleSetEvent(t, client, guildID, ownerID, nil, discord.PermissionsAll, 10, adminRole)
		if err := levelCmd.CommandHandler()(ev); err != nil {
			t.Fatalf("expected guild owner to bind AdminRole, got: %v", err)
		}
		var gAfter models.Guild
		if dbErr := gdb.First(&gAfter, "id = ?", guildID).Error; dbErr != nil {
			t.Fatalf("reload guild: %v", dbErr)
		}
		if gAfter.LevelRole[10] != adminRole.ID {
			t.Fatalf("expected LevelRole[10] = %s, got %s", adminRole.ID, gAfter.LevelRole[10])
		}
	})

	// Guild owner still cannot bind managed, @everyone, or >= BotRole.
	t.Run("owner_reject_managed_and_everyone_and_bot", func(t *testing.T) {
		for _, r := range []discord.Role{managedRole, everyoneRole, botRole} {
			ev, _ := makeLevelRoleSetEvent(t, client, guildID, ownerID, nil, discord.PermissionsAll, 11, r)
			_ = levelCmd.CommandHandler()(ev)
			var gAfter models.Guild
			if dbErr := gdb.First(&gAfter, "id = ?", guildID).Error; dbErr != nil {
				t.Fatalf("reload guild: %v", dbErr)
			}
			if gAfter.LevelRole[11] == r.ID {
				t.Fatalf("expected guild owner to be rejected for %s", r.Name)
			}
		}
	})
}
