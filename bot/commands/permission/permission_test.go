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
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/xppoint"
)

func createPermissionTestTable(db *gorm.DB, model any) error {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil {
		return err
	}
	tableName := stmt.Schema.Table
	var columns []string
	var pks []string
	hasAutoIncPK := false
	for _, field := range stmt.Schema.Fields {
		if field.DBName == "" {
			continue
		}
		if field.PrimaryKey && field.AutoIncrement {
			columns = append(columns, fmt.Sprintf("`%s` INTEGER PRIMARY KEY AUTOINCREMENT", field.DBName))
			hasAutoIncPK = true
			continue
		}
		colType := "TEXT"
		switch field.DataType {
		case "time":
			colType = "DATETIME"
		case "int", "uint":
			colType = "INTEGER"
		case "bool":
			colType = "BOOLEAN"
		}
		if field.PrimaryKey {
			pks = append(pks, fmt.Sprintf("`%s`", field.DBName))
		}
		columns = append(columns, fmt.Sprintf("`%s` %s", field.DBName, colType))
	}
	var pkConstraint string
	if !hasAutoIncPK && len(pks) > 0 {
		pkConstraint = fmt.Sprintf(", PRIMARY KEY (%s)", strings.Join(pks, ", "))
	}
	query := fmt.Sprintf("CREATE TABLE `%s` (%s%s)", tableName, strings.Join(columns, ", "), pkConstraint)
	return db.Exec(query).Error
}

func setupPermissionTestDB(t *testing.T) (*components.Components, *gorm.DB) {
	t.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Member{}} {
		if err := createPermissionTestTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return c, gdb
}

func makeRolePermissionEvent(
	t *testing.T,
	subcommand string,
	guildID snowflake.ID,
	roleID snowflake.ID,
	perm string,
	value *bool,
) *events.ApplicationCommandInteractionCreate {
	t.Helper()

	subOpts := []map[string]any{
		{
			"name":  "target",
			"type":  int(discord.ApplicationCommandOptionTypeMentionable),
			"value": roleID.String(),
		},
		{
			"name":  "permission",
			"type":  int(discord.ApplicationCommandOptionTypeString),
			"value": perm,
		},
	}
	if value != nil {
		subOpts = append(subOpts, map[string]any{
			"name":  "value",
			"type":  int(discord.ApplicationCommandOptionTypeBool),
			"value": *value,
		})
	}

	payload, err := json.Marshal(map[string]any{
		"id":             "8000001",
		"application_id": "8000000",
		"type":           int(discord.InteractionTypeApplicationCommand),
		"token":          "permission-test-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel": map[string]any{
			"id":   "8000002",
			"type": 0,
		},
		"member": map[string]any{
			"user": map[string]any{
				"id":       "8000003",
				"username": "admin",
			},
			"roles":       []string{},
			"permissions": "8",
		},
		"data": map[string]any{
			"id":   "8000004",
			"name": "permission",
			"type": int(discord.ApplicationCommandTypeSlash),
			"options": []map[string]any{
				{
					"name":    subcommand,
					"type":    int(discord.ApplicationCommandOptionTypeSubCommand),
					"options": subOpts,
				},
			},
			"resolved": map[string]any{
				"roles": map[string]any{
					roleID.String(): map[string]any{
						"id":       roleID.String(),
						"name":     "TestRole",
						"position": 1,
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

	client := &bot.Client{ApplicationID: snowflake.ID(8000000)}
	return &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}
}

func makeMemberPermissionEvent(
	t *testing.T,
	subcommand string,
	guildID snowflake.ID,
	targetUser discord.User,
	perm string,
	value *bool,
) *events.ApplicationCommandInteractionCreate {
	t.Helper()

	subOpts := []map[string]any{
		{
			"name":  "target",
			"type":  int(discord.ApplicationCommandOptionTypeMentionable),
			"value": targetUser.ID.String(),
		},
		{
			"name":  "permission",
			"type":  int(discord.ApplicationCommandOptionTypeString),
			"value": perm,
		},
	}
	if value != nil {
		subOpts = append(subOpts, map[string]any{
			"name":  "value",
			"type":  int(discord.ApplicationCommandOptionTypeBool),
			"value": *value,
		})
	}

	payload, err := json.Marshal(map[string]any{
		"id":             "8000011",
		"application_id": "8000000",
		"type":           int(discord.InteractionTypeApplicationCommand),
		"token":          "permission-member-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel": map[string]any{
			"id":   "8000002",
			"type": 0,
		},
		"member": map[string]any{
			"user": map[string]any{
				"id":       "8000003",
				"username": "admin",
			},
			"roles":       []string{},
			"permissions": "8",
		},
		"data": map[string]any{
			"id":   "8000004",
			"name": "permission",
			"type": int(discord.ApplicationCommandTypeSlash),
			"options": []map[string]any{
				{
					"name":    subcommand,
					"type":    int(discord.ApplicationCommandOptionTypeSubCommand),
					"options": subOpts,
				},
			},
			"resolved": map[string]any{
				"users": map[string]any{
					targetUser.ID.String(): map[string]any{
						"id":       targetUser.ID.String(),
						"username": targetUser.Username,
					},
				},
				"members": map[string]any{
					targetUser.ID.String(): map[string]any{
						"roles": []string{},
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

	client := &bot.Client{ApplicationID: snowflake.ID(8000000)}
	return &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}
}

func runHandler(t *testing.T, c *components.Components, path string, event *events.ApplicationCommandInteractionCreate) {
	t.Helper()
	cmd := buildCommand()
	h, ok := cmd.CommandHandlers[path]
	if !ok {
		t.Fatalf("handler %q not found", path)
	}
	ph, ok := h.(generic.PCommandHandler)
	if !ok {
		t.Fatalf("handler %q has unexpected type %T", path, h)
	}
	if err := ph.CommandHandler(c, event); err != nil {
		t.Fatalf("handler %q returned error: %v", path, err)
	}
}

func TestRolePermissionSetUnset_OnNewGuild(t *testing.T) {
	c, gdb := setupPermissionTestDB(t)
	ownerID := snowflake.ID(10001)
	guildID := snowflake.ID(20001)
	roleID := snowflake.ID(30001)
	otherRoleID := snowflake.ID(30002)

	if err := gdb.Create(&models.User{ID: ownerID, Name: "Owner"}).Error; err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if _, err := c.GuildCreate(context.Background(), ownerID, &discord.Guild{
		ID:      guildID,
		Name:    "NewGuild",
		OwnerID: ownerID,
	}); err != nil {
		t.Fatalf("GuildCreate: %v", err)
	}

	// Set permissions on roleID and otherRoleID.
	allow := true
	runHandler(t, c, "/permission/set", makeRolePermissionEvent(t, "set", guildID, roleID, "level.rank", &allow))
	runHandler(t, c, "/permission/set", makeRolePermissionEvent(t, "set", guildID, otherRoleID, "bet.create", &allow))

	var guild models.Guild
	if err := gdb.First(&guild, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild: %v", err)
	}
	if !guild.Permissions[roleID].Enabled("level.rank") {
		t.Fatalf("expected level.rank enabled for role %d, got %+v", roleID, guild.Permissions)
	}
	if !guild.Permissions[otherRoleID].Enabled("bet.create") {
		t.Fatalf("expected bet.create enabled for otherRole %d, got %+v", otherRoleID, guild.Permissions)
	}

	// Unset permission on roleID and verify otherRoleID is untouched.
	runHandler(t, c, "/permission/unset", makeRolePermissionEvent(t, "unset", guildID, roleID, "level.rank", nil))

	var afterUnset models.Guild
	if err := gdb.First(&afterUnset, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild after unset: %v", err)
	}
	if afterUnset.Permissions[roleID].Enabled("level.rank") {
		t.Fatalf("expected level.rank unset for role %d", roleID)
	}
	if !afterUnset.Permissions[otherRoleID].Enabled("bet.create") {
		t.Fatalf("expected otherRole %d permission to remain intact", otherRoleID)
	}
}

func TestRolePermissionSetUnset_OnNullPermissionsGuild(t *testing.T) {
	c, gdb := setupPermissionTestDB(t)
	guildID := snowflake.ID(20002)
	roleID := snowflake.ID(30011)
	missingRoleID := snowflake.ID(30012)

	// Simulate an existing production guild whose permissions column stores JSON null.
	if err := gdb.Exec(
		"INSERT INTO guilds (id, name, locale, locale_override, permissions, bump_enabled, remind_count) VALUES (?, ?, ?, ?, ?, ?, ?)",
		guildID, "LegacyGuild", "ja", "en-US", "null", true, 7,
	).Error; err != nil {
		t.Fatalf("insert legacy guild: %v", err)
	}

	// Unsetting a role that has no entry on a guild with null permissions must not panic.
	runHandler(t, c, "/permission/unset", makeRolePermissionEvent(t, "unset", guildID, missingRoleID, "level.rank", nil))

	// Setting a permission on a guild that had null permissions must succeed.
	deny := false
	runHandler(t, c, "/permission/set", makeRolePermissionEvent(t, "set", guildID, roleID, "level.rank", &deny))

	var guild models.Guild
	if err := gdb.First(&guild, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild: %v", err)
	}
	if !guild.Permissions[roleID].Disabled("level.rank") {
		t.Fatalf("expected level.rank disabled for role %d, got %+v", roleID, guild.Permissions)
	}

	// Unsetting an unrelated missing role must not corrupt roleID's permission.
	runHandler(t, c, "/permission/unset", makeRolePermissionEvent(t, "unset", guildID, missingRoleID, "other.perm", nil))

	var afterMissingUnset models.Guild
	if err := gdb.First(&afterMissingUnset, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild: %v", err)
	}
	if !afterMissingUnset.Permissions[roleID].Disabled("level.rank") {
		t.Fatalf("expected role %d permission preserved after unsetting missing role", roleID)
	}
}

func TestMemberPermissionSetUnset(t *testing.T) {
	c, gdb := setupPermissionTestDB(t)
	guildID := snowflake.ID(20003)
	user := discord.User{ID: snowflake.ID(40001), Username: "alice"}

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "MemberGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	// Default value (nil bool option) should set permission to true.
	runHandler(t, c, "/permission/set", makeMemberPermissionEvent(t, "set", guildID, user, "moderation.kick", nil))

	var member models.Member
	if err := gdb.Where("guild_id = ? AND user_id = ?", guildID, user.ID).First(&member).Error; err != nil {
		t.Fatalf("reload member: %v", err)
	}
	if !member.Permission.Enabled("moderation.kick") {
		t.Fatalf("expected moderation.kick enabled, got %q", member.Permission.String())
	}

	// Explicit false should deny the permission.
	deny := false
	runHandler(t, c, "/permission/set", makeMemberPermissionEvent(t, "set", guildID, user, "moderation.kick", &deny))

	if err := gdb.Where("guild_id = ? AND user_id = ?", guildID, user.ID).First(&member).Error; err != nil {
		t.Fatalf("reload member after deny: %v", err)
	}
	if !member.Permission.Disabled("moderation.kick") {
		t.Fatalf("expected moderation.kick disabled, got %q", member.Permission.String())
	}

	// Unset should remove the permission entry.
	runHandler(t, c, "/permission/unset", makeMemberPermissionEvent(t, "unset", guildID, user, "moderation.kick", nil))

	if err := gdb.Where("guild_id = ? AND user_id = ?", guildID, user.ID).First(&member).Error; err != nil {
		t.Fatalf("reload member after unset: %v", err)
	}
	if member.Permission.Enabled("moderation.kick") || member.Permission.Disabled("moderation.kick") {
		t.Fatalf("expected moderation.kick unset, got %q", member.Permission.String())
	}
}

func TestPermissionUpdates_PreserveUnrelatedColumns(t *testing.T) {
	c, gdb := setupPermissionTestDB(t)
	guildID := snowflake.ID(20004)
	roleID := snowflake.ID(30021)
	user := discord.User{ID: snowflake.ID(40002), Username: "bob"}

	if err := gdb.Create(&models.Guild{
		ID:             guildID,
		Name:           "OriginalName",
		LocaleOverride: discord.LocaleEnglishUS,
		BumpEnabled:    true,
		RemindCount:    42,
	}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: user.ID, Name: user.Username}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := gdb.Create(&models.Member{
		GuildID:      guildID,
		UserID:       user.ID,
		XP:           xppoint.XP(1500),
		MessageCount: 99,
	}).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}

	// Track UPDATE SQL statements to ensure only the target permission column is updated.
	var updateSQLs []string
	if err := gdb.Callback().Update().After("gorm:update").Register("test_capture_permission_updates", func(tx *gorm.DB) {
		updateSQLs = append(updateSQLs, tx.Statement.SQL.String())
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() { _ = gdb.Callback().Update().Remove("test_capture_permission_updates") }()

	allow := true
	runHandler(t, c, "/permission/set", makeRolePermissionEvent(t, "set", guildID, roleID, "level.rank", &allow))
	runHandler(t, c, "/permission/set", makeMemberPermissionEvent(t, "set", guildID, user, "level.rank", &allow))

	if len(updateSQLs) != 2 {
		t.Fatalf("expected 2 column-scoped UPDATE statements, got %d: %v", len(updateSQLs), updateSQLs)
	}
	if strings.Contains(updateSQLs[0], "remind_count") || strings.Contains(updateSQLs[0], "name") {
		t.Fatalf("expected guild UPDATE to only touch permissions column, got SQL: %s", updateSQLs[0])
	}
	if !strings.Contains(updateSQLs[0], "permissions") {
		t.Fatalf("expected guild UPDATE to touch permissions column, got SQL: %s", updateSQLs[0])
	}
	if strings.Contains(updateSQLs[1], "xp") || strings.Contains(updateSQLs[1], "message_count") {
		t.Fatalf("expected member UPDATE to only touch permission column, got SQL: %s", updateSQLs[1])
	}
	if !strings.Contains(updateSQLs[1], "permission") {
		t.Fatalf("expected member UPDATE to touch permission column, got SQL: %s", updateSQLs[1])
	}

	var guild models.Guild
	if err := gdb.First(&guild, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild: %v", err)
	}
	if guild.Name != "OriginalName" || guild.LocaleOverride != discord.LocaleEnglishUS || !guild.BumpEnabled || guild.RemindCount != 42 {
		t.Fatalf("unrelated guild columns were modified: %+v", guild)
	}

	var member models.Member
	if err := gdb.Where("guild_id = ? AND user_id = ?", guildID, user.ID).First(&member).Error; err != nil {
		t.Fatalf("reload member: %v", err)
	}
	if member.XP != xppoint.XP(1500) || member.MessageCount != 99 {
		t.Fatalf("unrelated member columns were modified: xp=%d message_count=%d", member.XP, member.MessageCount)
	}
}
