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
	"fmt"
	"strings"

	"github.com/disgoorg/snowflake/v2"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/database/models"
)

type schemaFKEdge struct {
	table     string
	column    string
	refTable  string
	refColumn string
	nullable  bool
}

const maxFKCleanupDepth = 6

// deleteGuildsWithDependentsTx removes dependent rows referencing the given guilds
// (including transitive grandchildren and legacy tables with ON DELETE NO ACTION/RESTRICT)
// inside tx before deleting the guild rows themselves. Nullable FK columns (such as
// word_suffixes.guild_id) are set to NULL instead of deleting the row.
func deleteGuildsWithDependentsTx(tx *gorm.DB, guildIDs []snowflake.ID) (int64, error) {
	if len(guildIDs) == 0 {
		return 0, nil
	}

	edges, err := discoverSchemaForeignKeys(tx)
	if err != nil {
		return 0, fmt.Errorf("discover foreign keys: %w", err)
	}

	childrenByParent := make(map[string][]schemaFKEdge)
	for _, e := range edges {
		key := strings.ToLower(e.refTable)
		childrenByParent[key] = append(childrenByParent[key], e)
	}

	keyVals := make([]any, len(guildIDs))
	for i, id := range guildIDs {
		keyVals[i] = id
	}

	if err := clearReferencingChildren(tx, "guilds", "id", keyVals, childrenByParent, 0, make(map[string]bool)); err != nil {
		return 0, err
	}

	var deletedTotal int64
	for start := 0; start < len(guildIDs); start += pruneDeleteBatch {
		end := min(start+pruneDeleteBatch, len(guildIDs))
		res := tx.Where("id IN ?", guildIDs[start:end]).Delete(&models.Guild{})
		if res.Error != nil {
			return 0, res.Error
		}
		deletedTotal += res.RowsAffected
	}
	return deletedTotal, nil
}

func clearReferencingChildren(
	tx *gorm.DB,
	parentTable string,
	parentCol string,
	parentVals []any,
	childrenByParent map[string][]schemaFKEdge,
	depth int,
	activePath map[string]bool,
) error {
	if len(parentVals) == 0 || depth >= maxFKCleanupDepth {
		return nil
	}

	edges := childrenByParent[strings.ToLower(parentTable)]
	for _, edge := range edges {
		if !strings.EqualFold(edge.refColumn, parentCol) {
			continue
		}
		if strings.EqualFold(edge.table, parentTable) {
			continue
		}
		edgeKey := strings.ToLower(edge.table) + "." + strings.ToLower(edge.column) + "->" + strings.ToLower(parentTable)
		if activePath[edgeKey] {
			continue
		}

		qTable, err := quoteSQLIdent(edge.table)
		if err != nil {
			return fmt.Errorf("unquotable child table %q: %w", edge.table, err)
		}
		qCol, err := quoteSQLIdent(edge.column)
		if err != nil {
			return fmt.Errorf("unquotable child column %q on %q: %w", edge.column, edge.table, err)
		}

		if edge.nullable {
			for start := 0; start < len(parentVals); start += pruneDeleteBatch {
				end := min(start+pruneDeleteBatch, len(parentVals))
				sql := fmt.Sprintf("UPDATE %s SET %s = NULL WHERE %s IN ?", qTable, qCol, qCol)
				if err := tx.Exec(sql, parentVals[start:end]).Error; err != nil {
					return fmt.Errorf("nullify %s.%s: %w", edge.table, edge.column, err)
				}
			}
			continue
		}

		// Before deleting from edge.table, recursively clear any grandchildren referencing edge.table.
		if grandEdges := childrenByParent[strings.ToLower(edge.table)]; len(grandEdges) > 0 {
			activePath[edgeKey] = true
			seenRefCols := make(map[string]bool)
			for _, ge := range grandEdges {
				refColKey := strings.ToLower(ge.refColumn)
				if seenRefCols[refColKey] {
					continue
				}
				seenRefCols[refColKey] = true

				qRefCol, err := quoteSQLIdent(ge.refColumn)
				if err != nil {
					delete(activePath, edgeKey)
					return fmt.Errorf("unquotable ref column %q on %q: %w", ge.refColumn, edge.table, err)
				}

				var childKeys []any
				for start := 0; start < len(parentVals); start += pruneDeleteBatch {
					end := min(start+pruneDeleteBatch, len(parentVals))
					var batchKeys []any
					query := fmt.Sprintf("SELECT DISTINCT %s FROM %s WHERE %s IN ?", qRefCol, qTable, qCol)
					if err := tx.Raw(query, parentVals[start:end]).Scan(&batchKeys).Error; err != nil {
						delete(activePath, edgeKey)
						return fmt.Errorf("select child keys %s.%s: %w", edge.table, ge.refColumn, err)
					}
					childKeys = append(childKeys, batchKeys...)
				}
				if len(childKeys) > 0 {
					if err := clearReferencingChildren(tx, edge.table, ge.refColumn, childKeys, childrenByParent, depth+1, activePath); err != nil {
						delete(activePath, edgeKey)
						return err
					}
				}
			}
			delete(activePath, edgeKey)
		}

		for start := 0; start < len(parentVals); start += pruneDeleteBatch {
			end := min(start+pruneDeleteBatch, len(parentVals))
			sql := fmt.Sprintf("DELETE FROM %s WHERE %s IN ?", qTable, qCol)
			if err := tx.Exec(sql, parentVals[start:end]).Error; err != nil {
				return fmt.Errorf("delete dependents from %s.%s: %w", edge.table, edge.column, err)
			}
		}
	}

	return nil
}

func discoverSchemaForeignKeys(gdb *gorm.DB) ([]schemaFKEdge, error) {
	switch gdb.Name() {
	case "mysql":
		type mysqlFKRow struct {
			TableName  string `gorm:"column:TABLE_NAME"`
			ColumnName string `gorm:"column:COLUMN_NAME"`
			RefTable   string `gorm:"column:REFERENCED_TABLE_NAME"`
			RefColumn  string `gorm:"column:REFERENCED_COLUMN_NAME"`
			IsNullable string `gorm:"column:IS_NULLABLE"`
		}
		var rows []mysqlFKRow
		err := gdb.Raw(`
			SELECT
				kcu.TABLE_NAME,
				kcu.COLUMN_NAME,
				kcu.REFERENCED_TABLE_NAME,
				kcu.REFERENCED_COLUMN_NAME,
				c.IS_NULLABLE
			FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE kcu
			JOIN INFORMATION_SCHEMA.COLUMNS c
			  ON c.TABLE_SCHEMA = kcu.TABLE_SCHEMA
			 AND c.TABLE_NAME = kcu.TABLE_NAME
			 AND c.COLUMN_NAME = kcu.COLUMN_NAME
			WHERE kcu.TABLE_SCHEMA = DATABASE()
			  AND kcu.REFERENCED_TABLE_NAME IS NOT NULL
			  AND kcu.REFERENCED_COLUMN_NAME IS NOT NULL
		`).Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		out := make([]schemaFKEdge, 0, len(rows))
		seen := make(map[string]bool, len(rows))
		for _, r := range rows {
			k := strings.ToLower(r.TableName + "|" + r.ColumnName + "|" + r.RefTable + "|" + r.RefColumn)
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, schemaFKEdge{
				table:     r.TableName,
				column:    r.ColumnName,
				refTable:  r.RefTable,
				refColumn: r.RefColumn,
				nullable:  strings.EqualFold(strings.TrimSpace(r.IsNullable), "YES"),
			})
		}
		return out, nil

	case "sqlite":
		var tables []string
		if err := gdb.Raw(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`).Scan(&tables).Error; err != nil {
			return nil, err
		}
		type sqliteColRow struct {
			Name    string `gorm:"column:name"`
			NotNull int    `gorm:"column:notnull"`
		}
		type sqliteFKRow struct {
			Table string `gorm:"column:table"`
			From  string `gorm:"column:from"`
			To    string `gorm:"column:to"`
		}
		var out []schemaFKEdge
		seen := make(map[string]bool)
		for _, tbl := range tables {
			qTbl, err := quoteSQLIdent(tbl)
			if err != nil {
				return nil, fmt.Errorf("unquotable table %q in sqlite_master: %w", tbl, err)
			}
			var cols []sqliteColRow
			if err := gdb.Raw("PRAGMA table_info(" + qTbl + ")").Scan(&cols).Error; err != nil {
				return nil, err
			}
			nullableByCol := make(map[string]bool, len(cols))
			for _, c := range cols {
				nullableByCol[strings.ToLower(c.Name)] = c.NotNull == 0
			}
			var fks []sqliteFKRow
			if err := gdb.Raw("PRAGMA foreign_key_list(" + qTbl + ")").Scan(&fks).Error; err != nil {
				return nil, err
			}
			for _, fk := range fks {
				refCol := fk.To
				if refCol == "" {
					refCol = "id"
				}
				k := strings.ToLower(tbl + "|" + fk.From + "|" + fk.Table + "|" + refCol)
				if seen[k] {
					continue
				}
				seen[k] = true
				out = append(out, schemaFKEdge{
					table:     tbl,
					column:    fk.From,
					refTable:  fk.Table,
					refColumn: refCol,
					nullable:  nullableByCol[strings.ToLower(fk.From)],
				})
			}
		}
		return out, nil
	}

	return nil, nil
}
