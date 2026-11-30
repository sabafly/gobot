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
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/xppoint"
)

const (
	defaultUsersLimit = 50
	maxUsersLimit     = 200
	maxPrunePreview   = 50
	pruneDeleteBatch  = 500
)

// userRefCheck describes a table and column that references users.id.
type userRefCheck struct {
	table  string
	column string
}

// userReferenceTables lists every table in the schema that holds a user snowflake ID.
// User prune excludes any user present in any existing table listed here so active data is never broken.
var userReferenceTables = []userRefCheck{
	{table: "members", column: "user_id"},
	{table: "currencies", column: "user_id"},
	{table: "currency_pending_taxes", column: "user_id"},
	{table: "currency_season_users", column: "user_id"},
	{table: "guilds", column: "owner_id"},
	{table: "bet_sessions", column: "owner_id"},
	{table: "bet_wagers", column: "user_id"},
	{table: "bet_session_options", column: "entrant_user_id"},
	{table: "chinchiro_sessions", column: "host_user_id"},
	{table: "chinchiro_players", column: "user_id"},
	{table: "fx_positions", column: "user_id"},
	{table: "fx_orders", column: "user_id"},
	{table: "message_reminds", column: "user_id"},
	{table: "admin_sessions", column: "user_id"},
	{table: "go_points", column: "user_id"},
	{table: "word_suffixes", column: "owner_id"},
	{table: "admin_audit_logs", column: "actor_user_id"},
	{table: "bbs_posts", column: "author_user_id"},
	{table: "bbs_reports", column: "reporter_user_id"},
	{table: "bbs_bans", column: "target_user_id"},
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request, _ authContext) {
	if s.db == nil || s.db.DB == nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable", "database is not initialized")
		return
	}
	gdb := s.db.DB.WithContext(r.Context())
	if !gdb.Migrator().HasTable(&models.User{}) {
		writeJSON(w, http.StatusOK, UsersResponse{
			Users:            []UserSummary{},
			Total:            0,
			AvailableLocales: availableLocaleCodes(),
		})
		return
	}

	limit := defaultUsersLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			limit = min(v, maxUsersLimit)
		}
	}
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
			offset = v
		}
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))

	base := gdb.Model(&models.User{})
	if query != "" {
		like := "%" + query + "%"
		if uid, err := snowflake.Parse(query); err == nil && uid != 0 {
			base = base.Where("id = ? OR name LIKE ?", uid, like)
		} else {
			base = base.Where("name LIKE ?", like)
		}
	}

	var total int64
	if err := base.Count(&total).Error; err != nil {
		writeError(w, http.StatusInternalServerError, "users_list_failed", err.Error())
		return
	}

	var rows []models.User
	if err := base.Order("created_at DESC, id DESC").Limit(limit).Offset(offset).Find(&rows).Error; err != nil {
		writeError(w, http.StatusInternalServerError, "users_list_failed", err.Error())
		return
	}

	out := make([]UserSummary, len(rows))
	for i, u := range rows {
		out[i] = toUserSummary(u)
	}
	writeJSON(w, http.StatusOK, UsersResponse{
		Users:            out,
		Total:            total,
		AvailableLocales: availableLocaleCodes(),
	})
}

func (s *Server) handleGetUser(w http.ResponseWriter, r *http.Request, _ authContext) {
	if s.db == nil || s.db.DB == nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable", "database is not initialized")
		return
	}
	uid, err := snowflake.Parse(strings.TrimSpace(r.PathValue("id")))
	if err != nil || uid == 0 {
		writeError(w, http.StatusBadRequest, "invalid_id", "invalid user id")
		return
	}
	detail, found, err := s.collectUserDetail(r.Context(), uid)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "user_lookup_failed", err.Error())
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "user not found")
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request, auth authContext) {
	if s.db == nil || s.db.DB == nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable", "database is not initialized")
		return
	}
	ctx := r.Context()
	uid, err := snowflake.Parse(strings.TrimSpace(r.PathValue("id")))
	if err != nil || uid == 0 {
		writeError(w, http.StatusBadRequest, "invalid_id", "invalid user id")
		return
	}

	var req UpdateUserRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid user update payload")
		return
	}
	if req.Locale == nil && req.DMEnabled == nil && req.XP == nil {
		writeError(w, http.StatusBadRequest, "invalid_input", "at least one field must be provided")
		return
	}

	updates := make(map[string]any)
	if req.Locale != nil {
		raw := strings.TrimSpace(*req.Locale)
		if raw == "" {
			writeError(w, http.StatusBadRequest, "invalid_locale", "locale must not be empty")
			return
		}
		loc := discord.Locale(raw)
		if !i18n.IsSupportedLocale(loc) {
			writeError(w, http.StatusBadRequest, "invalid_locale", fmt.Sprintf("unsupported locale %q", raw))
			return
		}
		updates["locale"] = loc
	}
	if req.DMEnabled != nil {
		updates["dm_enabled"] = *req.DMEnabled
	}
	if req.XP != nil {
		if *req.XP < 0 {
			writeError(w, http.StatusBadRequest, "invalid_xp", "xp must be >= 0")
			return
		}
		updates["xp"] = xppoint.XP(*req.XP)
	}

	gdb := s.db.DB.WithContext(ctx)
	var existing models.User
	if err := gdb.Where("id = ?", uid).First(&existing).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "user_lookup_failed", err.Error())
		return
	}

	if err := gdb.Model(&models.User{}).Where("id = ?", uid).Updates(updates).Error; err != nil {
		s.audit.RecordAction(ctx, auth.Session.UserID, auth.Principal.DisplayName, auth.Principal.Role,
			"user.update", "user", uid.String(), "Failed to update user",
			map[string]any{"error": err.Error()}, "error", s.clientRemoteAddr(r))
		writeError(w, http.StatusInternalServerError, "user_update_failed", err.Error())
		return
	}

	s.audit.RecordAction(ctx, auth.Session.UserID, auth.Principal.DisplayName, auth.Principal.Role,
		"user.update", "user", uid.String(),
		fmt.Sprintf("Updated settings for user %s", uid.String()),
		req, "success", s.clientRemoteAddr(r))

	detail, _, err := s.collectUserDetail(ctx, uid)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "user_lookup_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request, auth authContext) {
	if s.db == nil || s.db.DB == nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable", "database is not initialized")
		return
	}
	ctx := r.Context()
	uid, err := snowflake.Parse(strings.TrimSpace(r.PathValue("id")))
	if err != nil || uid == 0 {
		writeError(w, http.StatusBadRequest, "invalid_id", "invalid user id")
		return
	}
	if uid == auth.Session.UserID {
		writeError(w, http.StatusBadRequest, "cannot_delete_self", "cannot delete currently authenticated admin user")
		return
	}

	gdb := s.db.DB.WithContext(ctx)
	res := gdb.Where("id = ?", uid).Delete(&models.User{})
	if res.Error != nil {
		s.audit.RecordAction(ctx, auth.Session.UserID, auth.Principal.DisplayName, auth.Principal.Role,
			"user.delete", "user", uid.String(), "Failed to delete user",
			map[string]any{"error": res.Error.Error()}, "error", s.clientRemoteAddr(r))
		if isForeignKeyConstraintError(res.Error) {
			writeError(w, http.StatusConflict, "user_in_use", "cannot delete user because it is still referenced by other records")
			return
		}
		writeError(w, http.StatusInternalServerError, "user_delete_failed", res.Error.Error())
		return
	}
	if res.RowsAffected == 0 {
		writeError(w, http.StatusNotFound, "not_found", "user not found")
		return
	}

	s.audit.RecordAction(ctx, auth.Session.UserID, auth.Principal.DisplayName, auth.Principal.Role,
		"user.delete", "user", uid.String(),
		fmt.Sprintf("Deleted user %s from database", uid.String()),
		nil, "success", s.clientRemoteAddr(r))

	writeJSON(w, http.StatusOK, UserDeleteResponse{
		UserID:  uid.String(),
		Deleted: true,
	})
}

func (s *Server) handlePruneUsers(w http.ResponseWriter, r *http.Request, auth authContext) {
	if s.db == nil || s.db.DB == nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable", "database is not initialized")
		return
	}
	ctx := r.Context()

	var req UserPruneRequest
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid user prune payload")
		return
	}
	if req.OlderThanDays < 0 {
		writeError(w, http.StatusBadRequest, "invalid_input", "older_than_days must be >= 0")
		return
	}
	xpZeroOnly := true
	if req.XPZeroOnly != nil {
		xpZeroOnly = *req.XPZeroOnly
	}

	gdb := s.db.DB.WithContext(ctx)
	if !gdb.Migrator().HasTable(&models.User{}) {
		writeJSON(w, http.StatusOK, UserPruneResponse{
			DryRun:       req.DryRun,
			XPZeroOnly:   xpZeroOnly,
			OlderThanDay: req.OlderThanDays,
			MatchedCount: 0,
			DeletedCount: 0,
			Candidates:   []UserPruneCandidate{},
		})
		return
	}

	refs, err := resolveUserReferenceTables(gdb)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "user_prune_failed", fmt.Sprintf("failed to discover user references: %v", err))
		return
	}
	q := s.buildOrphanUsersQuery(gdb, auth.Session.UserID, xpZeroOnly, req.OlderThanDays, refs)

	var allCandidates []models.User
	if err := q.Order("created_at ASC, id ASC").Find(&allCandidates).Error; err != nil {
		writeError(w, http.StatusInternalServerError, "user_prune_failed", err.Error())
		return
	}

	previewLen := min(len(allCandidates), maxPrunePreview)
	preview := make([]UserPruneCandidate, previewLen)
	for i := 0; i < previewLen; i++ {
		u := allCandidates[i]
		preview[i] = UserPruneCandidate{
			ID:        u.ID.String(),
			Name:      u.Name,
			XP:        int64(u.XP),
			CreatedAt: u.CreatedAt,
		}
	}

	resp := UserPruneResponse{
		DryRun:       req.DryRun,
		XPZeroOnly:   xpZeroOnly,
		OlderThanDay: req.OlderThanDays,
		MatchedCount: len(allCandidates),
		Candidates:   preview,
	}

	if req.DryRun || len(allCandidates) == 0 {
		writeJSON(w, http.StatusOK, resp)
		return
	}

	ids := make([]snowflake.ID, len(allCandidates))
	for i, u := range allCandidates {
		ids[i] = u.ID
	}

	var deletedTotal int64
	err = gdb.Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(ids); start += pruneDeleteBatch {
			end := min(start+pruneDeleteBatch, len(ids))
			del := tx.Where("id IN ?", ids[start:end])
			if xpZeroOnly {
				del = del.Where("xp = 0")
			}
			del = applyUserNotExistsFilters(del, refs)
			res := del.Delete(&models.User{})
			if res.Error != nil {
				return res.Error
			}
			deletedTotal += res.RowsAffected
		}
		return nil
	})
	if err != nil {
		s.audit.RecordAction(ctx, auth.Session.UserID, auth.Principal.DisplayName, auth.Principal.Role,
			"user.prune", "user", "bulk", "Failed to prune orphan users",
			map[string]any{"xp_zero_only": xpZeroOnly, "older_than_days": req.OlderThanDays, "error": err.Error()},
			"error", s.clientRemoteAddr(r))
		writeError(w, http.StatusInternalServerError, "user_prune_failed", err.Error())
		return
	}

	resp.DeletedCount = int(deletedTotal)
	s.audit.RecordAction(ctx, auth.Session.UserID, auth.Principal.DisplayName, auth.Principal.Role,
		"user.prune", "user", "bulk",
		fmt.Sprintf("Pruned %d orphan users", deletedTotal),
		map[string]any{
			"xp_zero_only":    xpZeroOnly,
			"older_than_days": req.OlderThanDays,
			"matched_count":   resp.MatchedCount,
			"deleted_count":   resp.DeletedCount,
		}, "success", s.clientRemoteAddr(r))

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) buildOrphanUsersQuery(gdb *gorm.DB, actorUserID snowflake.ID, xpZeroOnly bool, olderThanDays int, refs []userRefCheck) *gorm.DB {
	q := gdb.Model(&models.User{})

	// Always exclude currently authenticated operator and configured RBAC admin users.
	excluded := make([]snowflake.ID, 0, 8)
	if actorUserID != 0 {
		excluded = append(excluded, actorUserID)
	}
	if s.rbac != nil {
		for uid := range s.rbac.users {
			if uid != 0 && uid != actorUserID {
				excluded = append(excluded, uid)
			}
		}
	}
	if len(excluded) > 0 {
		q = q.Where("users.id NOT IN ?", excluded)
	}

	if xpZeroOnly {
		q = q.Where("users.xp = 0")
	}
	if olderThanDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -olderThanDays)
		q = q.Where("users.created_at <= ?", cutoff)
	}

	return applyUserNotExistsFilters(q, refs)
}

func applyUserNotExistsFilters(q *gorm.DB, refs []userRefCheck) *gorm.DB {
	for _, ref := range refs {
		qTable, err := quoteSQLIdent(ref.table)
		if err != nil {
			continue
		}
		qCol, err := quoteSQLIdent(ref.column)
		if err != nil {
			continue
		}
		q = q.Where(fmt.Sprintf("NOT EXISTS (SELECT 1 FROM %s WHERE %s.%s = users.id)", qTable, qTable, qCol))
	}
	return q
}

// quoteSQLIdent safely backtick-quotes a SQL identifier for MySQL and SQLite,
// rejecting empty identifiers or identifiers containing NUL bytes.
func quoteSQLIdent(s string) (string, error) {
	if s == "" || strings.ContainsRune(s, rune(0)) {
		return "", fmt.Errorf("invalid SQL identifier %q", s)
	}
	return "`" + strings.ReplaceAll(s, "`", "``") + "`", nil
}

func isForeignKeyConstraintError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "foreign key constraint fails") ||
		strings.Contains(msg, "foreign key constraint failed") ||
		strings.Contains(msg, "error 1451")
}

// resolveUserReferenceTables returns every existing table/column that references users.id,
// combining the static schema list (including non-FK tables like bbs_posts) with live FK
// metadata from the active database (catching legacy tables such as go_points).
func resolveUserReferenceTables(gdb *gorm.DB) ([]userRefCheck, error) {
	seen := make(map[userRefCheck]struct{}, len(userReferenceTables)+8)
	result := make([]userRefCheck, 0, len(userReferenceTables)+8)
	migrator := gdb.Migrator()

	addStatic := func(table, col string) {
		if table == "" || col == "" || strings.EqualFold(table, "users") {
			return
		}
		ref := userRefCheck{table: table, column: col}
		if _, dup := seen[ref]; dup {
			return
		}
		if !migrator.HasTable(table) || !migrator.HasColumn(table, col) {
			return
		}
		seen[ref] = struct{}{}
		result = append(result, ref)
	}

	addDiscovered := func(table, col string) error {
		if strings.EqualFold(table, "users") {
			return nil
		}
		if _, err := quoteSQLIdent(table); err != nil {
			return fmt.Errorf("unquotable referencing table %q: %w", table, err)
		}
		if _, err := quoteSQLIdent(col); err != nil {
			return fmt.Errorf("unquotable referencing column %q on table %q: %w", col, table, err)
		}
		ref := userRefCheck{table: table, column: col}
		if _, dup := seen[ref]; dup {
			return nil
		}
		if !migrator.HasTable(table) {
			return nil
		}
		seen[ref] = struct{}{}
		result = append(result, ref)
		return nil
	}

	for _, ref := range userReferenceTables {
		addStatic(ref.table, ref.column)
	}

	switch gdb.Name() {
	case "mysql":
		type fkRow struct {
			TableName  string `gorm:"column:TABLE_NAME"`
			ColumnName string `gorm:"column:COLUMN_NAME"`
		}
		var rows []fkRow
		err := gdb.Raw(`
			SELECT TABLE_NAME, COLUMN_NAME
			FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE
			WHERE TABLE_SCHEMA = DATABASE()
			  AND REFERENCED_TABLE_NAME = 'users'
			  AND REFERENCED_COLUMN_NAME = 'id'
		`).Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if err := addDiscovered(row.TableName, row.ColumnName); err != nil {
				return nil, err
			}
		}
	case "sqlite":
		var tables []string
		if err := gdb.Raw(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`).Scan(&tables).Error; err != nil {
			return nil, err
		}
		type sqliteFKRow struct {
			Table string `gorm:"column:table"`
			From  string `gorm:"column:from"`
			To    string `gorm:"column:to"`
		}
		for _, tbl := range tables {
			qTbl, err := quoteSQLIdent(tbl)
			if err != nil {
				return nil, fmt.Errorf("unquotable table %q in sqlite_master: %w", tbl, err)
			}
			var fks []sqliteFKRow
			if err := gdb.Raw("PRAGMA foreign_key_list(" + qTbl + ")").Scan(&fks).Error; err != nil {
				return nil, err
			}
			for _, fk := range fks {
				if strings.EqualFold(fk.Table, "users") && (fk.To == "" || strings.EqualFold(fk.To, "id")) {
					if err := addDiscovered(tbl, fk.From); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	return result, nil
}

func (s *Server) collectUserDetail(ctx context.Context, uid snowflake.ID) (UserDetailResponse, bool, error) {
	gdb := s.db.DB.WithContext(ctx)
	if !gdb.Migrator().HasTable(&models.User{}) {
		return UserDetailResponse{}, false, nil
	}
	var u models.User
	if err := gdb.Where("id = ?", uid).First(&u).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return UserDetailResponse{}, false, nil
		}
		return UserDetailResponse{}, false, err
	}

	countWhere := func(table, col string) (int64, error) {
		if !gdb.Migrator().HasTable(table) || !gdb.Migrator().HasColumn(table, col) {
			return 0, nil
		}
		var cnt int64
		if err := gdb.Table(table).Where(fmt.Sprintf("`%s` = ?", col), uid).Count(&cnt).Error; err != nil {
			return 0, err
		}
		return cnt, nil
	}

	memberCount, err := countWhere("members", "user_id")
	if err != nil {
		return UserDetailResponse{}, false, err
	}
	currencyCount, err := countWhere("currencies", "user_id")
	if err != nil {
		return UserDetailResponse{}, false, err
	}
	ownedGuildCount, err := countWhere("guilds", "owner_id")
	if err != nil {
		return UserDetailResponse{}, false, err
	}
	bbsPostCount, err := countWhere("bbs_posts", "author_user_id")
	if err != nil {
		return UserDetailResponse{}, false, err
	}
	activeSessionCount, err := countWhere("admin_sessions", "user_id")
	if err != nil {
		return UserDetailResponse{}, false, err
	}

	return UserDetailResponse{
		User:               toUserSummary(u),
		AvailableLocales:   availableLocaleCodes(),
		MemberCount:        memberCount,
		CurrencyCount:      currencyCount,
		OwnedGuildCount:    ownedGuildCount,
		BBSPostCount:       bbsPostCount,
		ActiveSessionCount: activeSessionCount,
	}, true, nil
}

func toUserSummary(u models.User) UserSummary {
	return UserSummary{
		ID:        u.ID.String(),
		Name:      u.Name,
		Locale:    string(u.Locale),
		XP:        int64(u.XP),
		DMEnabled: u.DMEnabled,
		CreatedAt: u.CreatedAt,
	}
}
