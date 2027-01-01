package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/database/models"
)

type sqliteMetadataCounter struct {
	sqliteMaster atomic.Int64
	pragma       atomic.Int64
}

func (c *sqliteMetadataCounter) reset() {
	c.sqliteMaster.Store(0)
	c.pragma.Store(0)
}

func (c *sqliteMetadataCounter) total() int64 {
	return c.sqliteMaster.Load() + c.pragma.Load()
}

func (c *sqliteMetadataCounter) record(sqlStr string) {
	upper := strings.ToUpper(sqlStr)
	if strings.Contains(upper, "SQLITE_MASTER") {
		c.sqliteMaster.Add(1)
	}
	if strings.Contains(upper, "PRAGMA") {
		c.pragma.Add(1)
	}
}

func attachSQLiteMetadataCounter(t *testing.T, db *gorm.DB) *sqliteMetadataCounter {
	t.Helper()
	counter := &sqliteMetadataCounter{}
	const cbName = "test_count_sqlite_metadata"
	record := func(tx *gorm.DB) {
		if tx != nil && tx.Statement != nil {
			counter.record(tx.Statement.SQL.String())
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
	return counter
}

func openTestSQLiteDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
		t.Fatalf("enable foreign_keys: %v", err)
	}
	t.Cleanup(func() {
		ResetSchemaFKCache(db)
		if sqlDB, err := db.DB(); err == nil && sqlDB != nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func TestCurrencyAndFXCascadeConstraints(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}

	cases := []struct {
		name  string
		model any
		rels  []string
	}{
		{name: "Currency", model: &models.Currency{}, rels: []string{"User", "Guild"}},
		{name: "CurrencyConfig", model: &models.CurrencyConfig{}, rels: []string{"Guild"}},
		{name: "FXPosition", model: &models.FXPosition{}, rels: []string{"User", "Guild"}},
		{name: "FXOrder", model: &models.FXOrder{}, rels: []string{"User", "Guild"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmt := &gorm.Statement{DB: db}
			if err := stmt.Parse(tc.model); err != nil {
				t.Fatalf("parse schema for %s: %v", tc.name, err)
			}
			for _, relName := range tc.rels {
				rel, ok := stmt.Schema.Relationships.Relations[relName]
				if !ok {
					t.Fatalf("%s missing relationship %q", tc.name, relName)
				}
				constraint := rel.ParseConstraint()
				if constraint == nil {
					t.Fatalf("%s.%s has nil foreign key constraint", tc.name, relName)
				}
				if constraint.OnDelete != "CASCADE" {
					t.Errorf("%s.%s OnDelete = %q, want %q", tc.name, relName, constraint.OnDelete, "CASCADE")
				}
			}
		})
	}
}

func TestQuoteSQLIdent(t *testing.T) {
	if got, err := QuoteSQLIdent("guilds"); err != nil || got != "`guilds`" {
		t.Fatalf("QuoteSQLIdent(guilds) = (%q, %v), want (`guilds`, nil)", got, err)
	}
	if got, err := QuoteSQLIdent("a`b"); err != nil || got != "`a``b`" {
		t.Fatalf("QuoteSQLIdent(a`b) = (%q, %v), want (`a``b`, nil)", got, err)
	}
	if _, err := QuoteSQLIdent(""); err == nil {
		t.Fatal("expected error for empty identifier")
	}
	if _, err := QuoteSQLIdent("bad\x00ident"); err == nil {
		t.Fatal("expected error for identifier containing NUL byte")
	}
}

func TestDeleteGuildsWithDependentsTx_CachesFKGraph44Tables(t *testing.T) {
	db := openTestSQLiteDB(t)

	// Build a 44-table SQLite schema matching NewDB's 44 migrated tables (25 core + 19 BBS).
	ddls := []string{
		`CREATE TABLE guilds (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
		`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
		`CREATE TABLE guild_children (id INTEGER PRIMARY KEY, guild_id INTEGER NOT NULL, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)`,
		`CREATE TABLE word_suffixes (id TEXT PRIMARY KEY, suffix TEXT NOT NULL, guild_id INTEGER NULL, owner_id INTEGER NOT NULL, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION, FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE NO ACTION)`,
	}
	for i := len(ddls) + 1; i <= 44; i++ {
		ddls = append(ddls, fmt.Sprintf(`CREATE TABLE extra_table_%02d (id INTEGER PRIMARY KEY, guild_id INTEGER, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)`, i))
	}
	for _, ddl := range ddls {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatalf("exec ddl %q: %v", ddl, err)
		}
	}

	// Verify there are exactly 44 user tables.
	var tableCount int64
	if err := db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`).Scan(&tableCount).Error; err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if tableCount != 44 {
		t.Fatalf("expected 44 tables, got %d", tableCount)
	}

	for _, stmt := range []string{
		`INSERT INTO users (id, name) VALUES (1, 'Alice')`,
		`INSERT INTO guilds (id, name) VALUES (101, 'G1'), (102, 'G2'), (103, 'G3')`,
		`INSERT INTO guild_children (id, guild_id) VALUES (1, 101), (2, 102), (3, 103)`,
		`INSERT INTO word_suffixes (id, suffix, guild_id, owner_id) VALUES ('ws1', 'a', 101, 1), ('ws2', 'b', 102, 1), ('ws3', 'c', 103, 1)`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}

	counter := attachSQLiteMetadataCounter(t, db)

	// Cold call: discovers 44 tables (1 sqlite_master + 44 PRAGMA table_info + 44 PRAGMA foreign_key_list = 89).
	var deleted int64
	if err := db.Transaction(func(tx *gorm.DB) error {
		var txErr error
		deleted, txErr = DeleteGuildsWithDependentsTx(tx, []snowflake.ID{101})
		return txErr
	}); err != nil {
		t.Fatalf("cold DeleteGuildsWithDependentsTx(101) failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 deleted on cold call, got %d", deleted)
	}
	coldMaster := counter.sqliteMaster.Load()
	coldPragma := counter.pragma.Load()
	coldTotal := counter.total()
	t.Logf("44-table SQLite metadata queries: cold=%d (sqlite_master=%d, PRAGMA=%d)", coldTotal, coldMaster, coldPragma)
	if coldMaster != 1 || coldPragma != 88 {
		t.Fatalf("expected cold metadata queries sqlite_master=1 pragma=88, got sqlite_master=%d pragma=%d", coldMaster, coldPragma)
	}

	// Warm call: zero sqlite_master and zero PRAGMA queries.
	counter.reset()
	if err := db.Transaction(func(tx *gorm.DB) error {
		var txErr error
		deleted, txErr = DeleteGuildsWithDependentsTx(tx, []snowflake.ID{102})
		return txErr
	}); err != nil {
		t.Fatalf("warm DeleteGuildsWithDependentsTx(102) failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 deleted on warm call, got %d", deleted)
	}
	t.Logf("44-table SQLite metadata queries: warm=%d (sqlite_master=%d, PRAGMA=%d)", counter.total(), counter.sqliteMaster.Load(), counter.pragma.Load())
	if counter.sqliteMaster.Load() != 0 || counter.pragma.Load() != 0 {
		t.Fatalf("expected 0 metadata queries on warm call, got sqlite_master=%d pragma=%d", counter.sqliteMaster.Load(), counter.pragma.Load())
	}

	// Verify deletion and nullable FK nullification behavior remained intact on warm call.
	var childCount int64
	if err := db.Raw(`SELECT COUNT(*) FROM guild_children`).Scan(&childCount).Error; err != nil || childCount != 1 {
		t.Fatalf("expected 1 remaining guild_children row (guild 103), got %d (err=%v)", childCount, err)
	}
	var nullifiedCount int64
	if err := db.Raw(`SELECT COUNT(*) FROM word_suffixes WHERE guild_id IS NULL`).Scan(&nullifiedCount).Error; err != nil || nullifiedCount != 2 {
		t.Fatalf("expected 2 nullified word_suffixes rows (guilds 101 & 102), got %d (err=%v)", nullifiedCount, err)
	}
}

func TestDeleteGuildsWithDependentsTx_CacheIsolationAndReset(t *testing.T) {
	db1 := openTestSQLiteDB(t)
	db2 := openTestSQLiteDB(t)

	for _, db := range []*gorm.DB{db1, db2} {
		for _, ddl := range []string{
			`CREATE TABLE guilds (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
			`CREATE TABLE child_a (id INTEGER PRIMARY KEY, guild_id INTEGER NOT NULL, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)`,
		} {
			if err := db.Exec(ddl).Error; err != nil {
				t.Fatalf("exec ddl: %v", err)
			}
		}
		for _, stmt := range []string{
			`INSERT INTO guilds (id, name) VALUES (1, 'G1'), (2, 'G2'), (3, 'G3')`,
			`INSERT INTO child_a (id, guild_id) VALUES (1, 1), (2, 2), (3, 3)`,
		} {
			if err := db.Exec(stmt).Error; err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
	}

	c1 := attachSQLiteMetadataCounter(t, db1)
	c2 := attachSQLiteMetadataCounter(t, db2)

	// Warm db1 cache.
	if err := db1.Transaction(func(tx *gorm.DB) error {
		_, err := DeleteGuildsWithDependentsTx(tx, []snowflake.ID{1})
		return err
	}); err != nil {
		t.Fatalf("db1 delete 1: %v", err)
	}
	if c1.total() == 0 {
		t.Fatal("expected db1 cold call to run metadata queries")
	}

	// db2 must still perform its own cold discovery (cache isolation per *sql.DB).
	if err := db2.Transaction(func(tx *gorm.DB) error {
		_, err := DeleteGuildsWithDependentsTx(tx, []snowflake.ID{1})
		return err
	}); err != nil {
		t.Fatalf("db2 delete 1: %v", err)
	}
	if c2.total() == 0 {
		t.Fatal("expected db2 cold call to run metadata queries (isolated from db1)")
	}

	// Add a new FK child table to db1 and reset only db1's cache.
	if err := db1.Exec(`CREATE TABLE child_b (id INTEGER PRIMARY KEY, guild_id INTEGER NOT NULL, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)`).Error; err != nil {
		t.Fatalf("create child_b on db1: %v", err)
	}
	if err := db1.Exec(`INSERT INTO child_b (id, guild_id) VALUES (1, 2)`).Error; err != nil {
		t.Fatalf("seed child_b: %v", err)
	}

	c1.reset()
	c2.reset()
	ResetSchemaFKCache(db1)

	// db1 should re-discover schema, pick up child_b, and delete guild 2 cleanly.
	if err := db1.Transaction(func(tx *gorm.DB) error {
		_, err := DeleteGuildsWithDependentsTx(tx, []snowflake.ID{2})
		return err
	}); err != nil {
		t.Fatalf("db1 delete 2 after reset: %v", err)
	}
	if c1.total() == 0 {
		t.Fatal("expected db1 to re-discover metadata after ResetSchemaFKCache(db1)")
	}
	var childBCount int64
	if err := db1.Raw(`SELECT COUNT(*) FROM child_b`).Scan(&childBCount).Error; err != nil || childBCount != 0 {
		t.Fatalf("expected child_b row deleted after reset, got %d (err=%v)", childBCount, err)
	}

	// db2's cache must remain warm when only db1 was reset.
	if err := db2.Transaction(func(tx *gorm.DB) error {
		_, err := DeleteGuildsWithDependentsTx(tx, []snowflake.ID{2})
		return err
	}); err != nil {
		t.Fatalf("db2 delete 2: %v", err)
	}
	if c2.total() != 0 {
		t.Fatalf("expected db2 cache to remain warm after ResetSchemaFKCache(db1), got %d metadata queries", c2.total())
	}

	// ResetSchemaFKCache(nil) clears all entries including db2.
	ResetSchemaFKCache(nil)
	c2.reset()
	if err := db2.Transaction(func(tx *gorm.DB) error {
		_, err := DeleteGuildsWithDependentsTx(tx, []snowflake.ID{3})
		return err
	}); err != nil {
		t.Fatalf("db2 delete 3 after global reset: %v", err)
	}
	if c2.total() == 0 {
		t.Fatal("expected db2 to re-discover metadata after ResetSchemaFKCache(nil)")
	}
}

// customConnPoolWrapper wraps a gorm.ConnPool without implementing GetDBConnector
// so tx.DB() returns gorm.ErrInvalidDB, exercising the uncached fallback path.
type customConnPoolWrapper struct {
	inner gorm.ConnPool
}

func (w customConnPoolWrapper) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return w.inner.PrepareContext(ctx, query)
}

func (w customConnPoolWrapper) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return w.inner.ExecContext(ctx, query, args...)
}

func (w customConnPoolWrapper) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return w.inner.QueryContext(ctx, query, args...)
}

func (w customConnPoolWrapper) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return w.inner.QueryRowContext(ctx, query, args...)
}

func TestDeleteGuildsWithDependentsTx_FallbackAndErrorNotCached(t *testing.T) {
	t.Run("custom_connpool_falls_back_to_uncached", func(t *testing.T) {
		baseDB := openTestSQLiteDB(t)
		for _, ddl := range []string{
			`CREATE TABLE guilds (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
			`CREATE TABLE word_suffixes (id TEXT PRIMARY KEY, suffix TEXT NOT NULL, guild_id INTEGER NULL)`,
			`CREATE TABLE child_t (id INTEGER PRIMARY KEY, guild_id INTEGER NOT NULL, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)`,
		} {
			if err := baseDB.Exec(ddl).Error; err != nil {
				t.Fatalf("exec ddl: %v", err)
			}
		}
		for _, stmt := range []string{
			`INSERT INTO guilds (id, name) VALUES (1, 'G1'), (2, 'G2')`,
			`INSERT INTO child_t (id, guild_id) VALUES (1, 1), (2, 2)`,
		} {
			if err := baseDB.Exec(stmt).Error; err != nil {
				t.Fatalf("seed: %v", err)
			}
		}

		sqlDB, err := baseDB.DB()
		if err != nil {
			t.Fatalf("baseDB.DB(): %v", err)
		}
		wrappedDB, err := gorm.Open(sqlite.Dialector{Conn: customConnPoolWrapper{inner: sqlDB}}, &gorm.Config{
			Logger: logger.Default.LogMode(logger.Silent),
		})
		if err != nil {
			t.Fatalf("open wrapped gorm DB: %v", err)
		}
		if _, err := wrappedDB.DB(); err == nil {
			t.Fatal("expected wrappedDB.DB() to return error for custom ConnPool")
		}

		counter := attachSQLiteMetadataCounter(t, wrappedDB)

		if !HasWordSuffixTable(wrappedDB) {
			t.Fatal("expected HasWordSuffixTable to return true on custom ConnPool")
		}
		if counter.sqliteMaster.Load() == 0 {
			t.Fatal("expected uncached HasWordSuffixTable to query sqlite_master")
		}

		counter.reset()
		deleted, err := DeleteGuildsWithDependentsTx(wrappedDB, []snowflake.ID{1})
		if err != nil || deleted != 1 {
			t.Fatalf("DeleteGuildsWithDependentsTx(1) = (%d, %v), want (1, nil)", deleted, err)
		}
		firstMeta := counter.total()
		if firstMeta == 0 {
			t.Fatal("expected uncached discovery on custom ConnPool")
		}

		counter.reset()
		deleted, err = DeleteGuildsWithDependentsTx(wrappedDB, []snowflake.ID{2})
		if err != nil || deleted != 1 {
			t.Fatalf("DeleteGuildsWithDependentsTx(2) = (%d, %v), want (1, nil)", deleted, err)
		}
		if counter.total() != firstMeta {
			t.Fatalf("expected second call on custom ConnPool to fall back uncached (%d queries), got %d", firstMeta, counter.total())
		}
	})

	t.Run("discovery_error_is_not_cached", func(t *testing.T) {
		db := openTestSQLiteDB(t)
		// Create a table with an omitted FK target column referencing a non-existent parent table
		// so discoverSchemaForeignKeys returns an error.
		if err := db.Exec(`CREATE TABLE guilds (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`).Error; err != nil {
			t.Fatalf("create guilds: %v", err)
		}
		if err := db.Exec(`CREATE TABLE broken_fk (id INTEGER PRIMARY KEY, ref_id INTEGER NOT NULL REFERENCES missing_parent)`).Error; err != nil {
			t.Fatalf("create broken_fk: %v", err)
		}
		if err := db.Exec(`INSERT INTO guilds (id, name) VALUES (1, 'G1')`).Error; err != nil {
			t.Fatalf("seed guild: %v", err)
		}

		if _, err := getOrDiscoverSchemaFKGraph(db); err == nil {
			t.Fatal("expected discovery error for broken_fk referencing missing_parent")
		}

		// Fix the schema without calling ResetSchemaFKCache; retry must succeed because the error was not cached.
		if err := db.Exec(`DROP TABLE broken_fk`).Error; err != nil {
			t.Fatalf("drop broken_fk: %v", err)
		}
		if _, err := getOrDiscoverSchemaFKGraph(db); err != nil {
			t.Fatalf("expected retry after fixing schema to succeed (errors must not be cached), got: %v", err)
		}
	})
}

func TestHasWordSuffixTable_CachedIsolatedAndReset(t *testing.T) {
	if HasWordSuffixTable(nil) {
		t.Fatal("expected HasWordSuffixTable(nil) to return false")
	}

	dbWith := openTestSQLiteDB(t)
	dbWithout := openTestSQLiteDB(t)

	if err := dbWith.Exec(`CREATE TABLE word_suffixes (id TEXT PRIMARY KEY)`).Error; err != nil {
		t.Fatalf("create word_suffixes: %v", err)
	}

	cWith := attachSQLiteMetadataCounter(t, dbWith)
	cWithout := attachSQLiteMetadataCounter(t, dbWithout)

	if !HasWordSuffixTable(dbWith) {
		t.Fatal("expected HasWordSuffixTable(dbWith) = true")
	}
	if cWith.sqliteMaster.Load() != 1 {
		t.Fatalf("expected 1 sqlite_master query on cold dbWith, got %d", cWith.sqliteMaster.Load())
	}

	if HasWordSuffixTable(dbWithout) {
		t.Fatal("expected HasWordSuffixTable(dbWithout) = false")
	}
	if cWithout.sqliteMaster.Load() != 1 {
		t.Fatalf("expected 1 sqlite_master query on cold dbWithout, got %d", cWithout.sqliteMaster.Load())
	}

	// Warm calls must issue 0 metadata queries and remain concurrency-safe.
	cWith.reset()
	cWithout.reset()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if !HasWordSuffixTable(dbWith) {
				t.Errorf("expected cached HasWordSuffixTable(dbWith) = true")
			}
		}()
		go func() {
			defer wg.Done()
			if HasWordSuffixTable(dbWithout) {
				t.Errorf("expected cached HasWordSuffixTable(dbWithout) = false")
			}
		}()
	}
	wg.Wait()
	if cWith.total() != 0 || cWithout.total() != 0 {
		t.Fatalf("expected 0 metadata queries on warm HasWordSuffixTable calls, got dbWith=%d dbWithout=%d", cWith.total(), cWithout.total())
	}

	// Create word_suffixes on dbWithout and reset only dbWithout.
	if err := dbWithout.Exec(`CREATE TABLE word_suffixes (id TEXT PRIMARY KEY)`).Error; err != nil {
		t.Fatalf("create word_suffixes on dbWithout: %v", err)
	}
	ResetSchemaFKCache(dbWithout)
	if !HasWordSuffixTable(dbWithout) {
		t.Fatal("expected HasWordSuffixTable(dbWithout) = true after table creation and ResetSchemaFKCache")
	}
	if cWithout.sqliteMaster.Load() != 1 {
		t.Fatalf("expected 1 sqlite_master query after reset, got %d", cWithout.sqliteMaster.Load())
	}
}
