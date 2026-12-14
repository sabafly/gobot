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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func createSQLiteTable(db *gorm.DB, model any) error {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil {
		return err
	}
	tableName := stmt.Schema.Table
	var columns []string
	var pks []string
	for _, field := range stmt.Schema.Fields {
		if field.DBName == "" {
			continue
		}
		colType := "TEXT"
		switch field.GORMDataType {
		case "int", "uint":
			colType = "INTEGER"
		case "float":
			colType = "REAL"
		case "time":
			colType = "DATETIME"
		}
		if field.PrimaryKey {
			pks = append(pks, fmt.Sprintf("`%s`", field.DBName))
		}
		columns = append(columns, fmt.Sprintf("`%s` %s", field.DBName, colType))
	}
	var pkConstraint string
	if len(pks) > 0 {
		pkConstraint = fmt.Sprintf(", PRIMARY KEY (%s)", strings.Join(pks, ", "))
	}
	query := fmt.Sprintf("CREATE TABLE `%s` (%s%s)", tableName, strings.Join(columns, ", "), pkConstraint)
	return db.Exec(query).Error
}

func setupRoleTestDB(t *testing.T) (*components.Components, *gorm.DB) {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{
		&models.User{},
		&models.Guild{},
		&models.Member{},
		&models.RolePanel{},
		&models.RolePanelEdit{},
		&models.RolePanelPlaced{},
	} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return c, gdb
}

func newRoleTestClient(botID snowflake.ID, rt http.RoundTripper) *bot.Client {
	if rt == nil {
		rt = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{}`), nil
		})
	}
	client := &bot.Client{
		ApplicationID: botID,
		Caches:        cache.New(cache.WithCaches(cache.FlagsAll)),
		Rest:          rest.New(rest.NewClient("Bot test-token", rest.WithHTTPClient(&http.Client{Transport: rt}))),
	}
	client.Caches.SetSelfUser(discord.OAuth2User{ID: botID})
	return client
}

func makeAddRoleComponentEvent(
	t *testing.T,
	client *bot.Client,
	guildID snowflake.ID,
	editID uuid.UUID,
	callerID snowflake.ID,
	callerRoleIDs []snowflake.ID,
	callerPerms discord.Permissions,
	selectedRoles []discord.Role,
) (*events.ComponentInteractionCreate, *discord.InteractionResponseType) {
	t.Helper()

	roleIDStrings := make([]string, len(callerRoleIDs))
	for i, id := range callerRoleIDs {
		roleIDStrings[i] = id.String()
	}

	values := make([]string, len(selectedRoles))
	resolvedRoles := make(map[string]any, len(selectedRoles))
	for i, r := range selectedRoles {
		values[i] = r.ID.String()
		resolvedRoles[r.ID.String()] = map[string]any{
			"id":       r.ID.String(),
			"name":     r.Name,
			"position": r.Position,
			"managed":  r.Managed,
		}
	}

	payload, err := json.Marshal(map[string]any{
		"id":             "8000001",
		"application_id": client.ApplicationID.String(),
		"type":           int(discord.InteractionTypeComponent),
		"token":          "role-add-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"channel": map[string]any{
			"id":   "8000002",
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
			"custom_id":      fmt.Sprintf("role:panel_edit_component:add_role:%s", editID.String()),
			"component_type": int(discord.ComponentTypeRoleSelectMenu),
			"values":         values,
			"resolved": map[string]any{
				"roles": resolvedRoles,
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var ci discord.ComponentInteraction
	if err := json.Unmarshal(payload, &ci); err != nil {
		t.Fatalf("unmarshal component interaction: %v", err)
	}

	var respType discord.InteractionResponseType
	ev := &events.ComponentInteractionCreate{
		GenericEvent:         events.NewGenericEvent(client, 0, 0),
		ComponentInteraction: ci,
		Respond: func(rt discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			respType = rt
			return nil
		},
	}
	return ev, &respType
}

func makeImportCommandEvent(
	t *testing.T,
	client *bot.Client,
	guildID snowflake.ID,
	callerID snowflake.ID,
	callerRoleIDs []snowflake.ID,
	callerPerms discord.Permissions,
	embedDescription string,
) (*events.ApplicationCommandInteractionCreate, *discord.InteractionResponseData) {
	t.Helper()

	roleIDStrings := make([]string, len(callerRoleIDs))
	for i, id := range callerRoleIDs {
		roleIDStrings[i] = id.String()
	}

	targetMsgID := snowflake.ID(9000009)
	payload, err := json.Marshal(map[string]any{
		"id":             "9000001",
		"application_id": client.ApplicationID.String(),
		"type":           int(discord.InteractionTypeApplicationCommand),
		"token":          "role-import-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"channel": map[string]any{
			"id":   "9000002",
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
			"id":        "9000003",
			"name":      "import-rolepanel",
			"type":      int(discord.ApplicationCommandTypeMessage),
			"target_id": targetMsgID.String(),
			"resolved": map[string]any{
				"messages": map[string]any{
					targetMsgID.String(): map[string]any{
						"id":         targetMsgID.String(),
						"channel_id": "9000002",
						"author": map[string]any{
							"id":       "895912135039803402",
							"username": "RolePanelBot",
						},
						"embeds": []map[string]any{
							{
								"title":       "Imported Panel",
								"description": embedDescription,
							},
						},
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
		t.Fatalf("unmarshal command interaction: %v", err)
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

func TestAddRoleComponent_EnforcesCallerHierarchy(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}

	c, gdb := setupRoleTestDB(t)

	guildID := snowflake.ID(60001)
	ownerID := snowflake.ID(60002)
	modUserID := snowflake.ID(60003)
	botID := snowflake.ID(60009)

	everyoneRole := discord.Role{ID: guildID, GuildID: guildID, Name: "@everyone", Position: 0}
	memberRole := discord.Role{ID: snowflake.ID(61002), GuildID: guildID, Name: "MemberRole", Position: 2}
	managedRole := discord.Role{ID: snowflake.ID(61003), GuildID: guildID, Name: "ManagedRole", Position: 3, Managed: true}
	equalPosRole := discord.Role{ID: snowflake.ID(61004), GuildID: guildID, Name: "EqualPosRole", Position: 5}
	modRole := discord.Role{ID: snowflake.ID(61005), GuildID: guildID, Name: "ModRole", Position: 5}
	adminRole := discord.Role{ID: snowflake.ID(61010), GuildID: guildID, Name: "AdminRole", Position: 10}
	botRole := discord.Role{ID: snowflake.ID(61015), GuildID: guildID, Name: "BotRole", Position: 15}

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "RoleGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	panel := models.RolePanel{
		ID:      uuid.New(),
		Name:    "Test Panel",
		GuildID: guildID,
		Roles:   []models.Role{},
	}
	if err := gdb.Create(&panel).Error; err != nil {
		t.Fatalf("create panel: %v", err)
	}
	edit := models.RolePanelEdit{
		ID:       uuid.New(),
		GuildID:  guildID,
		ParentID: panel.ID,
		Roles:    []models.Role{},
	}
	if err := gdb.Create(&edit).Error; err != nil {
		t.Fatalf("create edit: %v", err)
	}

	client := newRoleTestClient(botID, nil)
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

	roleCmd := Command(c)
	modPerms := discord.PermissionManageGuild | discord.PermissionManageRoles

	// Non-owner moderator rejected for higher, equal, managed, @everyone, and bot roles.
	for _, tc := range []struct {
		name string
		role discord.Role
	}{
		{"admin role", adminRole},
		{"equal role same ID", modRole},
		{"equal position different ID", equalPosRole},
		{"managed role", managedRole},
		{"everyone role", everyoneRole},
		{"bot role", botRole},
	} {
		t.Run("mod_reject_"+tc.name, func(t *testing.T) {
			ev, respType := makeAddRoleComponentEvent(t, client, guildID, edit.ID, modUserID, []snowflake.ID{modRole.ID}, modPerms, []discord.Role{tc.role})
			if err := roleCmd.ComponentHandler()(ev); err != nil {
				t.Fatalf("unexpected error for deletedRole flow (%s): %v", tc.name, err)
			}
			if *respType != discord.InteractionResponseTypeCreateMessage {
				t.Fatalf("expected ephemeral deleted-role message response, got %v", *respType)
			}
			var editAfter models.RolePanelEdit
			if err := gdb.First(&editAfter, "id = ?", edit.ID).Error; err != nil {
				t.Fatalf("reload edit: %v", err)
			}
			if slices.ContainsFunc(editAfter.Roles, func(r models.Role) bool { return r.ID == tc.role.ID }) {
				t.Fatalf("expected %s not to be persisted in edit.Roles", tc.role.Name)
			}
		})
	}

	// Non-owner moderator can add MemberRole (pos 2).
	t.Run("mod_accept_lower_role", func(t *testing.T) {
		ev, respType := makeAddRoleComponentEvent(t, client, guildID, edit.ID, modUserID, []snowflake.ID{modRole.ID}, modPerms, []discord.Role{memberRole})
		if err := roleCmd.ComponentHandler()(ev); err != nil {
			t.Fatalf("expected lower role to succeed, got: %v", err)
		}
		if *respType != discord.InteractionResponseTypeUpdateMessage {
			t.Fatalf("expected update message response, got %v", *respType)
		}
		var editAfter models.RolePanelEdit
		if err := gdb.First(&editAfter, "id = ?", edit.ID).Error; err != nil {
			t.Fatalf("reload edit: %v", err)
		}
		if !slices.ContainsFunc(editAfter.Roles, func(r models.Role) bool { return r.ID == memberRole.ID }) {
			t.Fatalf("expected MemberRole to be persisted in edit.Roles")
		}
	})

	// Guild owner can add AdminRole (pos 10, below BotRole pos 15).
	t.Run("owner_accept_admin_role", func(t *testing.T) {
		ev, respType := makeAddRoleComponentEvent(t, client, guildID, edit.ID, ownerID, nil, discord.PermissionsAll, []discord.Role{memberRole, adminRole})
		if err := roleCmd.ComponentHandler()(ev); err != nil {
			t.Fatalf("expected guild owner to add AdminRole, got: %v", err)
		}
		if *respType != discord.InteractionResponseTypeUpdateMessage {
			t.Fatalf("expected update message response, got %v", *respType)
		}
		var editAfter models.RolePanelEdit
		if err := gdb.First(&editAfter, "id = ?", edit.ID).Error; err != nil {
			t.Fatalf("reload edit: %v", err)
		}
		if !slices.ContainsFunc(editAfter.Roles, func(r models.Role) bool { return r.ID == adminRole.ID }) {
			t.Fatalf("expected AdminRole to be persisted in edit.Roles for guild owner")
		}
	})
}

func TestImportRolePanel_EnforcesCallerHierarchy(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}

	c, gdb := setupRoleTestDB(t)

	// Use 18-digit snowflakes to match roleRegexp `<@&([0-9]{18,20})>`.
	guildID := snowflake.ID(100000000000000001)
	ownerID := snowflake.ID(100000000000000002)
	modUserID := snowflake.ID(100000000000000003)
	botID := snowflake.ID(100000000000000009)

	everyoneRole := discord.Role{ID: guildID, GuildID: guildID, Name: "@everyone", Position: 0}
	memberRole := discord.Role{ID: snowflake.ID(200000000000000002), GuildID: guildID, Name: "MemberRole", Position: 2}
	managedRole := discord.Role{ID: snowflake.ID(200000000000000003), GuildID: guildID, Name: "ManagedRole", Position: 3, Managed: true}
	equalPosRole := discord.Role{ID: snowflake.ID(200000000000000004), GuildID: guildID, Name: "EqualPosRole", Position: 5}
	modRole := discord.Role{ID: snowflake.ID(200000000000000005), GuildID: guildID, Name: "ModRole", Position: 5}
	adminRole := discord.Role{ID: snowflake.ID(200000000000000010), GuildID: guildID, Name: "AdminRole", Position: 10}
	botRole := discord.Role{ID: snowflake.ID(200000000000000015), GuildID: guildID, Name: "BotRole", Position: 15}

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "ImportGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	client := newRoleTestClient(botID, nil)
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

	importCmd := ImportCommand(c)
	modPerms := discord.PermissionManageGuild | discord.PermissionManageRoles

	// Non-owner importing only disallowed roles (admin, equal, managed, @everyone) creates no RolePanel.
	t.Run("mod_reject_all_disallowed", func(t *testing.T) {
		desc := strings.Join([]string{
			fmt.Sprintf("1: <@&%s>", adminRole.ID),
			fmt.Sprintf("2: <@&%s>", modRole.ID),
			fmt.Sprintf("3: <@&%s>", equalPosRole.ID),
			fmt.Sprintf("4: <@&%s>", managedRole.ID),
			fmt.Sprintf("5: <@&%s>", everyoneRole.ID),
		}, "\n")
		ev, respData := makeImportCommandEvent(t, client, guildID, modUserID, []snowflake.ID{modRole.ID}, modPerms, desc)
		_ = importCmd.CommandHandler()(ev)
		if *respData == nil {
			t.Fatal("expected error response when all imported roles fail hierarchy validation")
		}
		var count int64
		if err := gdb.Model(&models.RolePanel{}).Where("guild_id = ?", guildID).Count(&count).Error; err != nil {
			t.Fatalf("count panels: %v", err)
		}
		if count != 0 {
			t.Fatalf("expected 0 RolePanels created, got %d", count)
		}
	})

	// Non-owner importing mixed AdminRole + MemberRole persists only MemberRole.
	t.Run("mod_mixed_imports_only_valid_role", func(t *testing.T) {
		desc := fmt.Sprintf("1: <@&%s>\n2: <@&%s>", adminRole.ID, memberRole.ID)
		ev, _ := makeImportCommandEvent(t, client, guildID, modUserID, []snowflake.ID{modRole.ID}, modPerms, desc)
		if err := importCmd.CommandHandler()(ev); err != nil {
			t.Fatalf("expected mixed import with valid MemberRole to succeed, got: %v", err)
		}
		var panels []models.RolePanel
		if err := gdb.Where("guild_id = ?", guildID).Find(&panels).Error; err != nil {
			t.Fatalf("find panels: %v", err)
		}
		if len(panels) != 1 {
			t.Fatalf("expected 1 RolePanel, got %d", len(panels))
		}
		if slices.ContainsFunc(panels[0].Roles, func(r models.Role) bool { return r.ID == adminRole.ID }) {
			t.Fatal("expected AdminRole not to be included in imported RolePanel")
		}
		if !slices.ContainsFunc(panels[0].Roles, func(r models.Role) bool { return r.ID == memberRole.ID }) {
			t.Fatal("expected MemberRole to be included in imported RolePanel")
		}
	})

	// Guild owner importing AdminRole succeeds.
	t.Run("owner_imports_admin_role", func(t *testing.T) {
		desc := fmt.Sprintf("1: <@&%s>", adminRole.ID)
		ev, _ := makeImportCommandEvent(t, client, guildID, ownerID, nil, discord.PermissionsAll, desc)
		if err := importCmd.CommandHandler()(ev); err != nil {
			t.Fatalf("expected guild owner import of AdminRole to succeed, got: %v", err)
		}
		var panels []models.RolePanel
		if err := gdb.Where("guild_id = ?", guildID).Find(&panels).Error; err != nil {
			t.Fatalf("find panels: %v", err)
		}
		foundAdmin := false
		for _, p := range panels {
			if slices.ContainsFunc(p.Roles, func(r models.Role) bool { return r.ID == adminRole.ID }) {
				foundAdmin = true
			}
		}
		if !foundAdmin {
			t.Fatal("expected guild owner import to persist AdminRole")
		}
	})
}
