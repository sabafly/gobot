package database

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/mysql"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/xppoint"
)

var hotIndexModels = []any{
	&models.RolePanelEdit{},
	&models.RolePanelPlaced{},
	&models.Currency{},
	&models.Member{},
	&models.MessageRemind{},
	&models.CurrencyTaxConfig{},
	&models.CurrencyPendingTax{},
	&models.CurrencySeason{},
}

var newHotIndexNames = []string{
	"idx_role_panel_edits_channel_id",
	"idx_role_panel_placeds_channel_message",
	"idx_currencies_guild_points",
	"idx_members_guild_xp",
	"idx_message_reminds_time",
	"idx_currency_tax_configs_enabled_next",
	"idx_currency_pending_tax_due",
	"idx_currency_seasons_active_end",
	"idx_currency_seasons_pending_end",
	"idx_currency_seasons_pending_start",
}

// createSQLiteBaseTable creates a table without secondary indexes for models whose
// GORM struct tags (or their associated Guild/User models) contain MySQL-specific
// column types (e.g. "bigint(20) unsigned") that SQLite rejects during CREATE TABLE.
func createSQLiteBaseTable(db *gorm.DB, model any) error {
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
		dbType := strings.ToLower(field.TagSettings["TYPE"])
		switch {
		case field.GORMDataType == "time" || field.DataType == "time" || dbType == "datetime" || dbType == "timestamp":
			colType = "DATETIME"
		case field.GORMDataType == "int" || field.GORMDataType == "uint" || field.GORMDataType == "bool":
			colType = "INTEGER"
		case field.GORMDataType == "float":
			colType = "REAL"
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

func openHotIndexTestDB(tb testing.TB) *gorm.DB {
	tb.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger:                                   logger.Default.LogMode(logger.Silent),
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		tb.Fatalf("failed to open sqlite DB: %v", err)
	}

	// Create SQLite-compatible base tables (since Guild/User/Currency models carry
	// MySQL-specific "bigint(20) unsigned" column tags) and then apply every
	// GORM-declared index through db.Migrator().CreateIndex, which is the exact
	// index creation path executed by db.AutoMigrate.
	for _, m := range hotIndexModels {
		if err := createSQLiteBaseTable(db, m); err != nil {
			tb.Fatalf("failed to create sqlite base table for %T: %v", m, err)
		}
		stmt := &gorm.Statement{DB: db}
		if err := stmt.Parse(m); err != nil {
			tb.Fatalf("failed to parse GORM schema for %T: %v", m, err)
		}
		for _, idx := range stmt.Schema.ParseIndexes() {
			if err := db.Migrator().CreateIndex(m, idx.Name); err != nil {
				tb.Fatalf("CreateIndex(%T, %s) failed: %v", m, idx.Name, err)
			}
		}
	}

	return db
}

type expectedIndexCol struct {
	name string
	desc int // 0 = ASC, 1 = DESC
}

func TestHotTableIndexes_AutoMigrate(t *testing.T) {
	db := openHotIndexTestDB(t)

	expected := map[string]struct {
		table string
		cols  []expectedIndexCol
	}{
		"idx_role_panel_edits_channel_id": {
			table: "role_panel_edits",
			cols: []expectedIndexCol{
				{name: "channel_id", desc: 0},
			},
		},
		"idx_role_panel_placeds_channel_message": {
			table: "role_panel_placeds",
			cols: []expectedIndexCol{
				{name: "channel_id", desc: 0},
				{name: "message_id", desc: 0},
			},
		},
		"idx_currencies_guild_points": {
			table: "currencies",
			cols: []expectedIndexCol{
				{name: "guild_id", desc: 0},
				{name: "points", desc: 1},
			},
		},
		"idx_members_guild_xp": {
			table: "members",
			cols: []expectedIndexCol{
				{name: "guild_id", desc: 0},
				{name: "xp", desc: 1},
			},
		},
		"idx_message_reminds_time": {
			table: "message_reminds",
			cols: []expectedIndexCol{
				{name: "time", desc: 0},
			},
		},
		"idx_currency_tax_configs_enabled_next": {
			table: "currency_tax_configs",
			cols: []expectedIndexCol{
				{name: "enabled", desc: 0},
				{name: "next_tax_time", desc: 0},
			},
		},
		"idx_currency_pending_tax_due": {
			table: "currency_pending_taxes",
			cols: []expectedIndexCol{
				{name: "collected", desc: 0},
				{name: "exempted", desc: 0},
				{name: "collect_time", desc: 0},
			},
		},
		"idx_currency_seasons_active_end": {
			table: "currency_seasons",
			cols: []expectedIndexCol{
				{name: "is_active", desc: 0},
				{name: "end_time", desc: 0},
			},
		},
		"idx_currency_seasons_pending_end": {
			table: "currency_seasons",
			cols: []expectedIndexCol{
				{name: "is_active", desc: 0},
				{name: "has_awarded", desc: 0},
				{name: "end_time", desc: 0},
			},
		},
		"idx_currency_seasons_pending_start": {
			table: "currency_seasons",
			cols: []expectedIndexCol{
				{name: "is_active", desc: 0},
				{name: "has_awarded", desc: 0},
				{name: "start_time", desc: 0},
			},
		},
	}

	type sqliteMasterRow struct {
		Name    string `gorm:"column:name"`
		TblName string `gorm:"column:tbl_name"`
		SQL     string `gorm:"column:sql"`
	}
	type indexXInfoRow struct {
		Seqno int     `gorm:"column:seqno"`
		Cid   int     `gorm:"column:cid"`
		Name  *string `gorm:"column:name"`
		Desc  int     `gorm:"column:desc"`
		Coll  string  `gorm:"column:coll"`
		Key   int     `gorm:"column:key"`
	}

	for idxName, want := range expected {
		var master sqliteMasterRow
		err := db.Raw("SELECT name, tbl_name, sql FROM sqlite_master WHERE type = 'index' AND name = ?", idxName).Scan(&master).Error
		if err != nil {
			t.Fatalf("failed to query sqlite_master for %s: %v", idxName, err)
		}
		if master.Name != idxName {
			t.Fatalf("expected index %q in sqlite_master, not found", idxName)
		}
		if master.TblName != want.table {
			t.Errorf("index %q: got table %q, want %q", idxName, master.TblName, want.table)
		}

		var xinfo []indexXInfoRow
		if err := db.Raw(fmt.Sprintf("PRAGMA index_xinfo(`%s`)", idxName)).Scan(&xinfo).Error; err != nil {
			t.Fatalf("PRAGMA index_xinfo(%s) failed: %v", idxName, err)
		}

		var keyCols []expectedIndexCol
		for _, col := range xinfo {
			if col.Key == 1 && col.Name != nil {
				keyCols = append(keyCols, expectedIndexCol{name: *col.Name, desc: col.Desc})
			}
		}

		if len(keyCols) != len(want.cols) {
			t.Fatalf("index %q (%s): got %d key columns %+v, want %+v", idxName, master.SQL, len(keyCols), keyCols, want.cols)
		}
		for i := range want.cols {
			if keyCols[i] != want.cols[i] {
				t.Errorf("index %q col[%d] (%s): got %+v, want %+v", idxName, i, master.SQL, keyCols[i], want.cols[i])
			}
		}
	}

	// Verify existing unique index on members is preserved unchanged.
	var memberUnique sqliteMasterRow
	if err := db.Raw("SELECT name, tbl_name, sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_member_guild_user'").Scan(&memberUnique).Error; err != nil {
		t.Fatalf("failed to query idx_member_guild_user: %v", err)
	}
	if memberUnique.Name != "idx_member_guild_user" || !strings.Contains(strings.ToUpper(memberUnique.SQL), "UNIQUE") {
		t.Errorf("expected existing unique index idx_member_guild_user to be preserved, got %+v", memberUnique)
	}
}

func seedHotTables(tb testing.TB, db *gorm.DB, rowCount int) {
	tb.Helper()
	seedHotTablesNoAnalyze(tb, db, rowCount)
	if err := db.Exec("ANALYZE").Error; err != nil {
		tb.Fatalf("ANALYZE failed: %v", err)
	}
}

func seedHotTablesNoAnalyze(tb testing.TB, db *gorm.DB, rowCount int) {
	tb.Helper()
	now := time.Now().UTC().Truncate(time.Second)

	const batchSize = 500
	err := db.Transaction(func(tx *gorm.DB) error {
		edits := make([]models.RolePanelEdit, 0, batchSize)
		placeds := make([]models.RolePanelPlaced, 0, batchSize)
		currencies := make([]models.Currency, 0, batchSize)
		members := make([]models.Member, 0, batchSize)
		reminds := make([]models.MessageRemind, 0, batchSize)
		taxConfigs := make([]models.CurrencyTaxConfig, 0, batchSize)
		pendingTaxes := make([]models.CurrencyPendingTax, 0, batchSize)
		seasons := make([]models.CurrencySeason, 0, batchSize)

		for i := range rowCount {
			guildID := snowflake.ID(1000 + (i % 50))
			userID := snowflake.ID(100000 + i)
			channelID := snowflake.ID(200000 + (i % 500))
			msgID := snowflake.ID(300000 + i)

			edits = append(edits, models.RolePanelEdit{
				ID:        uuid.New(),
				ChannelID: channelID,
				GuildID:   guildID,
				ParentID:  uuid.New(),
			})
			placeds = append(placeds, models.RolePanelPlaced{
				ID:          uuid.New(),
				MessageID:   &msgID,
				ChannelID:   channelID,
				Type:        "reaction",
				Name:        "panel",
				GuildID:     guildID,
				RolePanelID: uuid.New(),
			})
			currencies = append(currencies, models.Currency{
				UserID:  userID,
				GuildID: guildID,
				Points:  int64((i * 7919) % 100000),
			})
			members = append(members, models.Member{
				GuildID: guildID,
				UserID:  userID,
				XP:      xppoint.XP((i * 7919) % 100000),
				LastXP:  now,
			})
			// Realistic 1-minute scheduler selectivity: a few due rows among many future/historical rows.
			remindTime := now.Add(time.Duration(i+1) * time.Minute)
			if i < 5 {
				remindTime = now.Add(-time.Duration(i+1) * time.Second)
			}
			reminds = append(reminds, models.MessageRemind{
				ID:        uuid.New(),
				GuildID:   guildID,
				ChannelID: channelID,
				AuthorID:  userID,
				Time:      remindTime,
				Content:   "remind",
				Name:      "r",
			})
			taxEnabled := i%10 == 0
			taxTime := now.Add(time.Duration(i+1) * time.Hour)
			if i < 5 {
				taxEnabled = true
				taxTime = now.Add(-time.Minute)
			}
			taxConfigs = append(taxConfigs, models.CurrencyTaxConfig{
				GuildID:      snowflake.ID(500000 + i),
				Rate:         5,
				IntervalDays: 7,
				NextTaxTime:  taxTime,
				Enabled:      taxEnabled,
			})
			// Mix of active due, active future, historical exempted, and historical collected rows.
			var taxCollected, taxExempted bool
			var collectTime time.Time
			switch {
			case i < 6: // active due (includes guildID 1005 at i == 5)
				taxCollected = false
				taxExempted = false
				collectTime = now.Add(-time.Duration(i+1) * time.Minute)
			case i < 20: // active future
				taxCollected = false
				taxExempted = false
				collectTime = now.Add(time.Duration(i+1) * time.Hour)
			case i%10 == 0: // historical exempted
				taxCollected = false
				taxExempted = true
				collectTime = now.Add(-time.Duration(i+1) * time.Hour)
			default: // historical collected
				taxCollected = true
				taxExempted = false
				collectTime = now.Add(-time.Duration(i+1) * time.Hour)
			}
			pendingTaxes = append(pendingTaxes, models.CurrencyPendingTax{
				ID:            uuid.New(),
				GuildID:       guildID,
				UserID:        userID,
				BasePoints:    1000,
				TaxAmount:     50,
				CalculateTime: collectTime.Add(-7 * 24 * time.Hour),
				CollectTime:   collectTime,
				Collected:     taxCollected,
				Exempted:      taxExempted,
			})
			// Mix of active, completed, expired-scheduled, and future-scheduled seasons.
			var isActive, hasAwarded bool
			var startTime, endTime time.Time
			switch {
			case i < 5: // active and ending
				isActive = true
				hasAwarded = false
				startTime = now.Add(-24 * time.Hour)
				endTime = now.Add(-time.Minute)
			case i < 10: // expired scheduled (not active, not awarded, end <= now)
				isActive = false
				hasAwarded = false
				startTime = now.Add(-48 * time.Hour)
				endTime = now.Add(-time.Minute)
			case i < 15: // ready to start scheduled (not active, not awarded, start <= now < end)
				isActive = false
				hasAwarded = false
				startTime = now.Add(-time.Minute)
				endTime = now.Add(24 * time.Hour)
			case i%10 == 0: // active ongoing
				isActive = true
				hasAwarded = false
				startTime = now.Add(-time.Hour)
				endTime = now.Add(24 * time.Hour)
			default: // historical awarded seasons
				isActive = false
				hasAwarded = true
				startTime = now.Add(-72 * time.Hour)
				endTime = now.Add(-24 * time.Hour)
			}
			seasons = append(seasons, models.CurrencySeason{
				ID:         uuid.New(),
				GuildID:    guildID,
				Name:       "season",
				StartTime:  startTime,
				EndTime:    endTime,
				IsActive:   isActive,
				HasAwarded: hasAwarded,
				Criteria:   "earned",
			})

			if len(edits) == batchSize || i == rowCount-1 {
				if err := tx.Create(&edits).Error; err != nil {
					return err
				}
				if err := tx.Create(&placeds).Error; err != nil {
					return err
				}
				if err := tx.Create(&currencies).Error; err != nil {
					return err
				}
				if err := tx.Create(&members).Error; err != nil {
					return err
				}
				if err := tx.Create(&reminds).Error; err != nil {
					return err
				}
				if err := tx.Create(&taxConfigs).Error; err != nil {
					return err
				}
				if err := tx.Create(&pendingTaxes).Error; err != nil {
					return err
				}
				if err := tx.Create(&seasons).Error; err != nil {
					return err
				}
				edits = edits[:0]
				placeds = placeds[:0]
				currencies = currencies[:0]
				members = members[:0]
				reminds = reminds[:0]
				taxConfigs = taxConfigs[:0]
				pendingTaxes = pendingTaxes[:0]
				seasons = seasons[:0]
			}
		}
		return nil
	})
	if err != nil {
		tb.Fatalf("failed to seed hot tables: %v", err)
	}
}

type explainPlanRow struct {
	ID      int    `gorm:"column:id"`
	Parent  int    `gorm:"column:parent"`
	NotUsed int    `gorm:"column:notused"`
	Detail  string `gorm:"column:detail"`
}

func explainQueryPlan(t *testing.T, db *gorm.DB, sqlQuery string, args ...any) []string {
	t.Helper()
	var rows []explainPlanRow
	if err := db.Raw("EXPLAIN QUERY PLAN "+sqlQuery, args...).Scan(&rows).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed for %q: %v", sqlQuery, err)
	}
	details := make([]string, len(rows))
	for i, r := range rows {
		details[i] = r.Detail
	}
	return details
}

func TestHotQueries_ExplainQueryPlan(t *testing.T) {
	db := openHotIndexTestDB(t)
	seedHotTables(t, db, 1000)

	now := time.Now().UTC().Truncate(time.Second)
	guildID := snowflake.ID(1005)
	userID := snowflake.ID(100005)
	channelID := snowflake.ID(200005)
	messageID := snowflake.ID(300005)

	cases := []struct {
		name            string
		table           string
		sql             string
		args            []any
		allowedIndexes  []string
		forbidTempBTree bool
	}{
		{
			name:           "1_role_panel_edits_by_channel",
			table:          "role_panel_edits",
			sql:            "SELECT * FROM role_panel_edits WHERE channel_id = ?",
			args:           []any{channelID},
			allowedIndexes: []string{"idx_role_panel_edits_channel_id", "idx_role_panel_edits_channel_emoji_author"},
		},
		{
			name:           "2_role_panel_placeds_by_channel_message",
			table:          "role_panel_placeds",
			sql:            "SELECT * FROM role_panel_placeds WHERE channel_id = ? AND message_id = ? ORDER BY id LIMIT 1",
			args:           []any{channelID, messageID},
			allowedIndexes: []string{"idx_role_panel_placeds_channel_message"},
		},
		{
			name:            "3_currencies_inGuildRanking",
			table:           "currencies",
			sql:             "SELECT user_id, RANK() OVER (ORDER BY points DESC) AS rank, points FROM currencies WHERE guild_id = ? LIMIT 10 OFFSET 0",
			args:            []any{guildID},
			allowedIndexes:  []string{"idx_currencies_guild_points"},
			forbidTempBTree: true,
		},
		{
			name:            "4_currencies_GetCurrency_rank",
			table:           "currencies",
			sql:             "SELECT * FROM (SELECT user_id, RANK() OVER (ORDER BY points DESC) AS rank, points FROM currencies WHERE guild_id = ?) as u WHERE user_id = ?",
			args:            []any{guildID, userID},
			allowedIndexes:  []string{"idx_currencies_guild_points"},
			forbidTempBTree: true,
		},
		{
			name:            "5_currencies_SeasonStatusHandler_top10",
			table:           "currencies",
			sql:             "SELECT * FROM currencies WHERE guild_id = ? ORDER BY points DESC LIMIT 10",
			args:            []any{guildID},
			allowedIndexes:  []string{"idx_currencies_guild_points"},
			forbidTempBTree: true,
		},
		{
			name:            "6_currencies_SeasonRankingHandler_top20",
			table:           "currencies",
			sql:             "SELECT * FROM currencies WHERE guild_id = ? ORDER BY points DESC LIMIT 20",
			args:            []any{guildID},
			allowedIndexes:  []string{"idx_currencies_guild_points"},
			forbidTempBTree: true,
		},
		{
			name:            "7_members_rank_all",
			table:           "members",
			sql:             "SELECT * FROM members WHERE guild_id = ? ORDER BY xp DESC",
			args:            []any{guildID},
			allowedIndexes:  []string{"idx_members_guild_xp"},
			forbidTempBTree: true,
		},
		{
			name:            "8_members_leaderboard_page",
			table:           "members",
			sql:             "SELECT * FROM members WHERE guild_id = ? ORDER BY xp DESC LIMIT 25 OFFSET 0",
			args:            []any{guildID},
			allowedIndexes:  []string{"idx_members_guild_xp"},
			forbidTempBTree: true,
		},
		{
			name:            "9_members_transfer_pluck_ids",
			table:           "members",
			sql:             "SELECT id FROM members WHERE guild_id = ? ORDER BY xp DESC",
			args:            []any{guildID},
			allowedIndexes:  []string{"idx_members_guild_xp"},
			forbidTempBTree: true,
		},
		{
			name:           "10_message_reminds_due",
			table:          "message_reminds",
			sql:            "SELECT * FROM message_reminds WHERE time < ?",
			args:           []any{now},
			allowedIndexes: []string{"idx_message_reminds_time"},
		},
		{
			name:           "11_currency_tax_configs_due",
			table:          "currency_tax_configs",
			sql:            "SELECT * FROM currency_tax_configs WHERE enabled = ? AND next_tax_time <= ?",
			args:           []any{true, now},
			allowedIndexes: []string{"idx_currency_tax_configs_enabled_next"},
		},
		{
			name:           "12_currency_seasons_active_ending",
			table:          "currency_seasons",
			sql:            "SELECT * FROM currency_seasons WHERE is_active = ? AND end_time <= ?",
			args:           []any{true, now},
			allowedIndexes: []string{"idx_currency_seasons_active_end"},
		},
		{
			name:           "13_currency_seasons_expired_scheduled",
			table:          "currency_seasons",
			sql:            "SELECT * FROM currency_seasons WHERE is_active = ? AND has_awarded = ? AND end_time <= ?",
			args:           []any{false, false, now},
			allowedIndexes: []string{"idx_currency_seasons_pending_end"},
		},
		{
			name:           "14_currency_seasons_starting_scheduled",
			table:          "currency_seasons",
			sql:            "SELECT * FROM currency_seasons WHERE is_active = ? AND has_awarded = ? AND start_time <= ? AND end_time > ?",
			args:           []any{false, false, now, now},
			allowedIndexes: []string{"idx_currency_seasons_pending_start", "idx_currency_seasons_pending_end"},
		},
		{
			name:           "15_currency_pending_taxes_due",
			table:          "currency_pending_taxes",
			sql:            "SELECT * FROM currency_pending_taxes WHERE collected = ? AND exempted = ? AND collect_time <= ?",
			args:           []any{false, false, now},
			allowedIndexes: []string{"idx_currency_pending_tax_due"},
		},
		{
			name:           "16_currency_pending_taxes_due_by_guild",
			table:          "currency_pending_taxes",
			sql:            "SELECT * FROM currency_pending_taxes WHERE collected = ? AND exempted = ? AND collect_time <= ? AND guild_id = ?",
			args:           []any{false, false, now, guildID},
			allowedIndexes: []string{"idx_currency_pending_tax_due", "idx_currency_pending_taxes_guild_id"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			details := explainQueryPlan(t, db, tc.sql, tc.args...)
			joined := strings.Join(details, " | ")
			t.Logf("plan: %s", joined)

			var foundSearch bool
			for _, d := range details {
				if strings.HasPrefix(d, "SCAN "+tc.table) {
					t.Errorf("unexpected full table SCAN on %s: %s", tc.table, joined)
				}
				if tc.forbidTempBTree && strings.Contains(d, "USE TEMP B-TREE FOR ORDER BY") {
					t.Errorf("unexpected temp B-tree sort on %s: %s", tc.table, joined)
				}
				if strings.HasPrefix(d, "SEARCH "+tc.table+" USING") {
					for _, idx := range tc.allowedIndexes {
						if strings.Contains(d, idx) {
							foundSearch = true
						}
					}
				}
			}
			if !foundSearch {
				t.Errorf("expected SEARCH %s USING one of %v, got plan: %s", tc.table, tc.allowedIndexes, joined)
			}
		})
	}

	// Verify idx_currency_pending_tax_due is still chosen even when a legacy
	// single-column collect_time index remains present (AutoMigrate does not drop old indexes).
	t.Run("legacy_collect_time_index_coexistence", func(t *testing.T) {
		if err := db.Exec("CREATE INDEX idx_currency_pending_taxes_collect_time ON currency_pending_taxes (collect_time)").Error; err != nil {
			t.Fatalf("failed to create legacy collect_time index: %v", err)
		}
		if err := db.Exec("ANALYZE").Error; err != nil {
			t.Fatalf("ANALYZE failed: %v", err)
		}

		for _, q := range []struct {
			name           string
			sql            string
			args           []any
			allowedIndexes []string
		}{
			{
				name:           "scheduler",
				sql:            "SELECT * FROM currency_pending_taxes WHERE collected = ? AND exempted = ? AND collect_time <= ?",
				args:           []any{false, false, now},
				allowedIndexes: []string{"idx_currency_pending_tax_due"},
			},
			{
				name:           "guild_filtered",
				sql:            "SELECT * FROM currency_pending_taxes WHERE collected = ? AND exempted = ? AND collect_time <= ? AND guild_id = ?",
				args:           []any{false, false, now, guildID},
				allowedIndexes: []string{"idx_currency_pending_tax_due", "idx_currency_pending_taxes_guild_id"},
			},
		} {
			t.Run(q.name, func(t *testing.T) {
				details := explainQueryPlan(t, db, q.sql, q.args...)
				joined := strings.Join(details, " | ")
				t.Logf("plan: %s", joined)
				var foundSearch bool
				for _, d := range details {
					if strings.HasPrefix(d, "SCAN currency_pending_taxes") {
						t.Errorf("unexpected full table SCAN: %s", joined)
					}
					if strings.Contains(d, "idx_currency_pending_taxes_collect_time") {
						t.Errorf("unexpected legacy collect_time index selection: %s", joined)
					}
					if strings.HasPrefix(d, "SEARCH currency_pending_taxes USING") {
						for _, idx := range q.allowedIndexes {
							if strings.Contains(d, idx) {
								foundSearch = true
							}
						}
					}
				}
				if !foundSearch {
					t.Errorf("expected SEARCH currency_pending_taxes USING one of %v, got plan: %s", q.allowedIndexes, joined)
				}
			})
		}
	})
}

func BenchmarkHotQueries(b *testing.B) {
	const seedRows = 10000

	for _, withIndexes := range []bool{false, true} {
		mode := "no_index"
		if withIndexes {
			mode = "with_index"
		}

		b.Run(mode, func(b *testing.B) {
			db := openHotIndexTestDB(b)
			if !withIndexes {
				for _, idx := range newHotIndexNames {
					if err := db.Exec(fmt.Sprintf("DROP INDEX IF EXISTS `%s`", idx)).Error; err != nil {
						b.Fatalf("failed to drop index %s: %v", idx, err)
					}
				}
			}
			seedHotTables(b, db, seedRows)

			now := time.Now().UTC().Truncate(time.Second)
			guildID := snowflake.ID(1005)
			userID := snowflake.ID(100005)
			channelID := snowflake.ID(200005)
			messageID := snowflake.ID(300005)

			b.Run("role_panel_edits_by_channel", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var edits []models.RolePanelEdit
					if err := db.Where("channel_id = ?", channelID).Find(&edits).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("role_panel_placeds_by_channel_message", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var place models.RolePanelPlaced
					if err := db.Where("channel_id = ? AND message_id = ?", channelID, messageID).First(&place).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("currencies_inGuildRanking", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var rankQuery []struct {
						UserID snowflake.ID `gorm:"column:user_id"`
						Rank   int          `gorm:"column:rank"`
						Points int64        `gorm:"column:points"`
					}
					if err := db.Model(&models.Currency{}).
						Select("user_id", "RANK() OVER (ORDER BY points DESC) AS rank", "points").
						Where("guild_id = ?", guildID).
						Limit(10).
						Offset(0).
						Scan(&rankQuery).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("currencies_GetCurrency_rank", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var rankQuery struct {
						UserID snowflake.ID `gorm:"column:user_id"`
						Rank   int          `gorm:"column:rank"`
						Points int64        `gorm:"column:points"`
					}
					if err := db.Table("(?) as u", db.Model(&models.Currency{}).
						Select("user_id", "RANK() OVER (ORDER BY points DESC) AS rank", "points").
						Where("guild_id = ?", guildID)).
						Where("user_id = ?", userID).
						Find(&rankQuery).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("currencies_season_top10", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var gp []models.Currency
					if err := db.Where("guild_id = ?", guildID).Order("points desc").Limit(10).Find(&gp).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("members_leaderboard_top25", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var members []models.Member
					if err := db.Where("guild_id = ?", guildID).Order("xp desc").Offset(0).Limit(25).Find(&members).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("message_reminds_due", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var reminds []models.MessageRemind
					if err := db.Where("time < ?", now).Find(&reminds).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("currency_tax_configs_due", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var cfgs []models.CurrencyTaxConfig
					if err := db.Where("enabled = ? AND next_tax_time <= ?", true, now).Find(&cfgs).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("currency_seasons_active_ending", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var seasons []models.CurrencySeason
					if err := db.Where("is_active = ? AND end_time <= ?", true, now).Find(&seasons).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("currency_seasons_expired_scheduled", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var seasons []models.CurrencySeason
					if err := db.Where("is_active = ? AND has_awarded = ? AND end_time <= ?", false, false, now).Find(&seasons).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("currency_seasons_starting_scheduled", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var seasons []models.CurrencySeason
					if err := db.Where("is_active = ? AND has_awarded = ? AND start_time <= ? AND end_time > ?", false, false, now, now).Find(&seasons).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("currency_pending_taxes_due", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var pending []models.CurrencyPendingTax
					if err := db.Where("collected = ? AND exempted = ? AND collect_time <= ?", false, false, now).Find(&pending).Error; err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("currency_pending_taxes_due_by_guild", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var pending []models.CurrencyPendingTax
					if err := db.Where("collected = ? AND exempted = ? AND collect_time <= ?", false, false, now).
						Where("guild_id = ?", guildID).Find(&pending).Error; err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

func createMySQLUUIDBaseTable(db *gorm.DB, model any) error {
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
		colType := "text"
		dbType := strings.ToLower(field.TagSettings["TYPE"])
		switch {
		case dbType == "uuid":
			colType = "char(36)"
		case dbType != "":
			colType = dbType
		case field.GORMDataType == "time" || field.DataType == "time":
			colType = "datetime"
		case field.GORMDataType == "bool":
			colType = "tinyint(1)"
		case field.GORMDataType == "int" || field.GORMDataType == "uint":
			colType = "bigint"
		case field.GORMDataType == "float":
			colType = "double"
		case field.GORMDataType == "string":
			colType = "varchar(255)"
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
	query := fmt.Sprintf("CREATE TABLE IF NOT EXISTS `%s` (%s%s)", tableName, strings.Join(columns, ", "), pkConstraint)
	return db.Exec(query).Error
}

// TestHotQueries_MySQLExplain runs NewDB (full AutoMigrate) and EXPLAIN against a
// live MySQL 8.0 instance when GOBOT_TEST_MYSQL_DSN is set.
func TestHotQueries_MySQLExplain(t *testing.T) {
	dsn := os.Getenv("GOBOT_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("GOBOT_TEST_MYSQL_DSN not set; skipping live MySQL 8.0 EXPLAIN verification")
	}

	zeroPrecision := 0
	db, err := gorm.Open(mysql.New(mysql.Config{
		DSN:                      dsn,
		DefaultDatetimePrecision: &zeroPrecision,
	}), &gorm.Config{
		Logger:                                   logger.Default.LogMode(logger.Silent),
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		t.Fatalf("failed to open mysql DB: %v", err)
	}

	// Models without MariaDB-only "type:uuid" column tags migrate directly via AutoMigrate on MySQL 8.0.
	mysqlDirectModels := []any{
		&models.Currency{},
		&models.Member{},
		&models.CurrencyTaxConfig{},
		&models.CurrencyPendingTax{},
		&models.CurrencySeason{},
	}
	if err := db.AutoMigrate(mysqlDirectModels...); err != nil {
		t.Fatalf("MySQL AutoMigrate failed: %v", err)
	}

	// Models with MariaDB "type:uuid" tags (RolePanelEdit, RolePanelPlaced, MessageRemind):
	// try AutoMigrate first (succeeds on MariaDB), and on MySQL 8.0 create base tables
	// with char(36) for uuid columns then apply GORM indexes via db.Migrator().CreateIndex.
	uuidModels := []any{
		&models.RolePanelEdit{},
		&models.RolePanelPlaced{},
		&models.MessageRemind{},
	}
	for _, m := range uuidModels {
		if err := db.AutoMigrate(m); err != nil {
			if errCreate := createMySQLUUIDBaseTable(db, m); errCreate != nil {
				t.Fatalf("failed to create mysql base table for %T: %v (AutoMigrate err: %v)", m, errCreate, err)
			}
			stmt := &gorm.Statement{DB: db}
			if errParse := stmt.Parse(m); errParse != nil {
				t.Fatalf("failed to parse GORM schema for %T: %v", m, errParse)
			}
			for _, idx := range stmt.Schema.ParseIndexes() {
				if !db.Migrator().HasIndex(m, idx.Name) {
					if errIdx := db.Migrator().CreateIndex(m, idx.Name); errIdx != nil {
						t.Fatalf("CreateIndex(%T, %s) failed: %v", m, idx.Name, errIdx)
					}
				}
			}
		}
	}

	// Seed required parent User/Guild/RolePanel rows for FK constraints, then seed hot tables.
	if err := db.Exec("SET FOREIGN_KEY_CHECKS = 0").Error; err != nil {
		t.Fatalf("failed to disable FK checks: %v", err)
	}
	defer func() {
		_ = db.Exec("SET FOREIGN_KEY_CHECKS = 1").Error
	}()

	for _, tbl := range []string{
		"role_panel_edits", "role_panel_placeds", "currencies",
		"members", "message_reminds", "currency_tax_configs", "currency_pending_taxes", "currency_seasons",
	} {
		if err := db.Exec("TRUNCATE TABLE " + tbl).Error; err != nil {
			t.Fatalf("failed to truncate %s: %v", tbl, err)
		}
	}

	seedHotTablesNoAnalyze(t, db, 1000)

	for _, tbl := range []string{
		"role_panel_edits", "role_panel_placeds", "currencies",
		"members", "message_reminds", "currency_tax_configs", "currency_pending_taxes", "currency_seasons",
	} {
		if err := db.Exec("ANALYZE TABLE " + tbl).Error; err != nil {
			t.Fatalf("ANALYZE TABLE %s failed: %v", tbl, err)
		}
	}

	type mysqlExplainRow struct {
		ID           int     `gorm:"column:id"`
		SelectType   string  `gorm:"column:select_type"`
		Table        *string `gorm:"column:table"`
		Type         *string `gorm:"column:type"`
		PossibleKeys *string `gorm:"column:possible_keys"`
		Key          *string `gorm:"column:key"`
		Extra        *string `gorm:"column:Extra"`
	}

	now := time.Now().UTC().Truncate(time.Second)
	guildID := snowflake.ID(1005)
	userID := snowflake.ID(100005)
	channelID := snowflake.ID(200005)
	messageID := snowflake.ID(300005)

	cases := []struct {
		name           string
		table          string
		sql            string
		args           []any
		allowedIndexes []string
		forbidFilesort bool
	}{
		{
			name:           "1_role_panel_edits_by_channel",
			table:          "role_panel_edits",
			sql:            "SELECT * FROM role_panel_edits WHERE channel_id = ?",
			args:           []any{channelID},
			allowedIndexes: []string{"idx_role_panel_edits_channel_id", "idx_role_panel_edits_channel_emoji_author"},
		},
		{
			name:           "2_role_panel_placeds_by_channel_message",
			table:          "role_panel_placeds",
			sql:            "SELECT * FROM role_panel_placeds WHERE channel_id = ? AND message_id = ? ORDER BY id LIMIT 1",
			args:           []any{channelID, messageID},
			allowedIndexes: []string{"idx_role_panel_placeds_channel_message"},
		},
		{
			name:           "3_currencies_inGuildRanking",
			table:          "currencies",
			sql:            "SELECT user_id, RANK() OVER (ORDER BY points DESC) AS `rank`, points FROM currencies WHERE guild_id = ? LIMIT 10 OFFSET 0",
			args:           []any{guildID},
			allowedIndexes: []string{"idx_currencies_guild_points"},
		},
		{
			name:           "4_currencies_GetCurrency_rank",
			table:          "currencies",
			sql:            "SELECT * FROM (SELECT user_id, RANK() OVER (ORDER BY points DESC) AS `rank`, points FROM currencies WHERE guild_id = ?) as u WHERE user_id = ?",
			args:           []any{guildID, userID},
			allowedIndexes: []string{"idx_currencies_guild_points"},
		},
		{
			name:           "5_currencies_SeasonStatusHandler_top10",
			table:          "currencies",
			sql:            "SELECT * FROM currencies WHERE guild_id = ? ORDER BY points DESC LIMIT 10",
			args:           []any{guildID},
			allowedIndexes: []string{"idx_currencies_guild_points"},
			forbidFilesort: true,
		},
		{
			name:           "6_currencies_SeasonRankingHandler_top20",
			table:          "currencies",
			sql:            "SELECT * FROM currencies WHERE guild_id = ? ORDER BY points DESC LIMIT 20",
			args:           []any{guildID},
			allowedIndexes: []string{"idx_currencies_guild_points"},
			forbidFilesort: true,
		},
		{
			name:           "7_members_rank_all",
			table:          "members",
			sql:            "SELECT * FROM members WHERE guild_id = ? ORDER BY xp DESC",
			args:           []any{guildID},
			allowedIndexes: []string{"idx_members_guild_xp"},
			forbidFilesort: true,
		},
		{
			name:           "8_members_leaderboard_page",
			table:          "members",
			sql:            "SELECT * FROM members WHERE guild_id = ? ORDER BY xp DESC LIMIT 25 OFFSET 0",
			args:           []any{guildID},
			allowedIndexes: []string{"idx_members_guild_xp"},
			forbidFilesort: true,
		},
		{
			name:           "9_members_transfer_pluck_ids",
			table:          "members",
			sql:            "SELECT id FROM members WHERE guild_id = ? ORDER BY xp DESC",
			args:           []any{guildID},
			allowedIndexes: []string{"idx_members_guild_xp"},
			forbidFilesort: true,
		},
		{
			name:           "10_message_reminds_due",
			table:          "message_reminds",
			sql:            "SELECT * FROM message_reminds WHERE time < ?",
			args:           []any{now},
			allowedIndexes: []string{"idx_message_reminds_time"},
		},
		{
			name:           "11_currency_tax_configs_due",
			table:          "currency_tax_configs",
			sql:            "SELECT * FROM currency_tax_configs WHERE enabled = ? AND next_tax_time <= ?",
			args:           []any{true, now},
			allowedIndexes: []string{"idx_currency_tax_configs_enabled_next"},
		},
		{
			name:           "12_currency_seasons_active_ending",
			table:          "currency_seasons",
			sql:            "SELECT * FROM currency_seasons WHERE is_active = ? AND end_time <= ?",
			args:           []any{true, now},
			allowedIndexes: []string{"idx_currency_seasons_active_end"},
		},
		{
			name:           "13_currency_seasons_expired_scheduled",
			table:          "currency_seasons",
			sql:            "SELECT * FROM currency_seasons WHERE is_active = ? AND has_awarded = ? AND end_time <= ?",
			args:           []any{false, false, now},
			allowedIndexes: []string{"idx_currency_seasons_pending_end"},
		},
		{
			name:           "14_currency_seasons_starting_scheduled",
			table:          "currency_seasons",
			sql:            "SELECT * FROM currency_seasons WHERE is_active = ? AND has_awarded = ? AND start_time <= ? AND end_time > ?",
			args:           []any{false, false, now, now},
			allowedIndexes: []string{"idx_currency_seasons_pending_start", "idx_currency_seasons_pending_end", "idx_currency_seasons_active_end"},
		},
		{
			name:           "15_currency_pending_taxes_due",
			table:          "currency_pending_taxes",
			sql:            "SELECT * FROM currency_pending_taxes WHERE collected = ? AND exempted = ? AND collect_time <= ?",
			args:           []any{false, false, now},
			allowedIndexes: []string{"idx_currency_pending_tax_due"},
		},
		{
			name:           "16_currency_pending_taxes_due_by_guild",
			table:          "currency_pending_taxes",
			sql:            "SELECT * FROM currency_pending_taxes WHERE collected = ? AND exempted = ? AND collect_time <= ? AND guild_id = ?",
			args:           []any{false, false, now, guildID},
			allowedIndexes: []string{"idx_currency_pending_tax_due", "idx_currency_pending_taxes_guild_id"},
		},
	}

	deref := func(s *string) string {
		if s == nil {
			return "<nil>"
		}
		return *s
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rows []mysqlExplainRow
			if err := db.Raw("EXPLAIN "+tc.sql, tc.args...).Scan(&rows).Error; err != nil {
				t.Fatalf("EXPLAIN failed: %v", err)
			}
			var matched bool
			for _, r := range rows {
				tbl := deref(r.Table)
				typ := deref(r.Type)
				key := deref(r.Key)
				extra := deref(r.Extra)
				t.Logf("table=%s type=%s key=%s extra=%s", tbl, typ, key, extra)
				if tbl != tc.table {
					continue
				}
				if typ != "ref" && typ != "range" {
					t.Errorf("expected MySQL access type ref or range on %s, got %q (key=%q extra=%q)", tc.table, typ, key, extra)
				}
				for _, idx := range tc.allowedIndexes {
					if key == idx {
						matched = true
					}
				}
				if tc.forbidFilesort && strings.Contains(extra, "Using filesort") {
					t.Errorf("unexpected Using filesort on %s: key=%q extra=%q", tc.table, key, extra)
				}
			}
			if !matched {
				t.Errorf("expected MySQL EXPLAIN on %s to use one of %v", tc.table, tc.allowedIndexes)
			}
		})
	}
}
