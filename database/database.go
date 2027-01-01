package database

import (
	"context"
	"errors"
	"log/slog"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
)

func NewDB(dsn string) (*DB, error) {
	db, err := gorm.Open(mysql.Open(dsn))
	if err != nil {
		return nil, err
	}

	// Set up the database connection pool
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}

	// Set connection pool settings
	sqlDB.SetMaxIdleConns(10)
	sqlDB.SetMaxOpenConns(100)

	// auto migrate models
	migrateModels := append([]any{
		&models.User{},
		&models.Guild{},
		&models.Currency{},
		&models.CurrencyConfig{},
		&models.BetSession{},
		&models.BetSessionOption{},
		&models.BetWager{},
		&models.Member{},
		&models.RolePanel{},
		&models.RolePanelEdit{},
		&models.RolePanelPlaced{},
		&models.MessagePin{},
		&models.MessageRemind{},
		&models.BumpSchedule{},
		&models.WordSuffix{},
		&models.FXPosition{},
		&models.FXOrder{},
		&models.ChinchiroSession{},
		&models.ChinchiroPlayer{},
		&models.CurrencyTaxConfig{},
		&models.CurrencyPendingTax{},
		&models.CurrencySeason{},
		&models.CurrencySeasonUser{},
		&models.AdminSession{},
		&models.AdminAuditLog{},
	}, gormstore.Models()...)
	if err := db.AutoMigrate(migrateModels...); err != nil {
		return nil, err
	}
	if err := gormstore.DropCrossProviderForeignKeys(db); err != nil {
		return nil, err
	}
	if err := gormstore.DropLegacyOPColumns(db); err != nil {
		return nil, err
	}

	if db.Name() == "mysql" {
		// Ensure currency_season_users.points_earned is signed (bigint(20)) instead of unsigned
		if err := db.Exec("ALTER TABLE currency_season_users MODIFY points_earned bigint(20) NOT NULL DEFAULT 0").Error; err != nil {
			slog.Error("failed to alter go_point_season_users points_earned to signed", "error", err)
		}
	}

	return &DB{DB: db}, nil
}

type DB struct {
	DB *gorm.DB
}

// LockForUpdate applies a SELECT ... FOR UPDATE row lock clause on dialects
// that support it (e.g., MySQL/MariaDB), while remaining a no-op on SQLite.
func LockForUpdate(tx *gorm.DB) *gorm.DB {
	if tx.Name() != "sqlite" {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

// GetOrCreateUser retrieves an existing user from the database or creates a new one if it doesn't exist.
// Parameters:
//   - db: The GORM database instance to use for the query
//   - userID: The Discord snowflake ID of the user
//
// Returns:
//   - *models.User: The user model (either existing or newly created)
//   - error: Any error encountered during the database operation
func GetOrCreateUser(db *gorm.DB, userID snowflake.ID) (*models.User, error) {
	user := &models.User{
		ID: userID,
	}
	if err := db.FirstOrCreate(user, models.User{ID: userID}).Error; err != nil {
		return nil, err
	}
	return user, nil
}

// GetGuild retrieves a guild from the database by its ID.
// Parameters:
//   - db: The GORM database instance to use for the query
//   - guildID: The Discord snowflake ID of the guild
//
// Returns:
//   - *models.Guild: The guild model if found
//   - error: Any error encountered during the database operation (e.g., gorm.ErrRecordNotFound if guild doesn't exist)
func GetGuild(db *gorm.DB, guildID snowflake.ID) (*models.Guild, error) {
	var guild models.Guild
	if err := db.First(&guild, "id = ?", guildID).Error; err != nil {
		return nil, err
	}
	return &guild, nil
}

// LookupGuildLocaleOverride returns the explicit gobot locale override configured for guildID,
// an empty locale when none is set or no guild row exists, or a database error if lookup fails.
func LookupGuildLocaleOverride(ctx context.Context, db *gorm.DB, guildID snowflake.ID) (discord.Locale, error) {
	if db == nil || guildID == 0 {
		return "", nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var row struct {
		LocaleOverride discord.Locale
	}
	err := db.WithContext(ctx).
		Model(&models.Guild{}).
		Select("locale_override").
		Where("id = ?", guildID).
		Take(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", err
	}
	if row.LocaleOverride == "" || row.LocaleOverride == discord.LocaleUnknown {
		return "", nil
	}
	return row.LocaleOverride, nil
}

// GetGuildLocaleOverride returns the explicit gobot locale override configured for guildID,
// or an empty locale when none is set.
func GetGuildLocaleOverride(ctx context.Context, db *gorm.DB, guildID snowflake.ID) discord.Locale {
	loc, err := LookupGuildLocaleOverride(ctx, db, guildID)
	if err != nil {
		return ""
	}
	return loc
}

// LookupGuildLocale returns the stored fallback locale column for guildID,
// an empty locale when none is set or no guild row exists, or a database error if lookup fails.
func LookupGuildLocale(ctx context.Context, db *gorm.DB, guildID snowflake.ID) (discord.Locale, error) {
	if db == nil || guildID == 0 {
		return "", nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var row struct {
		Locale discord.Locale
	}
	err := db.WithContext(ctx).
		Model(&models.Guild{}).
		Select("locale").
		Where("id = ?", guildID).
		Take(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", err
	}
	if row.Locale == "" || row.Locale == discord.LocaleUnknown {
		return "", nil
	}
	return row.Locale, nil
}
