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

package admin

import (
	"database/sql"
	"testing"

	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestDeleteGuildsWithDependentsTx_EdgeCases(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gdb.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
		t.Fatalf("enable foreign_keys: %v", err)
	}

	ddls := []string{
		`CREATE TABLE guilds (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
		// 1. Composite FK parent + grandchild
		`CREATE TABLE comp_parent (guild_id INTEGER NOT NULL, seq INTEGER NOT NULL, PRIMARY KEY (guild_id, seq), FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION)`,
		`CREATE TABLE comp_grand (id INTEGER PRIMARY KEY, guild_id INTEGER NOT NULL, seq INTEGER NOT NULL, FOREIGN KEY (guild_id, seq) REFERENCES comp_parent(guild_id, seq) ON DELETE NO ACTION)`,
		// 2. Self-referencing nullable parent_id
		`CREATE TABLE self_ref (id INTEGER PRIMARY KEY, guild_id INTEGER NOT NULL, parent_id INTEGER NULL, FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE NO ACTION, FOREIGN KEY (parent_id) REFERENCES self_ref(id) ON DELETE NO ACTION)`,
		// 3. SQLite INTEGER PRIMARY KEY referencing guilds(id) (cannot be set NULL)
		`CREATE TABLE pk_guild_child (guild_id INTEGER PRIMARY KEY REFERENCES guilds(id) ON DELETE NO ACTION, note TEXT)`,
		// 4. Omitted FK target column referencing non-"id" PK
		`CREATE TABLE custom_pk_child (child_key INTEGER PRIMARY KEY, guild_id INTEGER NOT NULL REFERENCES guilds(id) ON DELETE NO ACTION)`,
		`CREATE TABLE custom_pk_grand (id INTEGER PRIMARY KEY, ref_key INTEGER NOT NULL REFERENCES custom_pk_child ON DELETE NO ACTION)`,
		// 5. SQLite NOCASE parent collation with BINARY child column
		`CREATE TABLE nocase_parent (id INTEGER PRIMARY KEY, guild_id INTEGER NOT NULL REFERENCES guilds(id) ON DELETE NO ACTION, code TEXT COLLATE NOCASE UNIQUE NOT NULL)`,
		`CREATE TABLE nocase_grand (id INTEGER PRIMARY KEY, parent_code TEXT NOT NULL REFERENCES nocase_parent(code) ON DELETE NO ACTION)`,
	}
	for _, ddl := range ddls {
		if err := gdb.Exec(ddl).Error; err != nil {
			t.Fatalf("exec ddl %q: %v", ddl, err)
		}
	}

	// Seed guilds 10 (to delete) and 20 (to keep)
	for _, stmt := range []string{
		`INSERT INTO guilds (id, name) VALUES (10, 'DeleteMe'), (20, 'KeepMe')`,
		`INSERT INTO comp_parent (guild_id, seq) VALUES (10, 1), (10, 2), (20, 1)`,
		`INSERT INTO comp_grand (id, guild_id, seq) VALUES (1, 10, 1), (2, 20, 1)`,
		`INSERT INTO self_ref (id, guild_id, parent_id) VALUES (100, 10, NULL), (200, 20, 100)`,
		`INSERT INTO pk_guild_child (guild_id, note) VALUES (10, 'a'), (20, 'b')`,
		`INSERT INTO custom_pk_child (child_key, guild_id) VALUES (501, 10), (502, 20)`,
		`INSERT INTO custom_pk_grand (id, ref_key) VALUES (1, 501), (2, 502)`,
		`INSERT INTO nocase_parent (id, guild_id, code) VALUES (1, 10, 'ABC'), (2, 20, 'XYZ')`,
		`INSERT INTO nocase_grand (id, parent_code) VALUES (1, 'abc'), (2, 'xyz')`,
	} {
		if err := gdb.Exec(stmt).Error; err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}

	// Non-existent guild ID returns (0, nil) and leaves everything untouched.
	var deleted int64
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		var txErr error
		deleted, txErr = deleteGuildsWithDependentsTx(tx, []snowflake.ID{999})
		return txErr
	}); err != nil {
		t.Fatalf("delete non-existent guild failed: %v", err)
	}
	if deleted != 0 {
		t.Fatalf("expected 0 deleted for non-existent guild, got %d", deleted)
	}

	// Delete guild 10 with all 5 edge-case FK structures active under PRAGMA foreign_keys = ON.
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		var txErr error
		deleted, txErr = deleteGuildsWithDependentsTx(tx, []snowflake.ID{10})
		return txErr
	}); err != nil {
		t.Fatalf("deleteGuildsWithDependentsTx(10) failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 guild deleted, got %d", deleted)
	}

	// Verify composite FK did NOT delete comp_grand row (20, 1).
	var compGrandCount int64
	if err := gdb.Raw(`SELECT COUNT(*) FROM comp_grand WHERE guild_id = 20 AND seq = 1`).Scan(&compGrandCount).Error; err != nil || compGrandCount != 1 {
		t.Fatalf("expected comp_grand (20,1) preserved, count=%d err=%v", compGrandCount, err)
	}

	// Verify self-referencing row 200 still exists and has parent_id = NULL.
	var selfParent sql.NullInt64
	if err := gdb.Raw(`SELECT parent_id FROM self_ref WHERE id = 200`).Row().Scan(&selfParent); err != nil {
		t.Fatalf("expected self_ref row 200 preserved: %v", err)
	}
	if selfParent.Valid {
		t.Fatalf("expected self_ref row 200 parent_id to be NULL, got %d", selfParent.Int64)
	}

	// Verify custom_pk_grand row 2 (guild 20) still exists.
	var customGrandCount int64
	if err := gdb.Raw(`SELECT COUNT(*) FROM custom_pk_grand WHERE id = 2`).Scan(&customGrandCount).Error; err != nil || customGrandCount != 1 {
		t.Fatalf("expected custom_pk_grand id=2 preserved, count=%d err=%v", customGrandCount, err)
	}

	// Verify nocase_grand row 1 ('abc') was deleted and row 2 ('xyz') preserved.
	var nocaseCount int64
	if err := gdb.Raw(`SELECT COUNT(*) FROM nocase_grand`).Scan(&nocaseCount).Error; err != nil || nocaseCount != 1 {
		t.Fatalf("expected 1 nocase_grand row remaining, count=%d err=%v", nocaseCount, err)
	}
}
