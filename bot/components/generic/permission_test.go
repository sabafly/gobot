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

package generic_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/permissions"
)

func TestRequirePermissions_DebugUser(t *testing.T) {
	conf := components.Config{
		Debug: components.ConfigDebug{
			DebugUsers: []snowflake.ID{snowflake.ID(999)},
		},
	}
	c := components.New(context.Background(), conf, nil)

	var called bool
	h := generic.RequirePermissions(c, 0, generic.PermissionString("admin"))(func(event *handler.InteractionEvent) error {
		called = true
		return nil
	})

	var interaction discord.ApplicationCommandInteraction
	jsonBlob := `{
		"type": 2,
		"data": {
			"type": 1,
			"name": "admin_cmd",
			"id": "123"
		},
		"user": {
			"id": "999",
			"username": "debuguser"
		}
	}`
	if err := json.Unmarshal([]byte(jsonBlob), &interaction); err != nil {
		t.Fatalf("failed to unmarshal interaction: %v", err)
	}

	ie := &handler.InteractionEvent{
		InteractionCreate: &events.InteractionCreate{
			Interaction: interaction,
		},
		Ctx:  context.Background(),
		Vars: make(map[string]string),
	}

	if err := h(ie); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !called {
		t.Errorf("expected handler to be called for debug user")
	}
}

func TestRequirePermissions_NoPerms(t *testing.T) {
	c := components.New(context.Background(), components.Config{}, nil)

	var called bool
	h := generic.RequirePermissions(c, 0)(func(event *handler.InteractionEvent) error {
		called = true
		return nil
	})

	var interaction discord.ApplicationCommandInteraction
	jsonBlob := `{
		"type": 2,
		"data": {
			"type": 1,
			"name": "public_cmd",
			"id": "123"
		},
		"user": {
			"id": "111",
			"username": "regularuser"
		}
	}`
	if err := json.Unmarshal([]byte(jsonBlob), &interaction); err != nil {
		t.Fatalf("failed to unmarshal interaction: %v", err)
	}

	ie := &handler.InteractionEvent{
		InteractionCreate: &events.InteractionCreate{
			Interaction: interaction,
		},
		Ctx:  context.Background(),
		Vars: make(map[string]string),
	}

	if err := h(ie); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !called {
		t.Errorf("expected handler to be called when no perms required")
	}
}

type testPermCheckEvent struct {
	member  *discord.ResolvedMember
	guildID *snowflake.ID
	user    discord.User
	client  *bot.Client
}

func (e testPermCheckEvent) Member() *discord.ResolvedMember { return e.member }
func (e testPermCheckEvent) GuildID() *snowflake.ID          { return e.guildID }
func (e testPermCheckEvent) User() discord.User              { return e.user }
func (e testPermCheckEvent) Client() *bot.Client             { return e.client }

type permissionTestEnv struct {
	ctx    context.Context
	db     *gorm.DB
	c      *components.Components
	client *bot.Client
}

func createSQLiteTable(t *testing.T, gdb *gorm.DB, model any) {
	t.Helper()

	stmt := &gorm.Statement{DB: gdb}
	if err := stmt.Parse(model); err != nil {
		t.Fatalf("failed to parse schema for %T: %v", model, err)
	}
	var cols, pks []string
	hasAutoIncPK := false
	for _, f := range stmt.Schema.Fields {
		if f.DBName == "" {
			continue
		}
		if f.PrimaryKey && f.AutoIncrement {
			cols = append(cols, fmt.Sprintf("`%s` INTEGER PRIMARY KEY AUTOINCREMENT", f.DBName))
			hasAutoIncPK = true
			continue
		}
		if f.PrimaryKey {
			pks = append(pks, fmt.Sprintf("`%s`", f.DBName))
		}
		colType := "TEXT"
		if f.DataType == schema.Time {
			colType = "DATETIME"
		}
		cols = append(cols, fmt.Sprintf("`%s` %s", f.DBName, colType))
	}
	pkClause := ""
	if !hasAutoIncPK && len(pks) > 0 {
		pkClause = fmt.Sprintf(", PRIMARY KEY (%s)", strings.Join(pks, ", "))
	}
	if err := gdb.Exec(fmt.Sprintf("CREATE TABLE `%s` (%s%s)", stmt.Schema.Table, strings.Join(cols, ", "), pkClause)).Error; err != nil {
		t.Fatalf("failed to create sqlite table %s: %v", stmt.Schema.Table, err)
	}
}

func newPermissionTestEnv(t *testing.T) *permissionTestEnv {
	t.Helper()

	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	createSQLiteTable(t, gdb, &models.User{})
	createSQLiteTable(t, gdb, &models.Guild{})
	createSQLiteTable(t, gdb, &models.Member{})

	ctx := context.Background()
	c := components.New(ctx, components.Config{}, &database.DB{DB: gdb})
	client := &bot.Client{
		Caches: cache.New(cache.WithCaches(cache.FlagsAll)),
	}

	return &permissionTestEnv{
		ctx:    ctx,
		db:     gdb,
		c:      c,
		client: client,
	}
}

func (env *permissionTestEnv) seedGuild(t *testing.T, guildID snowflake.ID, rolePerms map[snowflake.ID]permissions.Permission, roles ...discord.Role) {
	t.Helper()

	guild := models.Guild{
		ID:          guildID,
		Name:        "test-guild",
		Permissions: rolePerms,
	}
	if err := env.db.Create(&guild).Error; err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}

	env.client.Caches.AddGuild(discord.CacheGuild{
		Guild: discord.Guild{
			ID:   guildID,
			Name: "test-guild",
		},
	})
	// Always register @everyone role at position 0.
	env.client.Caches.AddRole(discord.Role{
		ID:       guildID,
		GuildID:  guildID,
		Name:     "@everyone",
		Position: 0,
	})
	for _, role := range roles {
		env.client.Caches.AddRole(role)
	}
}

func (env *permissionTestEnv) seedMember(t *testing.T, guildID, userID snowflake.ID, perm permissions.Permission) {
	t.Helper()

	user := models.User{ID: userID}
	if err := env.db.FirstOrCreate(&user).Error; err != nil {
		t.Fatalf("failed to create user: %v", err)
	}

	member := models.Member{
		GuildID:    guildID,
		UserID:     userID,
		Permission: perm,
	}
	if err := env.db.Create(&member).Error; err != nil {
		t.Fatalf("failed to create member: %v", err)
	}
}

func (env *permissionTestEnv) newEvent(guildID, userID snowflake.ID, roleIDs []snowflake.ID) generic.PermCheckEvent {
	user := discord.User{
		ID:       userID,
		Username: "tester",
	}
	member := &discord.ResolvedMember{
		Member: discord.Member{
			GuildID: guildID,
			User:    user,
			RoleIDs: roleIDs,
		},
	}
	gid := guildID
	return testPermCheckEvent{
		member:  member,
		guildID: &gid,
		user:    user,
		client:  env.client,
	}
}

func TestCheckEventPermission_ExistingMemberRoleAndEveryoneDenials(t *testing.T) {
	env := newPermissionTestEnv(t)

	guildID := snowflake.ID(1000)
	restrictedRoleID := snowflake.ID(2000)
	userID := snowflake.ID(3000)

	var everyonePerm permissions.Permission
	everyonePerm.Set("currency.give", false)

	var restrictedPerm permissions.Permission
	restrictedPerm.Set("play.fx", false)

	env.seedGuild(t, guildID, map[snowflake.ID]permissions.Permission{
		guildID:          everyonePerm,
		restrictedRoleID: restrictedPerm,
	}, discord.Role{
		ID:       restrictedRoleID,
		GuildID:  guildID,
		Name:     "restricted",
		Position: 1,
	})

	// Existing member row with empty Permission (e.g. auto-created by level system).
	env.seedMember(t, guildID, userID, permissions.Permission{})

	event := env.newEvent(guildID, userID, []snowflake.ID{restrictedRoleID})

	everyoneAllowed := generic.CheckEventPermission(env.ctx, event, env.c, []generic.Permission{generic.PermissionDefaultString("currency.give")}, 0)
	if everyoneAllowed {
		t.Errorf("expected @everyone denial on currency.give to block existing member with empty permissions")
	}

	roleAllowed := generic.CheckEventPermission(env.ctx, event, env.c, []generic.Permission{generic.PermissionDefaultString("play.fx")}, 0)
	if roleAllowed {
		t.Errorf("expected role denial on play.fx to block existing member with empty permissions")
	}
}

func TestCheckEventPermission_ExplicitMemberAllowOverridesRoleDenial(t *testing.T) {
	env := newPermissionTestEnv(t)

	guildID := snowflake.ID(1001)
	restrictedRoleID := snowflake.ID(2001)
	trustedUserID := snowflake.ID(3001)
	otherUserID := snowflake.ID(3002)

	var everyonePerm permissions.Permission
	everyonePerm.Set("play.fx", false)

	var restrictedPerm permissions.Permission
	restrictedPerm.Set("play.fx", false)

	env.seedGuild(t, guildID, map[snowflake.ID]permissions.Permission{
		guildID:          everyonePerm,
		restrictedRoleID: restrictedPerm,
	}, discord.Role{
		ID:       restrictedRoleID,
		GuildID:  guildID,
		Name:     "restricted",
		Position: 1,
	})

	var trustedPerm permissions.Permission
	trustedPerm.Set("play.fx", true)
	env.seedMember(t, guildID, trustedUserID, trustedPerm)
	env.seedMember(t, guildID, otherUserID, permissions.Permission{})

	trustedEvent := env.newEvent(guildID, trustedUserID, []snowflake.ID{restrictedRoleID})
	if !generic.CheckEventPermission(env.ctx, trustedEvent, env.c, []generic.Permission{generic.PermissionDefaultString("play.fx")}, 0) {
		t.Errorf("expected explicit member allow to override role and @everyone denial")
	}

	otherEvent := env.newEvent(guildID, otherUserID, []snowflake.ID{restrictedRoleID})
	if generic.CheckEventPermission(env.ctx, otherEvent, env.c, []generic.Permission{generic.PermissionDefaultString("play.fx")}, 0) {
		t.Errorf("expected other existing member without explicit allow to remain blocked")
	}
}

func TestCheckEventPermission_ExplicitMemberDenyOverridesRoleAllowAndDefault(t *testing.T) {
	env := newPermissionTestEnv(t)

	guildID := snowflake.ID(1002)
	allowedRoleID := snowflake.ID(2002)
	userID := snowflake.ID(3003)

	var allowedRolePerm permissions.Permission
	allowedRolePerm.Set("play.fx", true)
	allowedRolePerm.Set("bet.admin", true)

	env.seedGuild(t, guildID, map[snowflake.ID]permissions.Permission{
		allowedRoleID: allowedRolePerm,
	}, discord.Role{
		ID:       allowedRoleID,
		GuildID:  guildID,
		Name:     "allowed",
		Position: 2,
	})

	var memberPerm permissions.Permission
	memberPerm.Set("play.fx", false)
	memberPerm.Set("bet.admin", false)
	env.seedMember(t, guildID, userID, memberPerm)

	event := env.newEvent(guildID, userID, []snowflake.ID{allowedRoleID})

	if generic.CheckEventPermission(env.ctx, event, env.c, []generic.Permission{generic.PermissionDefaultString("play.fx")}, 0) {
		t.Errorf("expected explicit member deny to block default-enabled permission even when role allows it")
	}
	if generic.CheckEventPermission(env.ctx, event, env.c, []generic.Permission{generic.PermissionString("bet.admin")}, 0) {
		t.Errorf("expected explicit member deny to block default-disabled permission even when role allows it")
	}
}

func TestCheckEventPermission_DefaultFallbackWhenNoRules(t *testing.T) {
	env := newPermissionTestEnv(t)

	guildID := snowflake.ID(1003)
	userID := snowflake.ID(3004)

	env.seedGuild(t, guildID, map[snowflake.ID]permissions.Permission{})
	env.seedMember(t, guildID, userID, permissions.Permission{})

	event := env.newEvent(guildID, userID, nil)

	if !generic.CheckEventPermission(env.ctx, event, env.c, []generic.Permission{generic.PermissionDefaultString("currency.give")}, 0) {
		t.Errorf("expected default-enabled permission to be allowed when neither member nor roles define it")
	}
	if generic.CheckEventPermission(env.ctx, event, env.c, []generic.Permission{generic.PermissionString("bet.admin")}, 0) {
		t.Errorf("expected default-disabled permission to be denied when neither member nor roles define it")
	}
}

func TestCheckEventPermission_RolePrecedenceWithExistingEmptyMember(t *testing.T) {
	env := newPermissionTestEnv(t)

	guildID := snowflake.ID(1004)
	lowRoleID := snowflake.ID(2004)
	highRoleID := snowflake.ID(2005)
	userID := snowflake.ID(3005)

	var everyonePerm permissions.Permission
	everyonePerm.Set("play.fx", false)

	var lowRolePerm permissions.Permission
	lowRolePerm.Set("play.fx", true)

	var highRolePerm permissions.Permission
	highRolePerm.Set("play.fx", false)

	env.seedGuild(t, guildID, map[snowflake.ID]permissions.Permission{
		guildID:    everyonePerm,
		lowRoleID:  lowRolePerm,
		highRoleID: highRolePerm,
	},
		discord.Role{ID: lowRoleID, GuildID: guildID, Name: "low", Position: 1},
		discord.Role{ID: highRoleID, GuildID: guildID, Name: "high", Position: 5},
	)
	env.seedMember(t, guildID, userID, permissions.Permission{})

	lowOnlyEvent := env.newEvent(guildID, userID, []snowflake.ID{lowRoleID})
	if !generic.CheckEventPermission(env.ctx, lowOnlyEvent, env.c, []generic.Permission{generic.PermissionDefaultString("play.fx")}, 0) {
		t.Errorf("expected higher-position role allow to override @everyone deny")
	}

	bothRolesEvent := env.newEvent(guildID, userID, []snowflake.ID{lowRoleID, highRoleID})
	if generic.CheckEventPermission(env.ctx, bothRolesEvent, env.c, []generic.Permission{generic.PermissionDefaultString("play.fx")}, 0) {
		t.Errorf("expected highest-position role deny to override lower role allow")
	}
}

func TestCheckEventPermission_MultiPermissionORSemantics(t *testing.T) {
	env := newPermissionTestEnv(t)

	guildID := snowflake.ID(1005)
	roleID := snowflake.ID(2006)
	userAllowSecond := snowflake.ID(3006)
	userDenyFirstFallbackSecond := snowflake.ID(3007)
	userDenyBoth := snowflake.ID(3008)

	var everyonePerm permissions.Permission
	everyonePerm.Set("currency.give", false)

	var rolePerm permissions.Permission
	rolePerm.Set("play.fx", true)

	env.seedGuild(t, guildID, map[snowflake.ID]permissions.Permission{
		guildID: everyonePerm,
		roleID:  rolePerm,
	}, discord.Role{
		ID:       roleID,
		GuildID:  guildID,
		Name:     "fx-role",
		Position: 2,
	})

	// Member denies play.fx, explicitly allows currency.give.
	var perm1 permissions.Permission
	perm1.Set("play.fx", false)
	perm1.Set("currency.give", true)
	env.seedMember(t, guildID, userAllowSecond, perm1)

	// Member denies play.fx, has no rule on level.rank (default-enabled, not denied by roles)
	// and no rule on currency.give (denied by @everyone).
	var perm2 permissions.Permission
	perm2.Set("play.fx", false)
	env.seedMember(t, guildID, userDenyFirstFallbackSecond, perm2)

	// Member explicitly denies both play.fx and level.rank.
	var perm3 permissions.Permission
	perm3.Set("play.fx", false)
	perm3.Set("level.rank", false)
	env.seedMember(t, guildID, userDenyBoth, perm3)

	// Case 1: explicit member deny on first perm must not block explicit member allow on second perm.
	event1 := env.newEvent(guildID, userAllowSecond, []snowflake.ID{roleID})
	if !generic.CheckEventPermission(env.ctx, event1, env.c, []generic.Permission{
		generic.PermissionDefaultString("play.fx"),
		generic.PermissionDefaultString("currency.give"),
	}, 0) {
		t.Errorf("expected OR check to allow when second permission is explicitly allowed on member")
	}

	// Case 2: explicit member deny on first perm must not block role/default allow on second perm.
	event2 := env.newEvent(guildID, userDenyFirstFallbackSecond, []snowflake.ID{roleID})
	if !generic.CheckEventPermission(env.ctx, event2, env.c, []generic.Permission{
		generic.PermissionDefaultString("play.fx"),
		generic.PermissionDefaultString("level.rank"),
	}, 0) {
		t.Errorf("expected OR check to allow when second permission falls through to default-enabled")
	}

	// Case 3: explicit member deny on play.fx must NOT be overridden by role's allow on play.fx
	// when the second permission (currency.give) is denied by @everyone.
	if generic.CheckEventPermission(env.ctx, event2, env.c, []generic.Permission{
		generic.PermissionDefaultString("play.fx"),
		generic.PermissionDefaultString("currency.give"),
	}, 0) {
		t.Errorf("expected OR check to deny when first perm is denied on member (despite role allow) and second perm is denied by @everyone")
	}

	// Case 4: explicit member deny on all permissions returns false.
	event3 := env.newEvent(guildID, userDenyBoth, []snowflake.ID{roleID})
	if generic.CheckEventPermission(env.ctx, event3, env.c, []generic.Permission{
		generic.PermissionDefaultString("play.fx"),
		generic.PermissionDefaultString("level.rank"),
	}, 0) {
		t.Errorf("expected OR check to deny when all permissions are explicitly denied on member")
	}
}
