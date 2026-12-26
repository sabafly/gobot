package components_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/permissions"
)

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
		if field.DataType == "time" {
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

func TestOnGuildUpdateAndOnUserUpdate(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	ctx := context.Background()
	c := components.New(ctx, components.Config{}, dbWrapper)

	guildID := snowflake.ID(12345)
	userID := snowflake.ID(67890)

	// Create initial records
	initialGuild := models.Guild{ID: guildID, Name: "Old Guild Name"}
	if err := gdb.Create(&initialGuild).Error; err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}

	initialUser := models.User{ID: userID, Name: "Old User Name"}
	if err := gdb.Create(&initialUser).Error; err != nil {
		t.Fatalf("failed to create user: %v", err)
	}

	// Trigger Guild Update Event
	guildUpdateHandler := c.OnGuildUpdate()
	guildUpdateHandler(&events.GuildUpdate{
		Guild: discord.Guild{
			ID:   guildID,
			Name: "New Guild Name",
		},
	})

	// Verify Guild Name updated
	var updatedGuild models.Guild
	if err := gdb.First(&updatedGuild, "id = ?", guildID).Error; err != nil {
		t.Fatalf("failed to find guild: %v", err)
	}
	if updatedGuild.Name != "New Guild Name" {
		t.Errorf("expected guild name to be 'New Guild Name', got '%s'", updatedGuild.Name)
	}

	// Trigger User Update Event
	userUpdateHandler := c.OnUserUpdate()
	userUpdateHandler(&events.UserUpdate{
		GenericUser: &events.GenericUser{
			User: discord.User{
				ID:         userID,
				GlobalName: new("New User Name"),
			},
		},
	})

	// Verify User Name updated
	var updatedUser models.User
	if err := gdb.First(&updatedUser, "id = ?", userID).Error; err != nil {
		t.Fatalf("failed to find user: %v", err)
	}
	if updatedUser.Name != "New User Name" {
		t.Errorf("expected user name to be 'New User Name', got '%s'", updatedUser.Name)
	}
}

func TestGuildLocaleOverride_And_ResolvePriority(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	ctx := context.Background()
	c := components.New(ctx, components.Config{}, &database.DB{DB: gdb})
	guildID := snowflake.ID(555001)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "NonCommunityGuild", BumpEnabled: true}).Error; err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}

	if got := c.GuildLocaleOverride(ctx, guildID); got != "" {
		t.Fatalf("expected empty initial override, got %q", got)
	}

	client := &bot.Client{
		Caches: cache.New(cache.WithCaches(cache.FlagsAll)),
	}
	client.Caches.AddGuild(discord.CacheGuild{
		ID:              guildID,
		Name:            "NonCommunityGuild",
		PreferredLocale: "en-US",
	})

	// 1. Without override, Discord PreferredLocale (en-US) wins over fallback.
	enLoc := discord.LocaleEnglishUS
	if got := c.ResolveGuildLocaleWithInteraction(ctx, client, guildID, &enLoc, discord.LocaleJapanese); got != discord.LocaleEnglishUS {
		t.Fatalf("expected Discord PreferredLocale en-US without override, got %q", got)
	}

	// 2. DB override ("ja") beats both Discord PreferredLocale and interaction GuildLocale, and preserves other fields.
	if err := c.SetGuildLocaleOverride(ctx, guildID, discord.LocaleJapanese); err != nil {
		t.Fatalf("SetGuildLocaleOverride(ja) failed: %v", err)
	}
	if got := c.GuildLocaleOverride(ctx, guildID); got != discord.LocaleJapanese {
		t.Fatalf("expected stored override ja, got %q", got)
	}
	var stored models.Guild
	if err := gdb.First(&stored, "id = ?", guildID).Error; err != nil {
		t.Fatalf("failed to reload guild: %v", err)
	}
	if stored.Name != "NonCommunityGuild" || !stored.BumpEnabled {
		t.Fatalf("expected non-override guild fields preserved, got name=%q bump_enabled=%v", stored.Name, stored.BumpEnabled)
	}
	if got := c.ResolveGuildLocale(ctx, client, guildID, discord.LocaleEnglishUS); got != discord.LocaleJapanese {
		t.Fatalf("expected ResolveGuildLocale ja override, got %q", got)
	}
	if got := c.ResolveGuildLocaleWithInteraction(ctx, client, guildID, &enLoc, discord.LocaleEnglishUS); got != discord.LocaleJapanese {
		t.Fatalf("expected ResolveGuildLocaleWithInteraction ja override, got %q", got)
	}

	// 3. Setting override on a previously unseen guild creates the row cleanly.
	newGuildID := snowflake.ID(555002)
	if err := c.SetGuildLocaleOverride(ctx, newGuildID, discord.LocaleEnglishUS); err != nil {
		t.Fatalf("SetGuildLocaleOverride on new guild failed: %v", err)
	}
	if got := c.GuildLocaleOverride(ctx, newGuildID); got != discord.LocaleEnglishUS {
		t.Fatalf("expected new guild override en-US, got %q", got)
	}

	// 4. Clearing override restores fallback priority (PreferredLocale -> interactionGuildLocale -> fallback -> default).
	if err := c.SetGuildLocaleOverride(ctx, guildID, ""); err != nil {
		t.Fatalf("SetGuildLocaleOverride(empty) failed: %v", err)
	}
	if got := c.GuildLocaleOverride(ctx, guildID); got != "" {
		t.Fatalf("expected cleared override to be empty, got %q", got)
	}
	if got := c.ResolveGuildLocaleWithInteraction(ctx, client, guildID, &enLoc, discord.LocaleJapanese); got != discord.LocaleEnglishUS {
		t.Fatalf("expected PreferredLocale en-US after reset, got %q", got)
	}
	if got := c.ResolveGuildLocaleWithInteraction(ctx, nil, guildID, &enLoc, discord.LocaleJapanese); got != discord.LocaleEnglishUS {
		t.Fatalf("expected interaction GuildLocale en-US when client is nil, got %q", got)
	}
	if got := c.ResolveGuildLocaleWithInteraction(ctx, nil, guildID, nil, discord.LocaleEnglishUS); got != discord.LocaleEnglishUS {
		t.Fatalf("expected explicit fallback en-US, got %q", got)
	}
	if got := c.ResolveGuildLocaleWithInteraction(ctx, nil, guildID, nil, ""); got != i18n.DefaultLocale() {
		t.Fatalf("expected i18n.DefaultLocale() %q, got %q", i18n.DefaultLocale(), got)
	}

	// 5. RegisterGuildLocaleChangeHook receives notifications.
	var hookGuild snowflake.ID
	var hookLocale discord.Locale
	c.RegisterGuildLocaleChangeHook(func(_ context.Context, _ *bot.Client, gid snowflake.ID, loc discord.Locale) {
		hookGuild = gid
		hookLocale = loc
	})
	c.NotifyGuildLocaleChanged(ctx, client, guildID, discord.LocaleJapanese)
	if hookGuild != guildID || hookLocale != discord.LocaleJapanese {
		t.Fatalf("unexpected hook args: guild=%d locale=%q", hookGuild, hookLocale)
	}

	// 6. Cache avoids repeated SELECT queries (including for empty override) and updates write-through.
	var selectCount int
	if err := gdb.Callback().Query().Before("gorm:query").Register("test_count_guild_queries", func(_ *gorm.DB) {
		selectCount++
	}); err != nil {
		t.Fatalf("failed to register query callback: %v", err)
	}
	defer func() { _ = gdb.Callback().Query().Remove("test_count_guild_queries") }()

	uncachedGuild := snowflake.ID(555003)
	if err := gdb.Create(&models.Guild{ID: uncachedGuild, Name: "CachedGuild", BumpEnabled: true}).Error; err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}
	selectCount = 0
	if got := c.GuildLocaleOverride(ctx, uncachedGuild); got != "" {
		t.Fatalf("expected empty initial override, got %q", got)
	}
	if selectCount != 1 {
		t.Fatalf("expected 1 DB query on cold cache miss, got %d", selectCount)
	}
	if got := c.GuildLocaleOverride(ctx, uncachedGuild); got != "" {
		t.Fatalf("expected cached empty override, got %q", got)
	}
	if selectCount != 1 {
		t.Fatalf("expected 0 extra DB queries on empty cache hit, got %d total", selectCount)
	}
	if err := c.SetGuildLocaleOverride(ctx, uncachedGuild, discord.LocaleEnglishUS); err != nil {
		t.Fatalf("SetGuildLocaleOverride failed: %v", err)
	}
	selectBeforeCachedRead := selectCount
	if got := c.GuildLocaleOverride(ctx, uncachedGuild); got != discord.LocaleEnglishUS {
		t.Fatalf("expected cached override en-US, got %q", got)
	}
	if selectCount != selectBeforeCachedRead {
		t.Fatalf("expected 0 DB queries after write-through SetGuildLocaleOverride, got +%d", selectCount-selectBeforeCachedRead)
	}
	var preserved models.Guild
	if err := gdb.First(&preserved, "id = ?", uncachedGuild).Error; err != nil {
		t.Fatalf("reload guild failed: %v", err)
	}
	if preserved.Name != "CachedGuild" || !preserved.BumpEnabled || preserved.LocaleOverride != discord.LocaleEnglishUS {
		t.Fatalf("expected atomic upsert to preserve Name/BumpEnabled, got %+v", preserved)
	}
}

func TestOnGuildLeave_CascadeCleanupAndLocaleCacheEviction(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	if err := gdb.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
		t.Fatalf("failed to enable foreign_keys: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	// Simulate a deployed database with restricting (ON DELETE NO ACTION) foreign keys on
	// currencies, fx_positions, and fx_orders, plus a nullable guild_id FK on word_suffixes.
	ddls := []string{
		`CREATE TABLE currencies (user_id INTEGER NOT NULL, guild_id INTEGER NOT NULL, points INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (user_id, guild_id), FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE NO ACTION, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)`,
		`CREATE TABLE fx_positions (id TEXT PRIMARY KEY, user_id INTEGER NOT NULL, guild_id INTEGER NOT NULL, symbol TEXT NOT NULL, direction TEXT NOT NULL, entry_price REAL NOT NULL, margin INTEGER NOT NULL, initial_margin INTEGER NOT NULL DEFAULT 0, leverage INTEGER NOT NULL, margin_call_notified INTEGER NOT NULL DEFAULT 0, created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE NO ACTION, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)`,
		`CREATE TABLE fx_orders (id TEXT PRIMARY KEY, user_id INTEGER NOT NULL, guild_id INTEGER NOT NULL, symbol TEXT NOT NULL, direction TEXT NOT NULL, order_type TEXT NOT NULL, target_price REAL NOT NULL, margin INTEGER NOT NULL, leverage INTEGER NOT NULL, created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, expected_price REAL NOT NULL DEFAULT 0, slippage_tolerance REAL NOT NULL DEFAULT 0, execute_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE NO ACTION, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)`,
		`CREATE TABLE word_suffixes (id TEXT PRIMARY KEY, suffix TEXT NOT NULL, guild_id INTEGER NULL, owner_id INTEGER NOT NULL, rule TEXT DEFAULT 'webhook', FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION, FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE NO ACTION)`,
	}
	for _, ddl := range ddls {
		if err := gdb.Exec(ddl).Error; err != nil {
			t.Fatalf("exec ddl %q: %v", ddl, err)
		}
	}

	ctx := context.Background()
	c := components.New(ctx, components.Config{}, &database.DB{DB: gdb})

	userID := snowflake.ID(10001)
	leavingGuildID := snowflake.ID(20001)
	stayingGuildID := snowflake.ID(20002)

	if err := gdb.Create(&models.User{ID: userID, Name: "Alice"}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	for _, g := range []models.Guild{
		{ID: leavingGuildID, Name: "LeavingGuild"},
		{ID: stayingGuildID, Name: "StayingGuild"},
	} {
		if err := gdb.Create(&g).Error; err != nil {
			t.Fatalf("seed guild %d: %v", g.ID, err)
		}
	}
	for _, stmt := range []string{
		fmt.Sprintf(`INSERT INTO currencies (user_id, guild_id, points) VALUES (%d, %d, 100), (%d, %d, 200)`, userID, leavingGuildID, userID, stayingGuildID),
		fmt.Sprintf(`INSERT INTO fx_positions (id, user_id, guild_id, symbol, direction, entry_price, margin, leverage) VALUES ('pos-1', %d, %d, 'USDJPY', 'BUY', 150.0, 50, 2), ('pos-2', %d, %d, 'USDJPY', 'SELL', 151.0, 60, 2)`, userID, leavingGuildID, userID, stayingGuildID),
		fmt.Sprintf(`INSERT INTO fx_orders (id, user_id, guild_id, symbol, direction, order_type, target_price, margin, leverage) VALUES ('ord-1', %d, %d, 'USDJPY', 'BUY', 'LIMIT', 149.0, 25, 2), ('ord-2', %d, %d, 'USDJPY', 'SELL', 'LIMIT', 152.0, 30, 2)`, userID, leavingGuildID, userID, stayingGuildID),
		fmt.Sprintf(`INSERT INTO word_suffixes (id, suffix, guild_id, owner_id) VALUES ('ws-1', 'nya', %d, %d), ('ws-2', 'wan', %d, %d)`, leavingGuildID, userID, stayingGuildID, userID),
	} {
		if err := gdb.Exec(stmt).Error; err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}

	// Populate guildLocaleCache for both guilds.
	if err := c.SetGuildLocaleOverride(ctx, leavingGuildID, discord.LocaleEnglishUS); err != nil {
		t.Fatalf("SetGuildLocaleOverride(leaving): %v", err)
	}
	if err := c.SetGuildLocaleOverride(ctx, stayingGuildID, discord.LocaleJapanese); err != nil {
		t.Fatalf("SetGuildLocaleOverride(staying): %v", err)
	}
	if got := c.GuildLocaleOverride(ctx, leavingGuildID); got != discord.LocaleEnglishUS {
		t.Fatalf("expected cached override en-US before leave, got %q", got)
	}

	// Trigger OnGuildLeave for leavingGuildID.
	c.OnGuildLeave()(&events.GuildLeave{
		Guild: discord.CacheGuild{
			ID:   leavingGuildID,
			Name: "LeavingGuild",
		},
	})

	// Verify leaving guild and all its dependent rows were removed.
	for _, tc := range []struct {
		table string
		want  int64
	}{
		{"guilds", 0},
		{"currencies", 0},
		{"fx_positions", 0},
		{"fx_orders", 0},
		{"word_suffixes", 0},
	} {
		var count int64
		col := "guild_id"
		if tc.table == "guilds" {
			col = "id"
		}
		if err := gdb.Raw(fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE %s = ?", tc.table, col), leavingGuildID).Scan(&count).Error; err != nil {
			t.Fatalf("count %s for leaving guild: %v", tc.table, err)
		}
		if count != tc.want {
			t.Errorf("expected %d rows in %s for leaving guild, got %d", tc.want, tc.table, count)
		}
	}

	// Verify word_suffixes row was deleted (not merely nullified).
	var wsTotal int64
	if err := gdb.Raw("SELECT COUNT(*) FROM word_suffixes").Scan(&wsTotal).Error; err != nil {
		t.Fatalf("count total word_suffixes: %v", err)
	}
	if wsTotal != 1 {
		t.Errorf("expected 1 total word_suffixes row remaining (staying guild only), got %d", wsTotal)
	}

	// Verify staying guild and its dependent rows are preserved.
	for _, table := range []string{"guilds", "currencies", "fx_positions", "fx_orders", "word_suffixes"} {
		var count int64
		col := "guild_id"
		if table == "guilds" {
			col = "id"
		}
		if err := gdb.Raw(fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE %s = ?", table, col), stayingGuildID).Scan(&count).Error; err != nil {
			t.Fatalf("count %s for staying guild: %v", table, err)
		}
		if count != 1 {
			t.Errorf("expected 1 row in %s for staying guild, got %d", table, count)
		}
	}

	// Verify guildLocaleCache was evicted for leavingGuildID and preserved for stayingGuildID.
	if got := c.GuildLocaleOverride(ctx, leavingGuildID); got != "" {
		t.Errorf("expected evicted locale override to be empty after leave, got %q", got)
	}
	if got := c.GuildLocaleOverride(ctx, stayingGuildID); got != discord.LocaleJapanese {
		t.Errorf("expected staying guild cached override ja to remain, got %q", got)
	}

	// Rejoining guild should not inherit stale pre-leave locale override.
	if err := gdb.Exec(fmt.Sprintf(`INSERT INTO guilds (id, name) VALUES (%d, 'RejoinedGuild')`, leavingGuildID)).Error; err != nil {
		t.Fatalf("re-insert guild: %v", err)
	}
	if got := c.GuildLocaleOverride(ctx, leavingGuildID); got != "" {
		t.Errorf("expected rejoined guild locale override to be empty, got %q", got)
	}

	// Verify a rolled-back OnGuildLeave does NOT evict valid cache entries.
	if err := gdb.Exec(`CREATE TRIGGER block_guild_delete BEFORE DELETE ON guilds BEGIN SELECT RAISE(ABORT, 'simulated failure'); END`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	c.OnGuildLeave()(&events.GuildLeave{
		Guild: discord.CacheGuild{
			ID:   stayingGuildID,
			Name: "StayingGuild",
		},
	})
	if got := c.GuildLocaleOverride(ctx, stayingGuildID); got != discord.LocaleJapanese {
		t.Errorf("expected staying guild cached override ja preserved after rolled-back leave, got %q", got)
	}
}

func TestGuildCreateAndInitializeGuild_InitializePermissionsMap(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	ctx := context.Background()
	c := components.New(ctx, components.Config{}, &database.DB{DB: gdb})
	ownerID := snowflake.ID(90001)

	if err := gdb.Create(&models.User{ID: ownerID, Name: "Owner"}).Error; err != nil {
		t.Fatalf("failed to create owner: %v", err)
	}

	// 1. GuildCreate initializes Permissions to an empty map and persists "{}".
	guildID1 := snowflake.ID(91001)
	created, err := c.GuildCreate(ctx, ownerID, &discord.Guild{
		ID:      guildID1,
		Name:    "CreatedGuild",
		OwnerID: ownerID,
	})
	if err != nil {
		t.Fatalf("GuildCreate failed: %v", err)
	}
	if created.Permissions == nil {
		t.Fatal("expected GuildCreate to return non-nil Permissions map")
	}

	var rawPerms string
	if err := gdb.Raw("SELECT permissions FROM guilds WHERE id = ?", guildID1).Scan(&rawPerms).Error; err != nil {
		t.Fatalf("failed to query raw permissions for GuildCreate: %v", err)
	}
	if rawPerms != "{}" {
		t.Fatalf("expected raw permissions '{}' after GuildCreate, got %q", rawPerms)
	}

	reloaded1, err := c.GuildCreateID(ctx, guildID1)
	if err != nil {
		t.Fatalf("GuildCreateID failed: %v", err)
	}
	if reloaded1.Permissions == nil {
		t.Fatal("expected reloaded guild from GuildCreate to have non-nil Permissions map")
	}

	// 2. InitializeGuild initializes Permissions to an empty map and persists "{}".
	guildID2 := snowflake.ID(91002)
	if err := c.InitializeGuild(ctx, discord.Guild{
		ID:      guildID2,
		OwnerID: ownerID,
	}); err != nil {
		t.Fatalf("InitializeGuild failed: %v", err)
	}

	rawPerms = ""
	if err := gdb.Raw("SELECT permissions FROM guilds WHERE id = ?", guildID2).Scan(&rawPerms).Error; err != nil {
		t.Fatalf("failed to query raw permissions for InitializeGuild: %v", err)
	}
	if rawPerms != "{}" {
		t.Fatalf("expected raw permissions '{}' after InitializeGuild, got %q", rawPerms)
	}

	reloaded2, err := c.GuildCreateID(ctx, guildID2)
	if err != nil {
		t.Fatalf("GuildCreateID failed for guild2: %v", err)
	}
	if reloaded2.Permissions == nil {
		t.Fatal("expected reloaded guild from InitializeGuild to have non-nil Permissions map")
	}

	// 3. InitializeGuild on an existing guild with populated permissions succeeds and preserves them.
	roleID := snowflake.ID(92001)
	var rolePerm permissions.Permission
	rolePerm.Set("permission.check", true)
	if err := gdb.Model(&models.Guild{}).Where("id = ?", guildID2).Select("permissions").Updates(&models.Guild{
		Permissions: map[snowflake.ID]permissions.Permission{
			roleID: rolePerm,
		},
	}).Error; err != nil {
		t.Fatalf("failed to seed permissions: %v", err)
	}
	if err := c.InitializeGuild(ctx, discord.Guild{
		ID:      guildID2,
		OwnerID: ownerID,
	}); err != nil {
		t.Fatalf("InitializeGuild on existing guild with permissions failed: %v", err)
	}
	reloaded2, err = c.GuildCreateID(ctx, guildID2)
	if err != nil {
		t.Fatalf("GuildCreateID failed after re-init: %v", err)
	}
	if !reloaded2.Permissions[roleID].Enabled("permission.check") {
		t.Fatalf("expected existing role permission to be preserved, got %+v", reloaded2.Permissions)
	}
}

func setupGuildLifecycleTestDB(t *testing.T) (*gorm.DB, *components.Components, *int) {
	t.Helper()

	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Member{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	var selectCount int
	if err := gdb.Callback().Query().Before("gorm:query").Register("test_count_guild_lifecycle_queries", func(_ *gorm.DB) {
		selectCount++
	}); err != nil {
		t.Fatalf("failed to register query callback: %v", err)
	}
	t.Cleanup(func() {
		_ = gdb.Callback().Query().Remove("test_count_guild_lifecycle_queries")
	})

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return gdb, c, &selectCount
}

func newGuildLifecycleMockRestClient(t *testing.T, ownerID snowflake.ID, username string, isBot bool) (*bot.Client, *atomic.Int32) {
	t.Helper()

	var restCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		restCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		payload := map[string]any{
			"user": map[string]any{
				"id":       ownerID.String(),
				"username": username,
				"bot":      isBot,
			},
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(srv.Close)

	client := &bot.Client{
		Caches: cache.New(cache.WithCaches(cache.FlagsAll)),
		Rest:   rest.New(rest.NewClient("Bot test-token", rest.WithURL(srv.URL), rest.WithHTTPClient(srv.Client()))),
	}
	return client, &restCalls
}

func dispatchGuildLifecycleEvent(c *components.Components, kind string, client *bot.Client, guildID, ownerID snowflake.ID, guildName string) {
	generic := &events.GenericGuild{
		GenericEvent: events.NewGenericEvent(client, 0, 0),
		GuildID:      guildID,
	}
	cacheGuild := discord.CacheGuild{
		Guild: discord.Guild{
			ID:      guildID,
			Name:    guildName,
			OwnerID: ownerID,
		},
		MemberCount: 42,
	}
	switch kind {
	case "OnGuildReady":
		c.OnGuildReady()(&events.GuildReady{GenericGuild: generic, Guild: cacheGuild})
	case "OnGuildJoin":
		c.OnGuildJoin()(&events.GuildJoin{GenericGuild: generic, Guild: cacheGuild})
	default:
		panic("unexpected event kind: " + kind)
	}
}

func TestOnGuildReadyAndJoin_CacheDBRestAndDebugQueryCounts(t *testing.T) {
	for _, kind := range []string{"OnGuildReady", "OnGuildJoin"} {
		t.Run(kind, func(t *testing.T) {
			t.Run("cache_hit_existing_guild_info_level", func(t *testing.T) {
				oldLogger := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo})))
				t.Cleanup(func() { slog.SetDefault(oldLogger) })

				gdb, c, selectCount := setupGuildLifecycleTestDB(t)
				ownerID := snowflake.ID(70001)
				guildID := snowflake.ID(80001)

				if err := gdb.Create(&models.User{ID: ownerID, Name: "CachedOwner"}).Error; err != nil {
					t.Fatalf("seed user: %v", err)
				}
				if err := gdb.Create(&models.Guild{ID: guildID, Name: "ExistingGuild", OwnerID: &ownerID}).Error; err != nil {
					t.Fatalf("seed guild: %v", err)
				}

				client, restCalls := newGuildLifecycleMockRestClient(t, ownerID, "CachedOwner", false)
				client.Caches.AddMember(discord.Member{
					GuildID: guildID,
					User: discord.User{
						ID:       ownerID,
						Username: "CachedOwner",
					},
				})

				*selectCount = 0
				dispatchGuildLifecycleEvent(c, kind, client, guildID, ownerID, "ExistingGuild")

				if got := restCalls.Load(); got != 0 {
					t.Fatalf("expected 0 REST calls on cache hit, got %d", got)
				}
				if *selectCount != 2 {
					t.Fatalf("expected 2 SELECT queries (users + guilds) at info level, got %d", *selectCount)
				}
			})

			t.Run("cache_miss_existing_user_db_fallback_info_level", func(t *testing.T) {
				oldLogger := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo})))
				t.Cleanup(func() { slog.SetDefault(oldLogger) })

				gdb, c, selectCount := setupGuildLifecycleTestDB(t)
				ownerID := snowflake.ID(70002)
				guildID := snowflake.ID(80002)

				if err := gdb.Create(&models.User{ID: ownerID, Name: "DBOwner"}).Error; err != nil {
					t.Fatalf("seed user: %v", err)
				}
				if err := gdb.Create(&models.Guild{ID: guildID, Name: "ExistingGuild", OwnerID: &ownerID}).Error; err != nil {
					t.Fatalf("seed guild: %v", err)
				}

				client, restCalls := newGuildLifecycleMockRestClient(t, ownerID, "DBOwner", false)

				*selectCount = 0
				dispatchGuildLifecycleEvent(c, kind, client, guildID, ownerID, "ExistingGuild")

				if got := restCalls.Load(); got != 0 {
					t.Fatalf("expected 0 REST calls when owner exists in DB, got %d", got)
				}
				if *selectCount != 2 {
					t.Fatalf("expected 2 SELECT queries (users + guilds) at info level, got %d", *selectCount)
				}
			})

			t.Run("cold_cache_and_db_miss_rest_fallback_caches_member", func(t *testing.T) {
				oldLogger := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo})))
				t.Cleanup(func() { slog.SetDefault(oldLogger) })

				gdb, c, selectCount := setupGuildLifecycleTestDB(t)
				ownerID := snowflake.ID(70003)
				guildID := snowflake.ID(80003)

				client, restCalls := newGuildLifecycleMockRestClient(t, ownerID, "RestOwner", false)

				*selectCount = 0
				dispatchGuildLifecycleEvent(c, kind, client, guildID, ownerID, "BrandNewGuild")

				if got := restCalls.Load(); got != 1 {
					t.Fatalf("expected 1 REST call on cold cache and DB miss, got %d", got)
				}
				// Expect 3 SELECT queries: owner DB miss, UserCreate existence check, GuildCreate existence check (0 debug queries).
				if *selectCount != 3 {
					t.Fatalf("expected 3 SELECT queries on cold miss at info level, got %d", *selectCount)
				}

				cachedMember, ok := client.Caches.Member(guildID, ownerID)
				if !ok {
					t.Fatalf("expected fetched owner member to be added to DisGo cache")
				}
				if cachedMember.User.ID != ownerID || cachedMember.User.Username != "RestOwner" {
					t.Fatalf("unexpected cached member: %+v", cachedMember)
				}

				var createdUser models.User
				if err := gdb.First(&createdUser, "id = ?", ownerID).Error; err != nil {
					t.Fatalf("expected owner user row to be created: %v", err)
				}
				if createdUser.Name != "RestOwner" {
					t.Fatalf("expected created user name RestOwner, got %q", createdUser.Name)
				}

				var createdGuild models.Guild
				if err := gdb.First(&createdGuild, "id = ?", guildID).Error; err != nil {
					t.Fatalf("expected guild row to be created: %v", err)
				}
				if createdGuild.OwnerID == nil || *createdGuild.OwnerID != ownerID {
					t.Fatalf("expected guild owner_id %d, got %v", ownerID, createdGuild.OwnerID)
				}
				if createdGuild.Permissions == nil {
					t.Fatalf("expected non-nil Permissions map on created guild")
				}

				// Second invocation hits cache and performs 0 REST calls and 2 SELECT queries.
				*selectCount = 0
				dispatchGuildLifecycleEvent(c, kind, client, guildID, ownerID, "BrandNewGuild")
				if got := restCalls.Load(); got != 1 {
					t.Fatalf("expected no additional REST calls after caching member, got %d total", got)
				}
				if *selectCount != 2 {
					t.Fatalf("expected 2 SELECT queries on warm cache replay, got %d", *selectCount)
				}
			})

			t.Run("debug_level_executes_debug_queries_and_logs", func(t *testing.T) {
				var logBuf bytes.Buffer
				oldLogger := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
				t.Cleanup(func() { slog.SetDefault(oldLogger) })

				gdb, c, selectCount := setupGuildLifecycleTestDB(t)
				ownerID := snowflake.ID(70004)
				guildID := snowflake.ID(80004)

				if err := gdb.Create(&models.User{ID: ownerID, Name: "DebugOwner"}).Error; err != nil {
					t.Fatalf("seed user: %v", err)
				}
				if err := gdb.Create(&models.Guild{ID: guildID, Name: "DebugGuild", OwnerID: &ownerID}).Error; err != nil {
					t.Fatalf("seed guild: %v", err)
				}
				if err := gdb.Create(&models.Member{UserID: ownerID, GuildID: guildID}).Error; err != nil {
					t.Fatalf("seed member: %v", err)
				}

				client, restCalls := newGuildLifecycleMockRestClient(t, ownerID, "DebugOwner", false)

				*selectCount = 0
				dispatchGuildLifecycleEvent(c, kind, client, guildID, ownerID, "DebugGuild")

				if got := restCalls.Load(); got != 0 {
					t.Fatalf("expected 0 REST calls, got %d", got)
				}
				// 2 baseline SELECTs (users + guilds) + 3 debug SELECTs (ownedGuilds + members + Preload("Guild")).
				if *selectCount != 5 {
					t.Fatalf("expected 5 SELECT queries at debug level (2 baseline + 3 debug), got %d", *selectCount)
				}
				if !strings.Contains(logBuf.String(), "ギルドオーナー情報") {
					t.Fatalf("expected debug log to contain ギルドオーナー情報, got %q", logBuf.String())
				}
			})

			t.Run("edge_cases_nil_client_db_error_and_bot_owner", func(t *testing.T) {
				oldLogger := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo})))
				t.Cleanup(func() { slog.SetDefault(oldLogger) })

				// 1. Nil client with existing DB owner succeeds without panicking.
				gdb, c, _ := setupGuildLifecycleTestDB(t)
				ownerID := snowflake.ID(70005)
				guildID := snowflake.ID(80005)
				if err := gdb.Create(&models.User{ID: ownerID, Name: "NilClientOwner"}).Error; err != nil {
					t.Fatalf("seed user: %v", err)
				}
				dispatchGuildLifecycleEvent(c, kind, nil, guildID, ownerID, "NilClientGuild")
				var created models.Guild
				if err := gdb.First(&created, "id = ?", guildID).Error; err != nil {
					t.Fatalf("expected guild created via DB owner fallback with nil client: %v", err)
				}

				// 2. Partial client (nil Caches and nil Rest) on DB miss returns cleanly without panicking.
				dispatchGuildLifecycleEvent(c, kind, &bot.Client{}, snowflake.ID(80006), snowflake.ID(70006), "MissingRestGuild")

				// 3. Bot owner returned from REST fallback is rejected by UserCreate (no user or guild created).
				botOwnerID := snowflake.ID(70007)
				botGuildID := snowflake.ID(80007)
				botClient, botRestCalls := newGuildLifecycleMockRestClient(t, botOwnerID, "BotOwner", true)
				dispatchGuildLifecycleEvent(c, kind, botClient, botGuildID, botOwnerID, "BotGuild")
				if got := botRestCalls.Load(); got != 1 {
					t.Fatalf("expected 1 REST call for bot owner lookup, got %d", got)
				}
				var count int64
				if err := gdb.Model(&models.User{}).Where("id = ?", botOwnerID).Count(&count).Error; err != nil {
					t.Fatalf("count bot user: %v", err)
				}
				if count != 0 {
					t.Fatalf("expected bot owner user not to be created, got %d rows", count)
				}
				if err := gdb.Model(&models.Guild{}).Where("id = ?", botGuildID).Count(&count).Error; err != nil {
					t.Fatalf("count bot guild: %v", err)
				}
				if count != 0 {
					t.Fatalf("expected guild with rejected bot owner not to be created, got %d rows", count)
				}

				// 4. Non-ErrRecordNotFound DB error during owner lookup returns early without calling REST.
				errDB, errComp, _ := setupGuildLifecycleTestDB(t)
				if err := errDB.Exec("DROP TABLE users").Error; err != nil {
					t.Fatalf("drop users table: %v", err)
				}
				errClient, errRestCalls := newGuildLifecycleMockRestClient(t, snowflake.ID(70008), "ErrOwner", false)
				dispatchGuildLifecycleEvent(errComp, kind, errClient, snowflake.ID(80008), snowflake.ID(70008), "ErrGuild")
				if got := errRestCalls.Load(); got != 0 {
					t.Fatalf("expected 0 REST calls on DB error, got %d", got)
				}
			})
		})
	}
}

func attachOnGuildLeaveMetadataCounter(t *testing.T, db *gorm.DB) (*atomic.Int64, *atomic.Int64) {
	t.Helper()
	var sqliteMasterCount atomic.Int64
	var pragmaCount atomic.Int64
	const cbName = "test_count_guild_leave_metadata"
	record := func(tx *gorm.DB) {
		if tx == nil || tx.Statement == nil {
			return
		}
		upper := strings.ToUpper(tx.Statement.SQL.String())
		if strings.Contains(upper, "SQLITE_MASTER") {
			sqliteMasterCount.Add(1)
		}
		if strings.Contains(upper, "PRAGMA") {
			pragmaCount.Add(1)
		}
	}
	if err := db.Callback().Raw().After("gorm:raw").Register(cbName, record); err != nil {
		t.Fatalf("register raw callback: %v", err)
	}
	if err := db.Callback().Query().After("gorm:query").Register(cbName, record); err != nil {
		t.Fatalf("register query callback: %v", err)
	}
	if err := db.Callback().Row().After("gorm:row").Register(cbName, record); err != nil {
		t.Fatalf("register row callback: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Raw().Remove(cbName)
		_ = db.Callback().Query().Remove(cbName)
		_ = db.Callback().Row().Remove(cbName)
	})
	return &sqliteMasterCount, &pragmaCount
}

func TestOnGuildLeave_CachesMetadataQueriesAndHandlesWordSuffixTable(t *testing.T) {
	t.Run("with_word_suffixes_table", func(t *testing.T) {
		gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}
		t.Cleanup(func() { database.ResetSchemaFKCache(gdb) })
		if err := gdb.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
			t.Fatalf("enable foreign_keys: %v", err)
		}
		for _, model := range []any{&models.User{}, &models.Guild{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("create table %T: %v", model, err)
			}
		}
		ddls := []string{
			`CREATE TABLE currencies (user_id INTEGER NOT NULL, guild_id INTEGER NOT NULL, points INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (user_id, guild_id), FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE NO ACTION, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)`,
			`CREATE TABLE word_suffixes (id TEXT PRIMARY KEY, suffix TEXT NOT NULL, guild_id INTEGER NULL, owner_id INTEGER NOT NULL, rule TEXT DEFAULT 'webhook', FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION, FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE NO ACTION)`,
		}
		for _, ddl := range ddls {
			if err := gdb.Exec(ddl).Error; err != nil {
				t.Fatalf("exec ddl: %v", err)
			}
		}

		ctx := context.Background()
		c := components.New(ctx, components.Config{}, &database.DB{DB: gdb})
		userID := snowflake.ID(30001)
		guild1 := snowflake.ID(40001)
		guild2 := snowflake.ID(40002)
		guild3 := snowflake.ID(40003)

		if err := gdb.Create(&models.User{ID: userID, Name: "Alice"}).Error; err != nil {
			t.Fatalf("seed user: %v", err)
		}
		for _, g := range []models.Guild{
			{ID: guild1, Name: "Guild1"},
			{ID: guild2, Name: "Guild2"},
			{ID: guild3, Name: "Guild3"},
		} {
			if err := gdb.Create(&g).Error; err != nil {
				t.Fatalf("seed guild %d: %v", g.ID, err)
			}
		}
		for _, stmt := range []string{
			fmt.Sprintf(`INSERT INTO currencies (user_id, guild_id, points) VALUES (%d, %d, 10), (%d, %d, 20), (%d, %d, 30)`, userID, guild1, userID, guild2, userID, guild3),
			fmt.Sprintf(`INSERT INTO word_suffixes (id, suffix, guild_id, owner_id) VALUES ('ws-1', 'a', %d, %d), ('ws-2', 'b', %d, %d), ('ws-3', 'c', %d, %d)`, guild1, userID, guild2, userID, guild3, userID),
		} {
			if err := gdb.Exec(stmt).Error; err != nil {
				t.Fatalf("seed: %v", err)
			}
		}

		sqliteMasterCount, pragmaCount := attachOnGuildLeaveMetadataCounter(t, gdb)

		// First leave warms both the WordSuffix table check cache and the FK graph cache.
		c.OnGuildLeave()(&events.GuildLeave{
			Guild: discord.CacheGuild{ID: guild1, Name: "Guild1"},
		})
		if sqliteMasterCount.Load() == 0 || pragmaCount.Load() == 0 {
			t.Fatalf("expected cold OnGuildLeave to run metadata queries, got sqlite_master=%d pragma=%d", sqliteMasterCount.Load(), pragmaCount.Load())
		}

		// Reset counters and leave guild2 on a warm cache.
		sqliteMasterCount.Store(0)
		pragmaCount.Store(0)
		c.OnGuildLeave()(&events.GuildLeave{
			Guild: discord.CacheGuild{ID: guild2, Name: "Guild2"},
		})
		if sqliteMasterCount.Load() != 0 || pragmaCount.Load() != 0 {
			t.Fatalf("expected 0 metadata queries on warm OnGuildLeave, got sqlite_master=%d pragma=%d", sqliteMasterCount.Load(), pragmaCount.Load())
		}

		// Confirm guild2 and its word_suffixes row were deleted (not nullified), while guild3 remains.
		var wsCount int64
		if err := gdb.Raw("SELECT COUNT(*) FROM word_suffixes").Scan(&wsCount).Error; err != nil {
			t.Fatalf("count word_suffixes: %v", err)
		}
		if wsCount != 1 {
			t.Fatalf("expected 1 remaining word_suffixes row (guild3 only), got %d", wsCount)
		}
		var remainingGuildID int64
		if err := gdb.Raw("SELECT guild_id FROM word_suffixes").Scan(&remainingGuildID).Error; err != nil {
			t.Fatalf("select remaining word_suffixes guild_id: %v", err)
		}
		if snowflake.ID(remainingGuildID) != guild3 {
			t.Fatalf("expected remaining word_suffixes guild_id=%d, got %d", guild3, remainingGuildID)
		}
		var guildCount int64
		if err := gdb.Raw("SELECT COUNT(*) FROM guilds").Scan(&guildCount).Error; err != nil {
			t.Fatalf("count guilds: %v", err)
		}
		if guildCount != 1 {
			t.Fatalf("expected 1 remaining guild, got %d", guildCount)
		}
	})

	t.Run("without_word_suffixes_table", func(t *testing.T) {
		gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}
		t.Cleanup(func() { database.ResetSchemaFKCache(gdb) })
		if err := gdb.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
			t.Fatalf("enable foreign_keys: %v", err)
		}
		for _, model := range []any{&models.User{}, &models.Guild{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("create table %T: %v", model, err)
			}
		}

		ctx := context.Background()
		c := components.New(ctx, components.Config{}, &database.DB{DB: gdb})
		guild1 := snowflake.ID(50001)
		guild2 := snowflake.ID(50002)
		for _, g := range []models.Guild{
			{ID: guild1, Name: "NoWS1"},
			{ID: guild2, Name: "NoWS2"},
		} {
			if err := gdb.Create(&g).Error; err != nil {
				t.Fatalf("seed guild %d: %v", g.ID, err)
			}
		}

		sqliteMasterCount, pragmaCount := attachOnGuildLeaveMetadataCounter(t, gdb)

		// First leave caches absence of word_suffixes and FK graph.
		c.OnGuildLeave()(&events.GuildLeave{
			Guild: discord.CacheGuild{ID: guild1, Name: "NoWS1"},
		})
		if sqliteMasterCount.Load() == 0 || pragmaCount.Load() == 0 {
			t.Fatalf("expected cold OnGuildLeave to run metadata queries, got sqlite_master=%d pragma=%d", sqliteMasterCount.Load(), pragmaCount.Load())
		}

		// Second leave on warm cache runs 0 metadata queries and still deletes guild2 cleanly.
		sqliteMasterCount.Store(0)
		pragmaCount.Store(0)
		c.OnGuildLeave()(&events.GuildLeave{
			Guild: discord.CacheGuild{ID: guild2, Name: "NoWS2"},
		})
		if sqliteMasterCount.Load() != 0 || pragmaCount.Load() != 0 {
			t.Fatalf("expected 0 metadata queries on warm OnGuildLeave without word_suffixes, got sqlite_master=%d pragma=%d", sqliteMasterCount.Load(), pragmaCount.Load())
		}

		var guildCount int64
		if err := gdb.Raw("SELECT COUNT(*) FROM guilds").Scan(&guildCount).Error; err != nil {
			t.Fatalf("count guilds: %v", err)
		}
		if guildCount != 0 {
			t.Fatalf("expected 0 remaining guilds, got %d", guildCount)
		}
	})
}
