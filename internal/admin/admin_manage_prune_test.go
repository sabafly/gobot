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
 */

package admin_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/admin"
	"github.com/sabafly/gobot/internal/adminclient"
	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
)

func TestAdminServer_BBSPostInspect_Guilds_Users_And_Prune(t *testing.T) {
	ctx := context.Background()
	db := newTestAdminDB(t)

	// Recreate users table with DATETIME created_at so go-sqlite3 scans time.Time like MySQL does.
	if err := db.DB.Exec("DROP TABLE IF EXISTS users").Error; err != nil {
		t.Fatalf("drop users: %v", err)
	}
	if err := db.DB.Exec("CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL, created_at DATETIME DEFAULT CURRENT_TIMESTAMP, locale TEXT DEFAULT 'ja', xp INTEGER DEFAULT 0, dm_enabled INTEGER NOT NULL DEFAULT 1)").Error; err != nil {
		t.Fatalf("create users: %v", err)
	}
	createSQLiteModelTable(t, db.DB, &models.Member{})
	createSQLiteModelTable(t, db.DB, &models.Currency{})

	comp := components.New(ctx, components.Config{LocaleDir: "../../locales"}, db)
	store := gormstore.New(db.DB)
	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	reg.Register(store)
	bbsSvc := bbs.NewService(
		reg,
		store,
		bbs.NewIdentityGenerator([]byte("admin-manage-prune-secret-32byte")),
		bbs.NewPolicyManager(bbs.PolicyConfig{Version: "2026-01"}),
		[]snowflake.ID{snowflake.ID(1001)},
	)

	cat, err := bbsSvc.CreateCategory(ctx, bbs.CreateCategoryInput{
		Slug:  "main",
		Name:  "Main",
		Scope: bbs.ScopeGlobal,
	})
	if err != nil {
		t.Fatalf("CreateCategory: %v", err)
	}
	board, err := bbsSvc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID,
		Slug:       "general",
		Name:       "General",
		Scope:      bbs.ScopeGlobal,
	})
	if err != nil {
		t.Fatalf("CreateBoard: %v", err)
	}

	authorID := snowflake.ID(555001)
	guildActive := snowflake.ID(777001)
	guildStale := snowflake.ID(777002)

	if err := db.DB.Create(&models.Guild{ID: guildActive, Name: "Active Guild", BumpEnabled: true, UpEnabled: true}).Error; err != nil {
		t.Fatalf("seed active guild: %v", err)
	}
	if err := db.DB.Create(&models.Guild{ID: guildStale, Name: "Stale Left Guild", BumpEnabled: true, UpEnabled: true}).Error; err != nil {
		t.Fatalf("seed stale guild: %v", err)
	}

	oldTime := time.Now().AddDate(0, 0, -40).UTC()
	uAuthor := models.User{ID: authorID, Name: "PosterAlice", Locale: discord.LocaleJapanese, DMEnabled: true}
	uOrphanOld := models.User{ID: snowflake.ID(555002), Name: "OrphanOld", Locale: discord.LocaleJapanese, DMEnabled: true, XP: 0}
	uOrphanXP := models.User{ID: snowflake.ID(555003), Name: "OrphanWithXP", Locale: discord.LocaleJapanese, DMEnabled: true, XP: 120}
	uReferenced := models.User{ID: snowflake.ID(555004), Name: "CurrencyHolder", Locale: discord.LocaleJapanese, DMEnabled: true, XP: 0}
	uLegacyFK := models.User{ID: snowflake.ID(555005), Name: "LegacyFKHolder", Locale: discord.LocaleJapanese, DMEnabled: true, XP: 0}
	uSuper := models.User{ID: snowflake.ID(1001), Name: "Super Op", Locale: discord.LocaleJapanese, DMEnabled: true, XP: 0}
	for _, u := range []models.User{uAuthor, uOrphanOld, uOrphanXP, uReferenced, uLegacyFK, uSuper} {
		if err := db.DB.Exec("INSERT INTO users (id, name, locale, xp, dm_enabled, created_at) VALUES (?, ?, ?, ?, ?, ?)",
			u.ID, u.Name, u.Locale, u.XP, u.DMEnabled, oldTime).Error; err != nil {
			t.Fatalf("seed user %d: %v", u.ID, err)
		}
	}
	if err := db.DB.Create(&models.Currency{UserID: uReferenced.ID, GuildID: guildActive, Points: 50}).Error; err != nil {
		t.Fatalf("seed currency: %v", err)
	}
	// Simulate an unknown legacy table with a FOREIGN KEY referencing users(id) (like go_points in MySQL).
	if err := db.DB.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
		t.Fatalf("enable sqlite foreign_keys: %v", err)
	}
	if err := db.DB.Exec("CREATE TABLE `legacy-custom-fk-refs` (id INTEGER PRIMARY KEY, ref_user_id INTEGER NOT NULL, FOREIGN KEY (ref_user_id) REFERENCES users(id))").Error; err != nil {
		t.Fatalf("create `legacy-custom-fk-refs`: %v", err)
	}
	if err := db.DB.Exec("INSERT INTO `legacy-custom-fk-refs` (id, ref_user_id) VALUES (1, ?)", uLegacyFK.ID).Error; err != nil {
		t.Fatalf("seed `legacy-custom-fk-refs`: %v", err)
	}
	// Simulate child/grandchild NO ACTION FKs and a nullable FK referencing guilds(id) (e.g. role_panel_edits, thread1000s, word_suffixes).
	if err := db.DB.Exec("CREATE TABLE guild_child_noaction (id INTEGER PRIMARY KEY, guild_id INTEGER NOT NULL, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)").Error; err != nil {
		t.Fatalf("create guild_child_noaction: %v", err)
	}
	if err := db.DB.Exec("CREATE TABLE guild_grandchild_noaction (id INTEGER PRIMARY KEY, child_id INTEGER NOT NULL, FOREIGN KEY (child_id) REFERENCES guild_child_noaction(id) ON DELETE NO ACTION)").Error; err != nil {
		t.Fatalf("create guild_grandchild_noaction: %v", err)
	}
	if err := db.DB.Exec("CREATE TABLE guild_nullable_ref (id INTEGER PRIMARY KEY, guild_id INTEGER NULL, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)").Error; err != nil {
		t.Fatalf("create guild_nullable_ref: %v", err)
	}
	if err := db.DB.Exec("INSERT INTO guild_child_noaction (id, guild_id) VALUES (10, ?), (20, ?)", guildStale, guildActive).Error; err != nil {
		t.Fatalf("seed guild_child_noaction: %v", err)
	}
	if err := db.DB.Exec("INSERT INTO guild_grandchild_noaction (id, child_id) VALUES (100, 10), (200, 20)").Error; err != nil {
		t.Fatalf("seed guild_grandchild_noaction: %v", err)
	}
	if err := db.DB.Exec("INSERT INTO guild_nullable_ref (id, guild_id) VALUES (1, ?), (2, ?)", guildStale, guildActive).Error; err != nil {
		t.Fatalf("seed guild_nullable_ref: %v", err)
	}

	if _, err := bbsSvc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildActive, Enabled: true, ActorUserID: snowflake.ID(1001)}); err != nil {
		t.Fatalf("SetupGuild: %v", err)
	}
	if _, err := bbsSvc.AcceptPolicy(ctx, authorID); err != nil {
		t.Fatalf("AcceptUserPolicy: %v", err)
	}
	_, _, firstPost, err := bbsSvc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID,
		GuildID: guildActive,
		UserID:  authorID,
		Title:   "Inspectable Thread",
		RawBody: "Hello without report",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	botClient := &bot.Client{
		ApplicationID: snowflake.ID(999000),
		Caches:        cache.New(cache.WithCaches(cache.FlagsAll)),
	}
	botClient.Caches.AddGuild(discord.CacheGuild{
		ID: guildActive, Name: "Active Guild", PreferredLocale: "ja",
	})

	oauthSrv := newBBSRoleMockOAuth(t, "sec")
	defer oauthSrv.Close()

	srv, err := admin.NewServer(admin.ServerDeps{
		AdminConfig: components.ConfigAdmin{
			Enabled:   true,
			PublicURL: "http://127.0.0.1:8080",
			OAuth:     components.ConfigAdminOAuth{ClientID: "999000", ClientSecret: "sec"},
			Users: []components.ConfigAdminUser{
				{UserID: snowflake.ID(1001), Role: admin.RoleSuperAdmin},
				{UserID: snowflake.ID(1002), Role: admin.RoleBBSModerator},
				{UserID: snowflake.ID(1003), Role: admin.RoleViewer},
			},
		},
		DB:                 db,
		Components:         comp,
		Client:             botClient,
		BBSService:         bbsSvc,
		LogHub:             admin.NewLogHub(32),
		OAuthAPIBase:       oauthSrv.URL,
		OAuthAuthorizeBase: oauthSrv.URL + "/oauth2/authorize",
		OAuthHTTPClient:    oauthSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	superCli := loginClient(t, ts.URL, "super")
	modCli := loginClient(t, ts.URL, "mod")
	viewCli := loginClient(t, ts.URL, "view")

	// 1. BBS Post Inspect (without any report)
	if _, err := viewCli.InspectBBSPost(ctx, firstPost.ID.String()); !adminclient.IsForbidden(err) {
		t.Fatalf("expected 403 for viewer inspecting post, got %v", err)
	}
	postIns, err := modCli.InspectBBSPost(ctx, firstPost.ID.String())
	if err != nil {
		t.Fatalf("mod InspectBBSPost failed: %v", err)
	}
	if postIns.AuthorUserID != authorID.String() || postIns.AuthorUserName != "PosterAlice" {
		t.Fatalf("unexpected post inspect attribution: %+v", postIns)
	}
	audits, err := superCli.ListAuditLogs(ctx, admin.AuditFilter{Action: "bbs.post.inspect"})
	if err != nil || len(audits.Entries) == 0 {
		t.Fatalf("expected bbs.post.inspect audit log entry, got %+v err=%v", audits, err)
	}

	// 2. Guild settings expansion (Bump/Up/Leveling) + Prune (Dry-run -> Execute)
	bumpOff := false
	lvlDisabled := true
	updatedGuild, err := superCli.UpdateGuild(ctx, guildActive.String(), admin.UpdateGuildRequest{
		BumpEnabled:      &bumpOff,
		LevelingDisabled: &lvlDisabled,
	})
	if err != nil {
		t.Fatalf("UpdateGuild failed: %v", err)
	}
	if updatedGuild.Guild.BumpEnabled || !updatedGuild.Guild.LevelingDisabled || !updatedGuild.Guild.InDB {
		t.Fatalf("unexpected updated guild fields: %+v", updatedGuild.Guild)
	}

	if _, err := viewCli.PruneGuilds(ctx, true); !adminclient.IsForbidden(err) {
		t.Fatalf("expected 403 for viewer pruning guilds, got %v", err)
	}
	dryGuildPrune, err := superCli.PruneGuilds(ctx, true)
	if err != nil {
		t.Fatalf("PruneGuilds dry-run failed: %v", err)
	}
	if dryGuildPrune.MatchedCount != 1 || dryGuildPrune.DeletedCount != 0 || len(dryGuildPrune.Candidates) != 1 || dryGuildPrune.Candidates[0].ID != guildStale.String() {
		t.Fatalf("unexpected guild prune dry-run: %+v", dryGuildPrune)
	}
	if _, err := superCli.PruneGuilds(ctx, false); err == nil {
		t.Fatal("expected 400 when executing PruneGuilds without candidate_ids")
	}
	// Unready guild in cache must fail closed with 503.
	botClient.Caches.SetGuildUnready(snowflake.ID(999999), true)
	if _, err := superCli.PruneGuilds(ctx, true); err == nil {
		t.Fatal("expected 503 when guild cache has unready guilds")
	}
	botClient.Caches.SetGuildUnready(snowflake.ID(999999), false)

	execGuildPrune, err := superCli.PruneGuilds(ctx, false, dryGuildPrune.CandidateIDs...)
	if err != nil {
		t.Fatalf("PruneGuilds execute failed: %v", err)
	}
	if execGuildPrune.DeletedCount != 1 {
		t.Fatalf("expected 1 stale guild pruned, got %+v", execGuildPrune)
	}
	if _, err := superCli.GetGuild(ctx, guildActive.String()); err != nil {
		t.Fatalf("active guild should not be pruned: %v", err)
	}
	var nullGuildID sql.NullInt64
	if err := db.DB.Raw("SELECT guild_id FROM guild_nullable_ref WHERE id = 1").Row().Scan(&nullGuildID); err != nil {
		t.Fatalf("query guild_nullable_ref row 1 (must still exist): %v", err)
	}
	if nullGuildID.Valid {
		t.Fatalf("expected nullable FK guild_id on pruned guild row to be NULL, got %d", nullGuildID.Int64)
	}
	var remainingGrandchildren int64
	if err := db.DB.Raw("SELECT COUNT(*) FROM guild_grandchild_noaction").Scan(&remainingGrandchildren).Error; err != nil {
		t.Fatalf("count guild_grandchild_noaction: %v", err)
	}
	if remainingGrandchildren != 1 {
		t.Fatalf("expected only active guild's grandchild to remain (1), got %d", remainingGrandchildren)
	}

	// 3. Users CRUD + RBAC + Self-delete guard + Orphan Prune (Dry-run -> Execute)
	usersList, err := viewCli.ListUsers(ctx, "Orphan", 20, 0)
	if err != nil || usersList.Total != 2 {
		t.Fatalf("viewer ListUsers failed: total=%d err=%v", usersList.Total, err)
	}
	dmOff := false
	newXP := int64(250)
	if _, err := viewCli.UpdateUser(ctx, uOrphanXP.ID.String(), admin.UpdateUserRequest{XP: &newXP}); !adminclient.IsForbidden(err) {
		t.Fatalf("expected 403 for viewer updating user, got %v", err)
	}
	updUser, err := superCli.UpdateUser(ctx, uOrphanXP.ID.String(), admin.UpdateUserRequest{
		DMEnabled: &dmOff,
		XP:        &newXP,
	})
	if err != nil || updUser.User.DMEnabled || updUser.User.XP != 250 {
		t.Fatalf("superCli UpdateUser failed: %+v err=%v", updUser, err)
	}

	if _, err := superCli.DeleteUser(ctx, uSuper.ID.String()); !isAPIStatus(err, http.StatusBadRequest) {
		t.Fatalf("expected 400 on self-delete, got %v", err)
	}

	xpZero := true
	dryUserPrune, err := superCli.PruneUsers(ctx, admin.UserPruneRequest{
		DryRun:        true,
		XPZeroOnly:    &xpZero,
		OlderThanDays: 30,
	})
	if err != nil {
		t.Fatalf("PruneUsers dry-run failed: %v", err)
	}
	if dryUserPrune.MatchedCount != 1 || dryUserPrune.DeletedCount != 0 || dryUserPrune.Candidates[0].ID != uOrphanOld.ID.String() {
		t.Fatalf("unexpected user prune dry-run: %+v", dryUserPrune)
	}

	execUserPrune, err := superCli.PruneUsers(ctx, admin.UserPruneRequest{
		DryRun:        false,
		XPZeroOnly:    &xpZero,
		OlderThanDays: 30,
	})
	if err != nil || execUserPrune.DeletedCount != 1 {
		t.Fatalf("PruneUsers execute failed: %+v err=%v", execUserPrune, err)
	}
	if _, err := superCli.GetUser(ctx, uReferenced.ID.String()); err != nil {
		t.Fatalf("referenced user should not be pruned: %v", err)
	}
	if _, err := superCli.GetUser(ctx, uLegacyFK.ID.String()); err != nil {
		t.Fatalf("legacy FK-referenced user should not be pruned: %v", err)
	}
}

func TestAdminServer_GuildDeleteAndPrune_EvictLocaleCache(t *testing.T) {
	ctx := context.Background()
	db := newTestAdminDB(t)
	comp := components.New(ctx, components.Config{LocaleDir: "../../locales"}, db)

	guildActive := snowflake.ID(888001)
	guildToDelete := snowflake.ID(888002)
	guildToPrune := snowflake.ID(888003)

	for _, g := range []models.Guild{
		{ID: guildActive, Name: "Active Guild", BumpEnabled: true, UpEnabled: true},
		{ID: guildToDelete, Name: "Delete Guild", BumpEnabled: true, UpEnabled: true},
		{ID: guildToPrune, Name: "Prune Guild", BumpEnabled: true, UpEnabled: true},
	} {
		if err := db.DB.Create(&g).Error; err != nil {
			t.Fatalf("seed guild %d: %v", g.ID, err)
		}
	}

	// Populate guildLocaleCache for all three guilds.
	if err := comp.SetGuildLocaleOverride(ctx, guildActive, discord.LocaleJapanese); err != nil {
		t.Fatalf("SetGuildLocaleOverride(active): %v", err)
	}
	if err := comp.SetGuildLocaleOverride(ctx, guildToDelete, discord.LocaleEnglishUS); err != nil {
		t.Fatalf("SetGuildLocaleOverride(delete): %v", err)
	}
	if err := comp.SetGuildLocaleOverride(ctx, guildToPrune, discord.LocaleEnglishUS); err != nil {
		t.Fatalf("SetGuildLocaleOverride(prune): %v", err)
	}

	botClient := &bot.Client{
		ApplicationID: snowflake.ID(999000),
		Caches:        cache.New(cache.WithCaches(cache.FlagsAll)),
	}
	botClient.Caches.AddGuild(discord.CacheGuild{
		ID: guildActive, Name: "Active Guild", PreferredLocale: "ja",
	})

	oauthSrv := newBBSRoleMockOAuth(t, "sec")
	defer oauthSrv.Close()

	srv, err := admin.NewServer(admin.ServerDeps{
		AdminConfig: components.ConfigAdmin{
			Enabled:   true,
			PublicURL: "http://127.0.0.1:8080",
			OAuth:     components.ConfigAdminOAuth{ClientID: "999000", ClientSecret: "sec"},
			Users: []components.ConfigAdminUser{
				{UserID: snowflake.ID(1001), Role: admin.RoleSuperAdmin},
			},
		},
		DB:                 db,
		Components:         comp,
		Client:             botClient,
		LogHub:             admin.NewLogHub(32),
		OAuthAPIBase:       oauthSrv.URL,
		OAuthAuthorizeBase: oauthSrv.URL + "/oauth2/authorize",
		OAuthHTTPClient:    oauthSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	superCli := loginClient(t, ts.URL, "super")

	// 1. handleDeleteGuild must evict guildToDelete from guildLocaleCache.
	if _, err := superCli.DeleteGuild(ctx, guildToDelete.String()); err != nil {
		t.Fatalf("DeleteGuild failed: %v", err)
	}
	if got := comp.GuildLocaleOverride(ctx, guildToDelete); got != "" {
		t.Errorf("expected guildToDelete locale override evicted after DeleteGuild, got %q", got)
	}
	if got := comp.GuildLocaleOverride(ctx, guildToPrune); got != discord.LocaleEnglishUS {
		t.Errorf("expected guildToPrune locale override still cached before prune, got %q", got)
	}
	if got := comp.GuildLocaleOverride(ctx, guildActive); got != discord.LocaleJapanese {
		t.Errorf("expected guildActive locale override preserved, got %q", got)
	}

	// 2. handlePruneGuilds must evict guildToPrune from guildLocaleCache.
	dryPrune, err := superCli.PruneGuilds(ctx, true)
	if err != nil {
		t.Fatalf("PruneGuilds dry-run failed: %v", err)
	}
	if dryPrune.MatchedCount != 1 || len(dryPrune.CandidateIDs) != 1 || dryPrune.CandidateIDs[0] != guildToPrune.String() {
		t.Fatalf("unexpected prune dry-run: %+v", dryPrune)
	}
	execPrune, err := superCli.PruneGuilds(ctx, false, dryPrune.CandidateIDs...)
	if err != nil {
		t.Fatalf("PruneGuilds execute failed: %v", err)
	}
	if execPrune.DeletedCount != 1 {
		t.Fatalf("expected 1 pruned guild, got %+v", execPrune)
	}
	if got := comp.GuildLocaleOverride(ctx, guildToPrune); got != "" {
		t.Errorf("expected guildToPrune locale override evicted after PruneGuilds, got %q", got)
	}
	if got := comp.GuildLocaleOverride(ctx, guildActive); got != discord.LocaleJapanese {
		t.Errorf("expected guildActive locale override preserved after PruneGuilds, got %q", got)
	}
}

func TestAdminServer_GuildDeleteAndPrune_EvictPinPresenceCache(t *testing.T) {
	ctx := context.Background()
	db := newTestAdminDB(t)
	createSQLiteModelTable(t, db.DB, &models.MessagePin{})
	comp := components.New(ctx, components.Config{LocaleDir: "../../locales"}, db)

	guildActive := snowflake.ID(889001)
	guildToDelete := snowflake.ID(889002)
	guildToPrune := snowflake.ID(889003)
	chanActive := snowflake.ID(889101)
	chanDelete := snowflake.ID(889102)
	chanPrune := snowflake.ID(889103)

	for _, g := range []models.Guild{
		{ID: guildActive, Name: "Active Guild", BumpEnabled: true, UpEnabled: true},
		{ID: guildToDelete, Name: "Delete Guild", BumpEnabled: true, UpEnabled: true},
		{ID: guildToPrune, Name: "Prune Guild", BumpEnabled: true, UpEnabled: true},
	} {
		if err := db.DB.Create(&g).Error; err != nil {
			t.Fatalf("seed guild %d: %v", g.ID, err)
		}
	}
	// Populate pin presence cache directly (without DB rows) to prove DeleteGuild/PruneGuilds evict the cache.
	for _, pair := range [][2]snowflake.ID{
		{guildActive, chanActive},
		{guildToDelete, chanDelete},
		{guildToPrune, chanPrune},
	} {
		comp.SetMessagePinPresence(pair[0], pair[1], true)
		hasPin, err := comp.HasMessagePin(ctx, pair[0], pair[1])
		if err != nil || !hasPin {
			t.Fatalf("warm HasMessagePin(%d,%d) = %v, %v; want true, nil", pair[0], pair[1], hasPin, err)
		}
	}

	botClient := &bot.Client{
		ApplicationID: snowflake.ID(999001),
		Caches:        cache.New(cache.WithCaches(cache.FlagsAll)),
	}
	botClient.Caches.AddGuild(discord.CacheGuild{
		ID: guildActive, Name: "Active Guild", PreferredLocale: "ja",
	})

	oauthSrv := newBBSRoleMockOAuth(t, "sec")
	defer oauthSrv.Close()

	srv, err := admin.NewServer(admin.ServerDeps{
		AdminConfig: components.ConfigAdmin{
			Enabled:   true,
			PublicURL: "http://127.0.0.1:8080",
			OAuth:     components.ConfigAdminOAuth{ClientID: "999001", ClientSecret: "sec"},
			Users: []components.ConfigAdminUser{
				{UserID: snowflake.ID(1001), Role: admin.RoleSuperAdmin},
			},
		},
		DB:                 db,
		Components:         comp,
		Client:             botClient,
		LogHub:             admin.NewLogHub(32),
		OAuthAPIBase:       oauthSrv.URL,
		OAuthAuthorizeBase: oauthSrv.URL + "/oauth2/authorize",
		OAuthHTTPClient:    oauthSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	superCli := loginClient(t, ts.URL, "super")

	// 1. DeleteGuild must evict guildToDelete from pin presence cache.
	if _, err := superCli.DeleteGuild(ctx, guildToDelete.String()); err != nil {
		t.Fatalf("DeleteGuild failed: %v", err)
	}
	if hasPin, err := comp.HasMessagePin(ctx, guildToDelete, chanDelete); err != nil || hasPin {
		t.Errorf("expected guildToDelete pin evicted after DeleteGuild, got hasPin=%v err=%v", hasPin, err)
	}
	if hasPin, err := comp.HasMessagePin(ctx, guildActive, chanActive); err != nil || !hasPin {
		t.Errorf("expected guildActive pin preserved after DeleteGuild, got hasPin=%v err=%v", hasPin, err)
	}

	// 2. PruneGuilds must evict guildToPrune from pin presence cache.
	dryPrune, err := superCli.PruneGuilds(ctx, true)
	if err != nil {
		t.Fatalf("PruneGuilds dry-run failed: %v", err)
	}
	if _, err := superCli.PruneGuilds(ctx, false, dryPrune.CandidateIDs...); err != nil {
		t.Fatalf("PruneGuilds execute failed: %v", err)
	}
	if hasPin, err := comp.HasMessagePin(ctx, guildToPrune, chanPrune); err != nil || hasPin {
		t.Errorf("expected guildToPrune pin evicted after PruneGuilds, got hasPin=%v err=%v", hasPin, err)
	}
	if hasPin, err := comp.HasMessagePin(ctx, guildActive, chanActive); err != nil || !hasPin {
		t.Errorf("expected guildActive pin preserved after PruneGuilds, got hasPin=%v err=%v", hasPin, err)
	}
}
