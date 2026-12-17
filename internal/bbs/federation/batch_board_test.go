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

package federation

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

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
)

func TestRemoteProvider_GetBoards_CacheSnapshot_ListRefresh_And_BoundedFallback(t *testing.T) {
	ctx := context.Background()
	catID := uuid.New()
	listedA := bbs.Board{ID: uuid.New(), CategoryID: catID, Scope: bbs.ScopeGlobal, Slug: "listed-a", Name: "Listed A"}
	listedB := bbs.Board{ID: uuid.New(), CategoryID: catID, Scope: bbs.ScopeGlobal, Slug: "listed-b", Name: "Listed B"}

	// 6 unlisted boards that must fall back to bounded concurrent GetBoard (limit = 4).
	unlisted := make(map[uuid.UUID]bbs.Board)
	unlistedIDs := make([]uuid.UUID, 0, 6)
	for i := range 6 {
		id := uuid.New()
		unlisted[id] = bbs.Board{ID: id, CategoryID: catID, Scope: bbs.ScopeGlobal, Slug: fmt.Sprintf("unlisted-%d", i), Name: fmt.Sprintf("Unlisted %d", i)}
		unlistedIDs = append(unlistedIDs, id)
	}

	var listBoardsCalls atomic.Int64
	var getBoardCalls atomic.Int64
	var activeGetBoard atomic.Int64
	var maxActiveGetBoard atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/bbs/federation/capabilities":
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{ProtocolVersion: ProtocolVersion, PolicyVersion: "v1"})
		case r.URL.Path == "/api/v1/bbs/federation/categories":
			_ = json.NewEncoder(w).Encode(CategoryListResponse{Categories: []bbs.Category{{ID: catID, Scope: bbs.ScopeGlobal, Slug: "cat", Name: "Cat"}}})
		case r.URL.Path == "/api/v1/bbs/federation/boards":
			listBoardsCalls.Add(1)
			_ = json.NewEncoder(w).Encode(BoardListResponse{Boards: []bbs.Board{listedA, listedB}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/bbs/federation/boards/"):
			getBoardCalls.Add(1)
			cur := activeGetBoard.Add(1)
			for {
				prev := maxActiveGetBoard.Load()
				if cur <= prev || maxActiveGetBoard.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			activeGetBoard.Add(-1)

			idStr := strings.TrimPrefix(r.URL.Path, "/api/v1/bbs/federation/boards/")
			id, err := uuid.Parse(idStr)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			if b, ok := unlisted[id]; ok {
				_ = json.NewEncoder(w).Encode(b)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIError{Code: CodeNotFound, Message: "not found"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	prov, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{
			Key:      "peer-a",
			Label:    "Peer A",
			BaseURL:  srv.URL,
			Token:    "test-token-a",
			CacheTTL: time.Minute,
		},
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}

	// 1. Cold cache: fetches ListBoards once and resolves both listed boards with 0 GetBoard calls.
	got1, err := prov.GetBoards(ctx, []uuid.UUID{listedA.ID, listedB.ID, listedA.ID})
	if err != nil {
		t.Fatalf("GetBoards(cold) failed: %v", err)
	}
	if len(got1) != 2 {
		t.Fatalf("expected 2 boards, got %d", len(got1))
	}
	if listBoardsCalls.Load() != 1 || getBoardCalls.Load() != 0 {
		t.Fatalf("expected 1 ListBoards / 0 GetBoard on cold cache, got %d / %d", listBoardsCalls.Load(), getBoardCalls.Load())
	}
	if got1[listedA.ID].ProviderKey != prov.Key() {
		t.Fatalf("expected rewritten ProviderKey %q, got %q", prov.Key(), got1[listedA.ID].ProviderKey)
	}

	// 2. Warm cache: 0 additional HTTP calls for listed boards.
	got2, err := prov.GetBoards(ctx, []uuid.UUID{listedA.ID, listedB.ID})
	if err != nil {
		t.Fatalf("GetBoards(warm) failed: %v", err)
	}
	if len(got2) != 2 || listBoardsCalls.Load() != 1 || getBoardCalls.Load() != 0 {
		t.Fatalf("expected warm cache hit with 0 HTTP calls, got len=%d list=%d get=%d", len(got2), listBoardsCalls.Load(), getBoardCalls.Load())
	}

	// 3. Mixed listed + unlisted + missing ID: falls back to bounded concurrent GetBoard only for absent IDs.
	missingID := uuid.New()
	reqIDs := append([]uuid.UUID{listedA.ID, missingID}, unlistedIDs...)
	got3, err := prov.GetBoards(ctx, reqIDs)
	if err != nil {
		t.Fatalf("GetBoards(fallback) failed: %v", err)
	}
	if len(got3) != 1+len(unlistedIDs) {
		t.Fatalf("expected %d boards, got %d", 1+len(unlistedIDs), len(got3))
	}
	if listBoardsCalls.Load() != 1 {
		t.Fatalf("expected warm cache not to re-call ListBoards, got %d", listBoardsCalls.Load())
	}
	if getBoardCalls.Load() != int64(len(unlistedIDs)+1) {
		t.Fatalf("expected %d fallback GetBoard calls, got %d", len(unlistedIDs)+1, getBoardCalls.Load())
	}
	if maxActiveGetBoard.Load() > maxConcurrentRemoteBoardFetches {
		t.Fatalf("expected bounded concurrency <= %d, observed %d", maxConcurrentRemoteBoardFetches, maxActiveGetBoard.Load())
	}
}

func TestBatchBoardResolution_SQLAndHTTPRegression(t *testing.T) {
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
	guildID := snowflake.ID(70001)
	cat, err := store.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope:       bbs.ScopeLocal,
		GuildID:     &guildID,
		ProviderKey: bbs.DefaultProviderKey,
		Slug:        "local-cat",
		Name:        "Local Cat",
	})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}

	var mounts []bbs.BoardMount
	for i := range 6 {
		b, err := store.CreateBoard(ctx, bbs.CreateBoardInput{
			CategoryID:  cat.ID,
			Scope:       bbs.ScopeLocal,
			GuildID:     &guildID,
			ProviderKey: bbs.DefaultProviderKey,
			Slug:        fmt.Sprintf("local-%d", i),
			Name:        fmt.Sprintf("Local %d", i),
		})
		if err != nil {
			t.Fatalf("CreateBoard failed: %v", err)
		}
		mounts = append(mounts, bbs.BoardMount{
			BoardID:     b.ID,
			ProviderKey: bbs.DefaultProviderKey,
			GuildID:     guildID,
			ChannelID:   snowflake.ID(80000 + i),
			Active:      true,
		})
	}

	// Peer A (mounted) and Peer B (unmounted / non-owning).
	remoteCatID := uuid.New()
	remoteBoardA1 := bbs.Board{ID: uuid.New(), CategoryID: remoteCatID, Scope: bbs.ScopeGlobal, Slug: "ra1", Name: "RA1"}
	remoteBoardA2 := bbs.Board{ID: uuid.New(), CategoryID: remoteCatID, Scope: bbs.ScopeGlobal, Slug: "ra2", Name: "RA2"}

	var peerAGetBoardProbes atomic.Int64
	var peerAListBoardsCalls atomic.Int64
	peerASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/bbs/federation/capabilities":
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{ProtocolVersion: ProtocolVersion, PolicyVersion: "v1"})
		case r.URL.Path == "/api/v1/bbs/federation/categories":
			_ = json.NewEncoder(w).Encode(CategoryListResponse{Categories: []bbs.Category{{ID: remoteCatID, Scope: bbs.ScopeGlobal, Slug: "rcat", Name: "RCat"}}})
		case r.URL.Path == "/api/v1/bbs/federation/boards":
			peerAListBoardsCalls.Add(1)
			_ = json.NewEncoder(w).Encode(BoardListResponse{Boards: []bbs.Board{remoteBoardA1, remoteBoardA2}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/bbs/federation/boards/"):
			peerAGetBoardProbes.Add(1)
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIError{Code: CodeNotFound, Message: "not found"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer peerASrv.Close()

	var peerBTotalRequests atomic.Int64
	peerBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerBTotalRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(APIError{Code: CodeNotFound, Message: "not found"})
	}))
	defer peerBSrv.Close()

	provA, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "peer-a", Label: "Peer A", BaseURL: peerASrv.URL, Token: "test-token-a", CacheTTL: time.Minute},
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider(A) failed: %v", err)
	}
	provB, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "peer-b", Label: "Peer B", BaseURL: peerBSrv.URL, Token: "test-token-b", CacheTTL: time.Minute},
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider(B) failed: %v", err)
	}

	mounts = append(mounts,
		bbs.BoardMount{BoardID: remoteBoardA1.ID, ProviderKey: provA.Key(), GuildID: guildID, ChannelID: 81001, Active: true},
		bbs.BoardMount{BoardID: remoteBoardA2.ID, ProviderKey: provA.Key(), GuildID: guildID, ChannelID: 81002, Active: true},
	)

	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	reg.Register(store)
	reg.Register(provA)
	reg.Register(provB)
	svc := bbs.NewService(reg, store, nil, nil, nil)

	var nativeSQLQueries atomic.Int64
	if err := db.Callback().Query().After("gorm:query").Register("test:count_regression_board_sql", func(tx *gorm.DB) {
		if tx.Statement != nil && strings.Contains(tx.Statement.SQL.String(), "bbs_boards") {
			nativeSQLQueries.Add(1)
		}
	}); err != nil {
		t.Fatalf("register callback failed: %v", err)
	}

	got, err := svc.GetBoardsByMounts(ctx, mounts)
	if err != nil {
		t.Fatalf("GetBoardsByMounts failed: %v", err)
	}
	if len(got) != len(mounts) {
		t.Fatalf("expected %d boards, got %d", len(mounts), len(got))
	}
	if nativeSQLQueries.Load() != 1 {
		t.Fatalf("regression: expected 1 native SQL IN query on bbs_boards, got %d", nativeSQLQueries.Load())
	}
	if peerAListBoardsCalls.Load() != 1 || peerAGetBoardProbes.Load() != 0 {
		t.Fatalf("regression: expected 1 ListBoards and 0 GetBoard probes on peerA, got %d / %d",
			peerAListBoardsCalls.Load(), peerAGetBoardProbes.Load())
	}
	if peerBTotalRequests.Load() != 0 {
		t.Fatalf("regression: expected 0 HTTP probes to non-owning peerB, got %d", peerBTotalRequests.Load())
	}
}
