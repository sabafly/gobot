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

package gormstore_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
)

func TestGormStore_GetBoards_SingleSQLInQuery(t *testing.T) {
	ctx := context.Background()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		t.Fatalf("AutoMigrate failed: %v", err)
	}

	store := gormstore.New(db)
	guildID := snowflake.ID(55501)
	cat, err := store.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope:       bbs.ScopeLocal,
		GuildID:     &guildID,
		ProviderKey: bbs.DefaultProviderKey,
		Slug:        "batch-cat",
		Name:        "Batch Category",
	})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}

	const boardCount = 12
	ids := make([]uuid.UUID, 0, boardCount+3)
	for i := range boardCount {
		b, err := store.CreateBoard(ctx, bbs.CreateBoardInput{
			CategoryID:  cat.ID,
			Scope:       bbs.ScopeLocal,
			GuildID:     &guildID,
			ProviderKey: bbs.DefaultProviderKey,
			Slug:        fmt.Sprintf("board-%02d", i),
			Name:        fmt.Sprintf("Board %02d", i),
		})
		if err != nil {
			t.Fatalf("CreateBoard(%d) failed: %v", i, err)
		}
		ids = append(ids, b.ID)
	}
	// Add duplicates, uuid.Nil, and a nonexistent board ID.
	ids = append(ids, ids[0], uuid.Nil, uuid.New())

	var boardSelectCount atomic.Int64
	if err := db.Callback().Query().After("gorm:query").Register("test:count_board_queries", func(tx *gorm.DB) {
		if tx.Statement != nil && strings.Contains(tx.Statement.SQL.String(), "bbs_boards") {
			boardSelectCount.Add(1)
		}
	}); err != nil {
		t.Fatalf("register query callback failed: %v", err)
	}

	// Empty / nil-only input must issue 0 SQL queries.
	emptyGot, err := store.GetBoards(ctx, []uuid.UUID{uuid.Nil})
	if err != nil {
		t.Fatalf("GetBoards(nil) failed: %v", err)
	}
	if len(emptyGot) != 0 || boardSelectCount.Load() != 0 {
		t.Fatalf("expected 0 results and 0 SQL queries for nil-only input, got %d / %d", len(emptyGot), boardSelectCount.Load())
	}

	got, err := store.GetBoards(ctx, ids)
	if err != nil {
		t.Fatalf("GetBoards failed: %v", err)
	}
	if len(got) != boardCount {
		t.Fatalf("expected %d resolved boards, got %d", boardCount, len(got))
	}
	if boardSelectCount.Load() != 1 {
		t.Fatalf("expected exactly 1 SQL IN query on bbs_boards for %d boards, got %d", boardCount, boardSelectCount.Load())
	}
}
