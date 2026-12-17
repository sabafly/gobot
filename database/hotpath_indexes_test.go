package database

import (
	"strings"
	"testing"

	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/database/models"
)

func TestCompositeHotPathIndexes_RolePanelEditsAndWordSuffixes(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger:                                   logger.Default.LogMode(logger.Silent),
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, m := range []any{&models.RolePanelEdit{}, &models.WordSuffix{}} {
		if err := createSQLiteBaseTable(db, m); err != nil {
			t.Fatalf("createSQLiteBaseTable(%T) failed: %v", m, err)
		}
		stmt := &gorm.Statement{DB: db}
		if err := stmt.Parse(m); err != nil {
			t.Fatalf("parse GORM schema for %T: %v", m, err)
		}
		for _, idx := range stmt.Schema.ParseIndexes() {
			if err := db.Migrator().CreateIndex(m, idx.Name); err != nil {
				t.Fatalf("CreateIndex(%T, %s) failed: %v", m, idx.Name, err)
			}
		}
	}

	type indexXInfoRow struct {
		Seqno int    `gorm:"column:seqno"`
		Cid   int    `gorm:"column:cid"`
		Name  string `gorm:"column:name"`
		Desc  int    `gorm:"column:desc"`
		Key   int    `gorm:"column:key"`
	}

	for _, tc := range []struct {
		indexName string
		wantCols  []string
	}{
		{
			indexName: "idx_role_panel_edits_channel_emoji_author",
			wantCols:  []string{"channel_id", "emoji_author"},
		},
		{
			indexName: "idx_word_suffixes_owner_guild",
			wantCols:  []string{"owner_id", "guild_id"},
		},
	} {
		var rows []indexXInfoRow
		if err := db.Raw("PRAGMA index_xinfo(`" + tc.indexName + "`)").Scan(&rows).Error; err != nil {
			t.Fatalf("PRAGMA index_xinfo(%s) failed: %v", tc.indexName, err)
		}
		var gotCols []string
		for _, r := range rows {
			if r.Key == 1 {
				gotCols = append(gotCols, r.Name)
			}
		}
		if len(gotCols) != len(tc.wantCols) {
			t.Fatalf("index %s columns = %v, want %v", tc.indexName, gotCols, tc.wantCols)
		}
		for i, want := range tc.wantCols {
			if gotCols[i] != want {
				t.Errorf("index %s col[%d] = %q, want %q", tc.indexName, i, gotCols[i], want)
			}
		}
	}

	// Verify SQLite EXPLAIN QUERY PLAN uses the composite indexes.
	type planRow struct {
		Detail string `gorm:"column:detail"`
	}

	var rolePlan []planRow
	if err := db.Raw(
		"EXPLAIN QUERY PLAN SELECT * FROM role_panel_edits WHERE channel_id = ? AND emoji_author = ? AND token IS NOT NULL",
		snowflake.ID(1), snowflake.ID(2),
	).Scan(&rolePlan).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN role_panel_edits failed: %v", err)
	}
	var roleDetails []string
	for _, r := range rolePlan {
		roleDetails = append(roleDetails, r.Detail)
	}
	if !strings.Contains(strings.Join(roleDetails, "; "), "idx_role_panel_edits_channel_emoji_author") {
		t.Errorf("expected role_panel_edits query to use idx_role_panel_edits_channel_emoji_author, got: %v", roleDetails)
	}

	var suffixPlan []planRow
	if err := db.Raw(
		"EXPLAIN QUERY PLAN SELECT * FROM word_suffixes WHERE owner_id = ? AND (guild_id = ? OR guild_id IS NULL) LIMIT 2",
		snowflake.ID(1), snowflake.ID(2),
	).Scan(&suffixPlan).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN word_suffixes failed: %v", err)
	}
	var suffixDetails []string
	for _, r := range suffixPlan {
		suffixDetails = append(suffixDetails, r.Detail)
	}
	if !strings.Contains(strings.Join(suffixDetails, "; "), "idx_word_suffixes_owner_guild") {
		t.Errorf("expected word_suffixes query to use idx_word_suffixes_owner_guild, got: %v", suffixDetails)
	}
}
