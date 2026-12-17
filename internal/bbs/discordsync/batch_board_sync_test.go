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

package discordsync_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/discordsync"
	"github.com/sabafly/gobot/internal/bbs/federation"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
	"github.com/sabafly/gobot/internal/i18n"
)

func TestSyncer_RefreshBoardGuide_And_RefreshGuildBoardGuides_DirectProviderRouting(t *testing.T) {
	if err := i18n.LoadLocales("../../../locales"); err != nil {
		t.Fatalf("load locales failed: %v", err)
	}
	ctx := context.Background()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql.DB failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		t.Fatalf("AutoMigrate failed: %v", err)
	}
	if err := gormstore.DropCrossProviderForeignKeys(db); err != nil {
		t.Fatalf("DropCrossProviderForeignKeys failed: %v", err)
	}

	store := gormstore.New(db)
	guildID := snowflake.ID(610001)
	cat, err := store.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope:       bbs.ScopeLocal,
		GuildID:     &guildID,
		ProviderKey: bbs.DefaultProviderKey,
		Slug:        "sync-cat",
		Name:        "SyncCat",
	})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}

	var nativeBoards []*bbs.Board
	for i := range 3 {
		b, err := store.CreateBoard(ctx, bbs.CreateBoardInput{
			CategoryID:  cat.ID,
			Scope:       bbs.ScopeLocal,
			GuildID:     &guildID,
			ProviderKey: bbs.DefaultProviderKey,
			Slug:        fmt.Sprintf("sync-local-%d", i),
			Name:        fmt.Sprintf("SyncLocal %d", i),
		})
		if err != nil {
			t.Fatalf("CreateBoard(%d) failed: %v", i, err)
		}
		nativeBoards = append(nativeBoards, b)
	}

	remoteCatID := uuid.New()
	remoteBoard := bbs.Board{
		ID:         uuid.New(),
		CategoryID: remoteCatID,
		Scope:      bbs.ScopeGlobal,
		Slug:       "sync-remote",
		Name:       "SyncRemote",
	}

	var peerAGetBoardCalls atomic.Int64
	peerASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/bbs/federation/capabilities":
			_ = json.NewEncoder(w).Encode(federation.CapabilitiesResponse{ProtocolVersion: federation.ProtocolVersion, PolicyVersion: "v1"})
		case r.URL.Path == "/api/v1/bbs/federation/categories":
			_ = json.NewEncoder(w).Encode(federation.CategoryListResponse{Categories: []bbs.Category{{ID: remoteCatID, Scope: bbs.ScopeGlobal, Slug: "rcat", Name: "RCat"}}})
		case r.URL.Path == "/api/v1/bbs/federation/boards":
			_ = json.NewEncoder(w).Encode(federation.BoardListResponse{Boards: []bbs.Board{remoteBoard}})
		case r.URL.Path == "/api/v1/bbs/federation/boards/"+remoteBoard.ID.String():
			peerAGetBoardCalls.Add(1)
			_ = json.NewEncoder(w).Encode(remoteBoard)
		default:
			http.NotFound(w, r)
		}
	}))
	defer peerASrv.Close()

	var nonOwningPeerRequests atomic.Int64
	nonOwningSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonOwningPeerRequests.Add(1)
		http.NotFound(w, r)
	}))
	defer nonOwningSrv.Close()

	provA, err := federation.NewRemoteProvider(federation.RemoteProviderDeps{
		Config: federation.RemoteConfig{Key: "peer-a", Label: "PeerA", BaseURL: peerASrv.URL, Token: "test-token-a", CacheTTL: time.Minute},
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider(A) failed: %v", err)
	}
	provNonOwning, err := federation.NewRemoteProvider(federation.RemoteProviderDeps{
		Config: federation.RemoteConfig{Key: "peer-non-owning", Label: "PeerNonOwning", BaseURL: nonOwningSrv.URL, Token: "test-token-n", CacheTTL: time.Minute},
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider(NonOwning) failed: %v", err)
	}

	for i, b := range nativeBoards {
		ctrlID := snowflake.ID(620100 + i)
		m := bbs.BoardMount{
			BoardID:          b.ID,
			ProviderKey:      bbs.DefaultProviderKey,
			GuildID:          guildID,
			ChannelID:        snowflake.ID(620000 + i),
			ControlMessageID: &ctrlID,
			Locale:           "ja",
			Active:           true,
		}
		if err := store.CreateBoardMount(ctx, &m); err != nil {
			t.Fatalf("CreateBoardMount(native %d) failed: %v", i, err)
		}
	}
	remoteCtrlID := snowflake.ID(620199)
	remoteMount := bbs.BoardMount{
		BoardID:          remoteBoard.ID,
		ProviderKey:      provA.Key(),
		GuildID:          guildID,
		ChannelID:        620099,
		ControlMessageID: &remoteCtrlID,
		Locale:           "ja",
		Active:           true,
	}
	if err := store.CreateBoardMount(ctx, &remoteMount); err != nil {
		t.Fatalf("CreateBoardMount(remote) failed: %v", err)
	}

	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	reg.Register(store)
	reg.Register(provA)
	reg.Register(provNonOwning)
	svc := bbs.NewService(reg, store, nil, nil, nil)
	syncer := discordsync.NewSyncer(svc)

	var patchCount atomic.Int64
	client := newMockRestClient(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/messages/") {
			patchCount.Add(1)
			return jsonResponse(http.StatusOK, map[string]any{"id": "1", "channel_id": "1"}), nil
		}
		return jsonResponse(http.StatusNotFound, map[string]any{"message": "not found"}), nil
	})
	client.Caches = cache.New(cache.WithCaches(cache.FlagsAll))
	client.Caches.AddGuild(discord.CacheGuild{
		ID:              guildID,
		Name:            "SyncGuild",
		PreferredLocale: "en-US",
	})

	var boardSQLQueries atomic.Int64
	if err := db.Callback().Query().After("gorm:query").Register("test:syncer_count_board_sql", func(tx *gorm.DB) {
		if tx.Statement != nil && strings.Contains(tx.Statement.SQL.String(), "bbs_boards") {
			boardSQLQueries.Add(1)
		}
	}); err != nil {
		t.Fatalf("register callback failed: %v", err)
	}

	// 1. RefreshGuildBoardGuides must batch native boards into 1 SQL IN query and send 0 probes to non-owning remote.
	syncer.RefreshGuildBoardGuides(ctx, client, guildID, discord.LocaleEnglishUS)

	if patchCount.Load() != 4 {
		t.Fatalf("expected 4 guide edits (3 native + 1 remote), got %d", patchCount.Load())
	}
	if boardSQLQueries.Load() != 1 {
		t.Fatalf("expected 1 native SQL IN query on bbs_boards in RefreshGuildBoardGuides, got %d", boardSQLQueries.Load())
	}
	if nonOwningPeerRequests.Load() != 0 {
		t.Fatalf("expected 0 HTTP probes to non-owning remote peer in RefreshGuildBoardGuides, got %d", nonOwningPeerRequests.Load())
	}

	// 2. Direct RefreshBoardGuide for a remote mount must route directly to provA without touching native SQL or non-owning peer.
	boardSQLQueries.Store(0)
	patchCount.Store(0)
	provA.InvalidateMetadataCache()
	syncer.RefreshBoardGuide(ctx, client, guildID, remoteBoard.ID, discord.LocaleEnglishUS)

	if patchCount.Load() != 1 {
		t.Fatalf("expected 1 guide edit from RefreshBoardGuide, got %d", patchCount.Load())
	}
	if boardSQLQueries.Load() != 0 {
		t.Fatalf("expected 0 native SQL board queries when refreshing remote mount, got %d", boardSQLQueries.Load())
	}
	if peerAGetBoardCalls.Load() != 1 {
		t.Fatalf("expected 1 direct GetBoard call to owning peerA, got %d", peerAGetBoardCalls.Load())
	}
	if nonOwningPeerRequests.Load() != 0 {
		t.Fatalf("expected 0 HTTP probes to non-owning peer, got %d", nonOwningPeerRequests.Load())
	}
}
