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
 *
 */

package level

import (
	"cmp"
	"slices"
	"sync"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/xppoint"
)

var (
	memberWriteMu    sync.Mutex
	memberWriteLocks = make(map[memberSyncKey]*memberSyncEntry)
)

// lockForUpdate applies row-level locking on dialects that support FOR UPDATE.
func lockForUpdate(tx *gorm.DB) *gorm.DB {
	if tx.Name() != "sqlite" {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

// lockMembersForSQLite acquires ordered, deduplicated in-process per-member locks
// when running on SQLite so concurrent tests serialize identically to MySQL's
// SELECT ... FOR UPDATE row locks.
func lockMembersForSQLite(db *gorm.DB, guildID snowflake.ID, userIDs ...snowflake.ID) func() {
	if db == nil || db.Name() != "sqlite" || len(userIDs) == 0 {
		return func() {}
	}
	ordered := make([]snowflake.ID, len(userIDs))
	copy(ordered, userIDs)
	slices.Sort(ordered)
	ordered = slices.Compact(ordered)

	keys := make([]memberSyncKey, len(ordered))
	entries := make([]*memberSyncEntry, len(ordered))

	memberWriteMu.Lock()
	for i, uid := range ordered {
		key := memberSyncKey{guildID: guildID, userID: uid}
		entry, ok := memberWriteLocks[key]
		if !ok {
			entry = &memberSyncEntry{}
			memberWriteLocks[key] = entry
		}
		entry.refs++
		keys[i] = key
		entries[i] = entry
	}
	memberWriteMu.Unlock()

	for _, entry := range entries {
		entry.mu.Lock()
	}

	return func() {
		for i := len(entries) - 1; i >= 0; i-- {
			entries[i].mu.Unlock()
		}
		memberWriteMu.Lock()
		for i, entry := range entries {
			entry.refs--
			if entry.refs == 0 {
				delete(memberWriteLocks, keys[i])
			}
		}
		memberWriteMu.Unlock()
	}
}

func loadLockedMember(tx *gorm.DB, guildID, userID snowflake.ID) (*models.Member, error) {
	var member models.Member
	if err := lockForUpdate(tx).Where("guild_id = ? AND user_id = ?", guildID, userID).First(&member).Error; err != nil {
		return nil, err
	}
	return &member, nil
}

// updateMemberLevelFields updates only the specified leveling columns on models.Member
// so concurrent changes to unrelated columns (such as Permission) are preserved.
func updateMemberLevelFields(tx *gorm.DB, m *models.Member, cols ...string) error {
	return tx.Model(&models.Member{}).
		Where("id = ?", m.ID).
		Select(cols).
		Updates(m).Error
}

// updateLastNotifiedLevel advances last_notified_level inside a short locked transaction
// only if the member's current level is still >= targetLevel and has not already advanced past it.
func updateLastNotifiedLevel(db *gorm.DB, guildID, userID snowflake.ID, targetLevel uint64) (*uint64, error) {
	unlock := lockMembersForSQLite(db, guildID, userID)
	defer unlock()

	var result *uint64
	err := db.Transaction(func(tx *gorm.DB) error {
		locked, err := loadLockedMember(tx, guildID, userID)
		if err != nil {
			return err
		}
		if locked.XP.Level() < targetLevel {
			result = locked.LastNotifiedLevel
			return nil
		}
		if locked.LastNotifiedLevel != nil && *locked.LastNotifiedLevel >= targetLevel {
			result = locked.LastNotifiedLevel
			return nil
		}
		lvl := targetLevel
		locked.LastNotifiedLevel = &lvl
		if err := updateMemberLevelFields(tx, locked, "last_notified_level"); err != nil {
			return err
		}
		result = locked.LastNotifiedLevel
		return nil
	})
	return result, err
}

func setMemberXP(db *gorm.DB, guildID, userID snowflake.ID, xp xppoint.XP) error {
	unlock := lockMembersForSQLite(db, guildID, userID)
	defer unlock()

	return db.Transaction(func(tx *gorm.DB) error {
		locked, err := loadLockedMember(tx, guildID, userID)
		if err != nil {
			return err
		}
		locked.XP = xp
		return updateMemberLevelFields(tx, locked, "xp")
	})
}

const mee6ImportBatchSize = 50

type mee6ImportEntry struct {
	User discord.User
	XP   xppoint.XP
}

// upsertImportedMembersBatched persists imported members in fixed-size chunks,
// executing one transaction per chunk.
func upsertImportedMembersBatched(db *gorm.DB, guildID snowflake.ID, entries []mee6ImportEntry, chunkSize int) error {
	if len(entries) == 0 {
		return nil
	}
	if chunkSize <= 0 {
		chunkSize = mee6ImportBatchSize
	}
	for start := 0; start < len(entries); start += chunkSize {
		end := min(start+chunkSize, len(entries))
		if err := upsertImportedMembersChunk(db, guildID, entries[start:end]); err != nil {
			return err
		}
	}
	return nil
}

// upsertImportedMembersChunk deduplicates (last-write-wins), sorts by user_id for
// deterministic lock ordering, acquires SQLite member locks once for the chunk,
// inserts missing users with ON CONFLICT DO NOTHING, and upserts members updating only xp.
func upsertImportedMembersChunk(db *gorm.DB, guildID snowflake.ID, entries []mee6ImportEntry) error {
	if len(entries) == 0 {
		return nil
	}

	deduped := make([]mee6ImportEntry, 0, len(entries))
	idxByUser := make(map[snowflake.ID]int, len(entries))
	for _, entry := range entries {
		if idx, ok := idxByUser[entry.User.ID]; ok {
			deduped[idx] = entry
		} else {
			idxByUser[entry.User.ID] = len(deduped)
			deduped = append(deduped, entry)
		}
	}

	slices.SortFunc(deduped, func(a, b mee6ImportEntry) int {
		return cmp.Compare(a.User.ID, b.User.ID)
	})

	userIDs := make([]snowflake.ID, len(deduped))
	users := make([]models.User, len(deduped))
	members := make([]models.Member, len(deduped))
	for i, entry := range deduped {
		userIDs[i] = entry.User.ID
		users[i] = models.User{
			ID:   entry.User.ID,
			Name: entry.User.EffectiveName(),
		}
		members[i] = models.Member{
			GuildID: guildID,
			UserID:  entry.User.ID,
			XP:      entry.XP,
		}
	}

	unlock := lockMembersForSQLite(db, guildID, userIDs...)
	defer unlock()

	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&users).Error; err != nil {
			return err
		}
		return tx.Omit(clause.Associations).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "guild_id"}, {Name: "user_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"xp"}),
		}).Create(&members).Error
	})
}
