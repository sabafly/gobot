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

package database

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/disgoorg/snowflake/v2"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/database/models"
)

// QuoteSQLIdent safely backtick-quotes a SQL identifier for MySQL and SQLite,
// rejecting empty identifiers or identifiers containing NUL bytes.
func QuoteSQLIdent(s string) (string, error) {
	if s == "" || strings.ContainsRune(s, rune(0)) {
		return "", fmt.Errorf("invalid SQL identifier %q", s)
	}
	return "`" + strings.ReplaceAll(s, "`", "``") + "`", nil
}

// schemaFKConstraint represents a single (possibly composite) foreign key constraint.
type schemaFKConstraint struct {
	id           string
	table        string
	refTable     string
	columns      []string
	refColumns   []string
	nullableCols []bool
}

const (
	maxFKCleanupDepth  = 64
	fkCleanupBatchSize = 500
)

type cachedFKGraph struct {
	caseSensitiveTables bool
	childrenByParent    map[string][]schemaFKConstraint
}

var (
	// schemaFKGraphCache maps *sql.DB -> *cachedFKGraph (read-only after creation).
	schemaFKGraphCache sync.Map
	// wordSuffixTableCache maps *sql.DB -> bool (whether word_suffixes table exists).
	wordSuffixTableCache sync.Map
)

func buildCachedFKGraph(edges []schemaFKConstraint, caseSensitive bool) *cachedFKGraph {
	g := &cachedFKGraph{
		caseSensitiveTables: caseSensitive,
		childrenByParent:    make(map[string][]schemaFKConstraint),
	}
	for _, e := range edges {
		key := e.refTable
		if !caseSensitive {
			key = strings.ToLower(key)
		}
		g.childrenByParent[key] = append(g.childrenByParent[key], e)
	}
	return g
}

func getOrDiscoverSchemaFKGraph(tx *gorm.DB) (*cachedFKGraph, error) {
	sqlDB, dbErr := tx.DB()
	if dbErr == nil && sqlDB != nil {
		if cached, ok := schemaFKGraphCache.Load(sqlDB); ok {
			return cached.(*cachedFKGraph), nil
		}
	}

	edges, caseSensitive, err := discoverSchemaForeignKeys(tx)
	if err != nil {
		return nil, err
	}

	graph := buildCachedFKGraph(edges, caseSensitive)
	if dbErr == nil && sqlDB != nil {
		schemaFKGraphCache.Store(sqlDB, graph)
	}
	return graph, nil
}

// HasWordSuffixTable reports whether the word_suffixes table exists for tx's
// underlying *sql.DB handle, caching the result per *sql.DB to avoid repeated
// metadata queries on every guild leave. Falls back to an uncached check if
// tx.DB() cannot resolve an underlying *sql.DB.
func HasWordSuffixTable(tx *gorm.DB) bool {
	if tx == nil {
		return false
	}
	sqlDB, dbErr := tx.DB()
	if dbErr == nil && sqlDB != nil {
		if cached, ok := wordSuffixTableCache.Load(sqlDB); ok {
			return cached.(bool)
		}
	}

	exists := tx.Migrator().HasTable(&models.WordSuffix{})
	if dbErr == nil && sqlDB != nil {
		wordSuffixTableCache.Store(sqlDB, exists)
	}
	return exists
}

// ResetSchemaFKCache clears cached foreign-key graph and word_suffixes table
// metadata for db's underlying *sql.DB handle, or clears all cached entries
// when db is nil.
func ResetSchemaFKCache(db *gorm.DB) {
	if db == nil {
		schemaFKGraphCache.Clear()
		wordSuffixTableCache.Clear()
		return
	}
	if sqlDB, err := db.DB(); err == nil && sqlDB != nil {
		schemaFKGraphCache.Delete(sqlDB)
		wordSuffixTableCache.Delete(sqlDB)
	}
}

type fkCleanupContext struct {
	caseSensitiveTables bool
	childrenByParent    map[string][]schemaFKConstraint
	// visitedRows tracks (normTable + "|" + cols + "|" + formatted tuple) to break cycles
	// and handle non-nullable self-referencing FKs row-by-row instead of skipping by table name.
	visitedRows map[string]bool
}

func (c *fkCleanupContext) normTable(name string) string {
	if c.caseSensitiveTables {
		return name
	}
	return strings.ToLower(name)
}

func (c *fkCleanupContext) sameTable(a, b string) bool {
	return c.normTable(a) == c.normTable(b)
}

// DeleteGuildsWithDependentsTx verifies which of guildIDs exist in guilds, then removes
// dependent rows referencing those guilds (including transitive grandchildren, composite FKs,
// self-referencing FKs, and legacy tables with ON DELETE NO ACTION/RESTRICT) inside tx
// before deleting the guild rows themselves. Nullable FK columns (such as word_suffixes.guild_id)
// are set to NULL instead of deleting the row.
func DeleteGuildsWithDependentsTx(tx *gorm.DB, guildIDs []snowflake.ID) (int64, error) {
	if len(guildIDs) == 0 {
		return 0, nil
	}

	// Only operate on guild IDs that actually exist so non-existent IDs never mutate child rows.
	var existingIDs []snowflake.ID
	for start := 0; start < len(guildIDs); start += fkCleanupBatchSize {
		end := min(start+fkCleanupBatchSize, len(guildIDs))
		var batch []snowflake.ID
		if err := tx.Model(&models.Guild{}).Where("id IN ?", guildIDs[start:end]).Pluck("id", &batch).Error; err != nil {
			return 0, fmt.Errorf("check existing guilds: %w", err)
		}
		existingIDs = append(existingIDs, batch...)
	}
	if len(existingIDs) == 0 {
		return 0, nil
	}

	graph, err := getOrDiscoverSchemaFKGraph(tx)
	if err != nil {
		return 0, fmt.Errorf("discover foreign keys: %w", err)
	}

	fc := &fkCleanupContext{
		caseSensitiveTables: graph.caseSensitiveTables,
		childrenByParent:    graph.childrenByParent,
		visitedRows:         make(map[string]bool),
	}

	tuples := make([][]any, len(existingIDs))
	for i, id := range existingIDs {
		tuples[i] = []any{id}
	}

	if err := fc.clearReferencingChildren(tx, "guilds", []string{"id"}, tuples, 0); err != nil {
		return 0, err
	}

	var deletedTotal int64
	for start := 0; start < len(existingIDs); start += fkCleanupBatchSize {
		end := min(start+fkCleanupBatchSize, len(existingIDs))
		res := tx.Where("id IN ?", existingIDs[start:end]).Delete(&models.Guild{})
		if res.Error != nil {
			return 0, res.Error
		}
		deletedTotal += res.RowsAffected
	}
	return deletedTotal, nil
}

func (fc *fkCleanupContext) clearReferencingChildren(
	tx *gorm.DB,
	parentTable string,
	parentCols []string,
	parentTuples [][]any,
	depth int,
) error {
	if len(parentTuples) == 0 {
		return nil
	}
	if depth >= maxFKCleanupDepth {
		return fmt.Errorf("foreign key cleanup depth limit (%d) exceeded while clearing dependents of %s(%s)",
			maxFKCleanupDepth, parentTable, strings.Join(parentCols, ","))
	}

	edges := fc.childrenByParent[fc.normTable(parentTable)]
	if len(edges) == 0 {
		return nil
	}

	qParentTable, err := QuoteSQLIdent(parentTable)
	if err != nil {
		return fmt.Errorf("unquotable parent table %q: %w", parentTable, err)
	}

	for _, edge := range edges {
		if len(edge.columns) == 0 || len(edge.columns) != len(edge.refColumns) {
			continue
		}

		qChildTable, err := QuoteSQLIdent(edge.table)
		if err != nil {
			return fmt.Errorf("unquotable child table %q: %w", edge.table, err)
		}

		// Determine if parentCols already matches edge.refColumns directly; otherwise project
		// the parent's refColumns for the matching parentTuples.
		matchCols := edge.refColumns
		matchTuples := parentTuples
		if !sameColumnList(parentCols, edge.refColumns) {
			projected, err := selectDistinctTuples(tx, qParentTable, edge.refColumns, parentCols, parentTuples)
			if err != nil {
				return fmt.Errorf("project %s(%s): %w", parentTable, strings.Join(edge.refColumns, ","), err)
			}
			if len(projected) == 0 {
				continue
			}
			matchTuples = projected
		}

		// Filter out already-visited (table, columns, tuple) combinations to prevent infinite recursion on cycles.
		freshTuples := fc.filterUnvisited(edge.table, edge.columns, matchTuples)
		if len(freshTuples) == 0 {
			continue
		}

		// If any column of this FK constraint is nullable, setting the nullable column(s) to NULL
		// breaks the FK reference without deleting the child row.
		var nullableSetClauses []string
		for i, col := range edge.columns {
			if i < len(edge.nullableCols) && edge.nullableCols[i] {
				qCol, err := QuoteSQLIdent(col)
				if err != nil {
					return fmt.Errorf("unquotable child column %q on %q: %w", col, edge.table, err)
				}
				nullableSetClauses = append(nullableSetClauses, qCol+" = NULL")
			}
		}

		isSelfRef := fc.sameTable(edge.table, parentTable)
		if len(nullableSetClauses) > 0 {
			if err := execBatchByParentMatch(
				tx,
				"UPDATE "+qChildTable+" SET "+strings.Join(nullableSetClauses, ", "),
				qChildTable, edge.columns,
				qParentTable, matchCols,
				freshTuples,
				isSelfRef,
			); err != nil {
				return fmt.Errorf("nullify %s(%s): %w", edge.table, strings.Join(edge.columns, ","), err)
			}
			continue
		}

		// Non-nullable FK: recursively clear grandchildren referencing edge.table before deleting from edge.table.
		if grandEdges := fc.childrenByParent[fc.normTable(edge.table)]; len(grandEdges) > 0 {
			seenRefSets := make(map[string]bool)
			for _, ge := range grandEdges {
				refKey := strings.ToLower(strings.Join(ge.refColumns, ","))
				if seenRefSets[refKey] {
					continue
				}
				seenRefSets[refKey] = true

				childTuples, err := selectChildTuplesMatchingParent(
					tx,
					qChildTable, ge.refColumns, edge.columns,
					qParentTable, matchCols,
					freshTuples,
					isSelfRef,
				)
				if err != nil {
					return fmt.Errorf("select child keys %s(%s): %w", edge.table, strings.Join(ge.refColumns, ","), err)
				}
				if len(childTuples) > 0 {
					if err := fc.clearReferencingChildren(tx, edge.table, ge.refColumns, childTuples, depth+1); err != nil {
						return err
					}
				}
			}
		}

		if err := execBatchByParentMatch(
			tx,
			"DELETE FROM "+qChildTable,
			qChildTable, edge.columns,
			qParentTable, matchCols,
			freshTuples,
			isSelfRef,
		); err != nil {
			return fmt.Errorf("delete dependents from %s(%s): %w", edge.table, strings.Join(edge.columns, ","), err)
		}
	}

	return nil
}

func (fc *fkCleanupContext) filterUnvisited(table string, cols []string, tuples [][]any) [][]any {
	prefix := fc.normTable(table) + "|" + strings.ToLower(strings.Join(cols, ",")) + "|"
	out := make([][]any, 0, len(tuples))
	for _, t := range tuples {
		k := prefix + tupleKey(t)
		if fc.visitedRows[k] {
			continue
		}
		fc.visitedRows[k] = true
		out = append(out, t)
	}
	return out
}

func tupleKey(vals []any) string {
	var sb strings.Builder
	for i, v := range vals {
		if i > 0 {
			sb.WriteByte('\x1f')
		}
		fmt.Fprintf(&sb, "%T:%v", v, v)
	}
	return sb.String()
}

func sameColumnList(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

// buildTuplePredicate builds a parameterized WHERE predicate matching (cols) against tuples.
// For 1-column tuples it emits `qCol IN ?`; for composite tuples it emits `((c1 = ? AND c2 = ?) OR ...)`.
func buildTuplePredicate(alias string, cols []string, tuples [][]any) (string, []any, error) {
	qCols := make([]string, len(cols))
	for i, c := range cols {
		q, err := QuoteSQLIdent(c)
		if err != nil {
			return "", nil, err
		}
		if alias != "" {
			qCols[i] = alias + "." + q
		} else {
			qCols[i] = q
		}
	}
	if len(cols) == 1 {
		vals := make([]any, len(tuples))
		for i, t := range tuples {
			vals[i] = t[0]
		}
		return qCols[0] + " IN ?", []any{vals}, nil
	}
	parts := make([]string, len(tuples))
	args := make([]any, 0, len(tuples)*len(cols))
	for i, t := range tuples {
		eqs := make([]string, len(cols))
		for j := range cols {
			eqs[j] = qCols[j] + " = ?"
			args = append(args, t[j])
		}
		parts[i] = "(" + strings.Join(eqs, " AND ") + ")"
	}
	return "(" + strings.Join(parts, " OR ") + ")", args, nil
}

// buildParentJoinPredicate builds `p.refCol1 = child.col1 AND ...` with parent column on the left
// so SQLite applies the parent column's declared collation and type affinity (matching SQLite FK rules).
func buildParentJoinPredicate(parentAlias, childPrefix string, parentCols, childCols []string) (string, error) {
	parts := make([]string, len(childCols))
	for i := range childCols {
		qp, err := QuoteSQLIdent(parentCols[i])
		if err != nil {
			return "", err
		}
		qc, err := QuoteSQLIdent(childCols[i])
		if err != nil {
			return "", err
		}
		parts[i] = fmt.Sprintf("%s.%s = %s.%s", parentAlias, qp, childPrefix, qc)
	}
	return strings.Join(parts, " AND "), nil
}

func selectDistinctTuples(tx *gorm.DB, qTable string, selectCols, whereCols []string, whereTuples [][]any) ([][]any, error) {
	qSelect := make([]string, len(selectCols))
	for i, c := range selectCols {
		q, err := QuoteSQLIdent(c)
		if err != nil {
			return nil, err
		}
		qSelect[i] = q
	}
	batchSize := max(fkCleanupBatchSize/max(len(whereCols), 1), 1)
	seen := make(map[string]bool)
	var out [][]any
	for start := 0; start < len(whereTuples); start += batchSize {
		end := min(start+batchSize, len(whereTuples))
		pred, args, err := buildTuplePredicate("", whereCols, whereTuples[start:end])
		if err != nil {
			return nil, err
		}
		query := fmt.Sprintf("SELECT DISTINCT %s FROM %s WHERE %s", strings.Join(qSelect, ", "), qTable, pred)
		rows, err := tx.Raw(query, args...).Rows()
		if err != nil {
			return nil, err
		}
		batchOut, scanErr := scanTuples(rows, len(selectCols))
		_ = rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		for _, tup := range batchOut {
			k := tupleKey(tup)
			if !seen[k] {
				seen[k] = true
				out = append(out, tup)
			}
		}
	}
	return out, nil
}

func selectChildTuplesMatchingParent(
	tx *gorm.DB,
	qChildTable string,
	selectChildCols []string,
	childFKCols []string,
	qParentTable string,
	parentRefCols []string,
	parentTuples [][]any,
	isSelfRef bool,
) ([][]any, error) {
	qSelect := make([]string, len(selectChildCols))
	for i, c := range selectChildCols {
		q, err := QuoteSQLIdent(c)
		if err != nil {
			return nil, err
		}
		qSelect[i] = "c." + q
	}

	batchSize := max(fkCleanupBatchSize/max(len(parentRefCols), 1), 1)
	seen := make(map[string]bool)
	var out [][]any
	for start := 0; start < len(parentTuples); start += batchSize {
		end := min(start+batchSize, len(parentTuples))
		var query string
		var args []any
		var err error
		if !isSelfRef {
			// Use EXISTS against parent table with parent ref column on the left of '=' so SQLite
			// evaluates comparisons using the parent column's collation and affinity.
			parentPred, pArgs, pErr := buildTuplePredicate("p", parentRefCols, parentTuples[start:end])
			if pErr != nil {
				return nil, pErr
			}
			joinPred, jErr := buildParentJoinPredicate("p", "c", parentRefCols, childFKCols)
			if jErr != nil {
				return nil, jErr
			}
			query = fmt.Sprintf("SELECT DISTINCT %s FROM %s c WHERE EXISTS (SELECT 1 FROM %s p WHERE %s AND %s)",
				strings.Join(qSelect, ", "), qChildTable, qParentTable, parentPred, joinPred)
			args = pArgs
		} else {
			childPred, cArgs, cErr := buildTuplePredicate("c", childFKCols, parentTuples[start:end])
			if cErr != nil {
				return nil, cErr
			}
			query = fmt.Sprintf("SELECT DISTINCT %s FROM %s c WHERE %s", strings.Join(qSelect, ", "), qChildTable, childPred)
			args = cArgs
		}
		rows, err := tx.Raw(query, args...).Rows()
		if err != nil {
			return nil, err
		}
		batchOut, scanErr := scanTuples(rows, len(selectChildCols))
		_ = rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		for _, tup := range batchOut {
			k := tupleKey(tup)
			if !seen[k] {
				seen[k] = true
				out = append(out, tup)
			}
		}
	}
	return out, nil
}

func execBatchByParentMatch(
	tx *gorm.DB,
	stmtPrefix string,
	qChildTable string,
	childFKCols []string,
	qParentTable string,
	parentRefCols []string,
	parentTuples [][]any,
	isSelfRef bool,
) error {
	batchSize := max(fkCleanupBatchSize/max(len(parentRefCols), 1), 1)
	for start := 0; start < len(parentTuples); start += batchSize {
		end := min(start+batchSize, len(parentTuples))
		var sqlStmt string
		var args []any
		if !isSelfRef {
			parentPred, pArgs, err := buildTuplePredicate("p", parentRefCols, parentTuples[start:end])
			if err != nil {
				return err
			}
			joinPred, err := buildParentJoinPredicate("p", qChildTable, parentRefCols, childFKCols)
			if err != nil {
				return err
			}
			sqlStmt = fmt.Sprintf("%s WHERE EXISTS (SELECT 1 FROM %s p WHERE %s AND %s)",
				stmtPrefix, qParentTable, parentPred, joinPred)
			args = pArgs
		} else {
			childPred, cArgs, err := buildTuplePredicate("", childFKCols, parentTuples[start:end])
			if err != nil {
				return err
			}
			sqlStmt = fmt.Sprintf("%s WHERE %s", stmtPrefix, childPred)
			args = cArgs
		}
		if err := tx.Exec(sqlStmt, args...).Error; err != nil {
			return err
		}
	}
	return nil
}

func scanTuples(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}, nCols int) ([][]any, error) {
	var out [][]any
	for rows.Next() {
		raw := make([]any, nCols)
		ptrs := make([]any, nCols)
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		// Copy []byte values so driver buffer reuse cannot corrupt stored tuple keys.
		for i, v := range raw {
			if b, ok := v.([]byte); ok {
				raw[i] = string(b)
			}
		}
		out = append(out, raw)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func discoverSchemaForeignKeys(gdb *gorm.DB) ([]schemaFKConstraint, bool, error) {
	switch gdb.Name() {
	case "mysql":
		var lowerCaseSetting int
		_ = gdb.Raw("SELECT @@lower_case_table_names").Scan(&lowerCaseSetting).Error
		caseSensitive := lowerCaseSetting == 0

		type mysqlFKRow struct {
			ConstraintName string `gorm:"column:CONSTRAINT_NAME"`
			TableName      string `gorm:"column:TABLE_NAME"`
			ColumnName     string `gorm:"column:COLUMN_NAME"`
			RefTable       string `gorm:"column:REFERENCED_TABLE_NAME"`
			RefColumn      string `gorm:"column:REFERENCED_COLUMN_NAME"`
			OrdinalPos     int    `gorm:"column:ORDINAL_POSITION"`
			IsNullable     string `gorm:"column:IS_NULLABLE"`
		}
		var rows []mysqlFKRow
		err := gdb.Raw(`
			SELECT
				kcu.CONSTRAINT_NAME,
				kcu.TABLE_NAME,
				kcu.COLUMN_NAME,
				kcu.REFERENCED_TABLE_NAME,
				kcu.REFERENCED_COLUMN_NAME,
				kcu.ORDINAL_POSITION,
				c.IS_NULLABLE
			FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE kcu
			JOIN INFORMATION_SCHEMA.COLUMNS c
			  ON c.TABLE_SCHEMA = kcu.TABLE_SCHEMA
			 AND c.TABLE_NAME = kcu.TABLE_NAME
			 AND c.COLUMN_NAME = kcu.COLUMN_NAME
			WHERE kcu.TABLE_SCHEMA = DATABASE()
			  AND kcu.REFERENCED_TABLE_SCHEMA = DATABASE()
			  AND kcu.REFERENCED_TABLE_NAME IS NOT NULL
			  AND kcu.REFERENCED_COLUMN_NAME IS NOT NULL
			ORDER BY kcu.TABLE_NAME, kcu.CONSTRAINT_NAME, kcu.ORDINAL_POSITION
		`).Scan(&rows).Error
		if err != nil {
			return nil, caseSensitive, err
		}

		byConstraint := make(map[string]*schemaFKConstraint)
		var order []string
		for _, r := range rows {
			tblKey := r.TableName
			if !caseSensitive {
				tblKey = strings.ToLower(tblKey)
			}
			cid := tblKey + "|" + r.ConstraintName
			c, ok := byConstraint[cid]
			if !ok {
				c = &schemaFKConstraint{
					id:       cid,
					table:    r.TableName,
					refTable: r.RefTable,
				}
				byConstraint[cid] = c
				order = append(order, cid)
			}
			c.columns = append(c.columns, r.ColumnName)
			c.refColumns = append(c.refColumns, r.RefColumn)
			c.nullableCols = append(c.nullableCols, strings.EqualFold(strings.TrimSpace(r.IsNullable), "YES"))
		}
		out := make([]schemaFKConstraint, 0, len(order))
		for _, cid := range order {
			out = append(out, *byConstraint[cid])
		}
		return out, caseSensitive, nil

	case "sqlite":
		var tables []string
		if err := gdb.Raw(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`).Scan(&tables).Error; err != nil {
			return nil, false, err
		}
		type sqliteColRow struct {
			Name    string `gorm:"column:name"`
			Type    string `gorm:"column:type"`
			NotNull int    `gorm:"column:notnull"`
			PK      int    `gorm:"column:pk"`
		}
		type sqliteFKRow struct {
			ID    int    `gorm:"column:id"`
			Seq   int    `gorm:"column:seq"`
			Table string `gorm:"column:table"`
			From  string `gorm:"column:from"`
			To    string `gorm:"column:to"`
		}

		nullableByTable := make(map[string]map[string]bool, len(tables))
		pkColsByTable := make(map[string][]string, len(tables))

		for _, tbl := range tables {
			qTbl, err := QuoteSQLIdent(tbl)
			if err != nil {
				return nil, false, fmt.Errorf("unquotable table %q in sqlite_master: %w", tbl, err)
			}
			var cols []sqliteColRow
			if err := gdb.Raw("PRAGMA table_info(" + qTbl + ")").Scan(&cols).Error; err != nil {
				return nil, false, err
			}
			var pkCols []sqliteColRow
			for _, c := range cols {
				if c.PK > 0 {
					pkCols = append(pkCols, c)
				}
			}
			slices.SortFunc(pkCols, func(a, b sqliteColRow) int {
				return a.PK - b.PK
			})
			pkNames := make([]string, len(pkCols))
			for i, c := range pkCols {
				pkNames[i] = c.Name
			}
			tKey := strings.ToLower(tbl)
			pkColsByTable[tKey] = pkNames

			nullMap := make(map[string]bool, len(cols))
			for _, c := range cols {
				// In SQLite, a single-column INTEGER PRIMARY KEY is a rowid alias and cannot be set to NULL
				// even though PRAGMA table_info reports notnull == 0.
				isRowIDAlias := len(pkCols) == 1 && c.PK == 1 && strings.EqualFold(strings.TrimSpace(c.Type), "INTEGER")
				nullMap[strings.ToLower(c.Name)] = c.NotNull == 0 && !isRowIDAlias
			}
			nullableByTable[tKey] = nullMap
		}

		var out []schemaFKConstraint
		for _, tbl := range tables {
			qTbl, err := QuoteSQLIdent(tbl)
			if err != nil {
				return nil, false, fmt.Errorf("unquotable table %q in sqlite_master: %w", tbl, err)
			}
			var fks []sqliteFKRow
			if err := gdb.Raw("PRAGMA foreign_key_list(" + qTbl + ")").Scan(&fks).Error; err != nil {
				return nil, false, err
			}
			slices.SortFunc(fks, func(a, b sqliteFKRow) int {
				if a.ID != b.ID {
					return a.ID - b.ID
				}
				return a.Seq - b.Seq
			})

			byID := make(map[int]*schemaFKConstraint)
			var ids []int
			tKey := strings.ToLower(tbl)
			nullMap := nullableByTable[tKey]
			for _, fk := range fks {
				refCol := fk.To
				if refCol == "" {
					parentPKs := pkColsByTable[strings.ToLower(fk.Table)]
					if fk.Seq < len(parentPKs) {
						refCol = parentPKs[fk.Seq]
					} else {
						return nil, false, fmt.Errorf("cannot resolve omitted target column for FK %s.%s -> %s (seq %d)", tbl, fk.From, fk.Table, fk.Seq)
					}
				}
				c, ok := byID[fk.ID]
				if !ok {
					c = &schemaFKConstraint{
						id:       fmt.Sprintf("%s#%d", tKey, fk.ID),
						table:    tbl,
						refTable: fk.Table,
					}
					byID[fk.ID] = c
					ids = append(ids, fk.ID)
				}
				c.columns = append(c.columns, fk.From)
				c.refColumns = append(c.refColumns, refCol)
				c.nullableCols = append(c.nullableCols, nullMap[strings.ToLower(fk.From)])
			}
			for _, id := range ids {
				out = append(out, *byID[id])
			}
		}
		return out, false, nil
	}

	return nil, false, nil
}
