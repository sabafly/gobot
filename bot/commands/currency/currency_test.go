package currency

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
)

func createSQLiteTable(db *gorm.DB, model any) error {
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
		// If data type is time, or GORM tag defines it as datetime/timestamp, use DATETIME in SQLite
		dbType := strings.ToLower(field.TagSettings["TYPE"])
		switch {
		case field.GORMDataType == "time" || field.DataType == "time" || dbType == "datetime" || dbType == "timestamp":
			colType = "DATETIME"
		case field.GORMDataType == "int" || field.GORMDataType == "uint":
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

func TestAddPointTx_SeasonPoints(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	userID := snowflake.ID(1234)
	guildID := snowflake.ID(5678)

	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})

	// Create an active season
	activeSeason := models.CurrencySeason{
		ID:        uuid.New(),
		GuildID:   guildID,
		Name:      "Test Season",
		StartTime: time.Now().Add(-1 * time.Hour),
		EndTime:   time.Now().Add(1 * time.Hour),
		IsActive:  true,
		Criteria:  "earned",
	}
	if err := gdb.Create(&activeSeason).Error; err != nil {
		t.Fatalf("failed to create active season: %v", err)
	}

	// 1. Add positive points (increment)
	err = gdb.Transaction(func(tx *gorm.DB) error {
		return AddPointTx(tx, userID, guildID, 100)
	})
	if err != nil {
		t.Fatalf("failed to AddPointTx with positive points: %v", err)
	}

	// Verify points in GoPoint and GoPointSeasonUser
	var gp models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&gp).Error; err != nil {
		t.Fatalf("failed to get GoPoint: %v", err)
	}
	if gp.Points != 100 {
		t.Errorf("expected GoPoint points to be 100, got %d", gp.Points)
	}

	var su models.CurrencySeasonUser
	if err := gdb.Where("season_id = ? AND user_id = ?", activeSeason.ID, userID).First(&su).Error; err != nil {
		t.Fatalf("failed to get GoPointSeasonUser: %v", err)
	}
	if su.PointsEarned != 100 {
		t.Errorf("expected PointsEarned to be 100, got %d", su.PointsEarned)
	}

	// 2. Pay negative points (deduction)
	err = gdb.Transaction(func(tx *gorm.DB) error {
		return AddPointTx(tx, userID, guildID, -30)
	})
	if err != nil {
		t.Fatalf("failed to AddPointTx with negative points: %v", err)
	}

	// Verify points in GoPoint (should be 70) and GoPointSeasonUser (should be 70: 100 - 30)
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&gp).Error; err != nil {
		t.Fatalf("failed to get GoPoint: %v", err)
	}
	if gp.Points != 70 {
		t.Errorf("expected GoPoint points to be 70, got %d", gp.Points)
	}

	if err := gdb.Where("season_id = ? AND user_id = ?", activeSeason.ID, userID).First(&su).Error; err != nil {
		t.Fatalf("failed to get GoPointSeasonUser: %v", err)
	}
	if su.PointsEarned != 70 {
		t.Errorf("expected PointsEarned to be 70, got %d", su.PointsEarned)
	}
}

func TestProcessBackgroundTasks_ExpiredScheduledSeason(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}, &models.CurrencyTaxConfig{}, &models.CurrencyPendingTax{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	ctx := context.Background()
	dbWrapper := &database.DB{DB: gdb}
	c := components.New(ctx, components.Config{}, dbWrapper)

	guildID := snowflake.ID(5678)
	_ = gdb.Create(&models.Guild{ID: guildID})

	// Create a scheduled season that expired before activation
	expiredSeason := models.CurrencySeason{
		ID:         uuid.New(),
		GuildID:    guildID,
		Name:       "Expired Scheduled Season",
		StartTime:  time.Now().Add(-2 * time.Hour),
		EndTime:    time.Now().Add(-1 * time.Hour),
		IsActive:   false,
		HasAwarded: false,
		Criteria:   "earned",
	}
	if err := gdb.Create(&expiredSeason).Error; err != nil {
		t.Fatalf("failed to create expired scheduled season: %v", err)
	}

	if err := ProcessBackgroundTasks(c, nil); err != nil {
		t.Fatalf("ProcessBackgroundTasks failed: %v", err)
	}

	var s models.CurrencySeason
	if err := gdb.Where("id = ?", expiredSeason.ID).First(&s).Error; err != nil {
		t.Fatalf("failed to fetch season: %v", err)
	}
	if s.IsActive {
		t.Errorf("expected IsActive to be false, got true")
	}
	if !s.HasAwarded {
		t.Errorf("expected HasAwarded to be true for expired scheduled season, got false")
	}
}

func TestProcessBackgroundTasks_StartScheduledSeason_WithActiveSeason(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}, &models.CurrencyTaxConfig{}, &models.CurrencyPendingTax{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	ctx := context.Background()
	dbWrapper := &database.DB{DB: gdb}
	c := components.New(ctx, components.Config{}, dbWrapper)

	guildID := snowflake.ID(5678)
	_ = gdb.Create(&models.Guild{ID: guildID})

	// Create an existing active season
	oldSeason := models.CurrencySeason{
		ID:         uuid.New(),
		GuildID:    guildID,
		Name:       "Old Active Season",
		StartTime:  time.Now().Add(-2 * time.Hour),
		EndTime:    time.Now().Add(2 * time.Hour),
		IsActive:   true,
		HasAwarded: false,
		Criteria:   "earned",
	}
	_ = gdb.Create(&oldSeason)

	// Create a new scheduled season ready to start
	newScheduled := models.CurrencySeason{
		ID:         uuid.New(),
		GuildID:    guildID,
		Name:       "New Scheduled Season",
		StartTime:  time.Now().Add(-10 * time.Minute),
		EndTime:    time.Now().Add(2 * time.Hour),
		IsActive:   false,
		HasAwarded: false,
		Criteria:   "earned",
	}
	_ = gdb.Create(&newScheduled)

	if err := ProcessBackgroundTasks(c, nil); err != nil {
		t.Fatalf("ProcessBackgroundTasks failed: %v", err)
	}

	var fetchedOld models.CurrencySeason
	if err := gdb.Where("id = ?", oldSeason.ID).First(&fetchedOld).Error; err != nil {
		t.Fatalf("failed to fetch old season: %v", err)
	}
	if fetchedOld.IsActive {
		t.Errorf("expected old season IsActive to be false, got true")
	}
	if !fetchedOld.HasAwarded {
		t.Errorf("expected old season HasAwarded to be true after being replaced, got false")
	}

	var fetchedNew models.CurrencySeason
	if err := gdb.Where("id = ?", newScheduled.ID).First(&fetchedNew).Error; err != nil {
		t.Fatalf("failed to fetch new season: %v", err)
	}
	if !fetchedNew.IsActive {
		t.Errorf("expected new season IsActive to be true, got false")
	}
}

func TestCloseSeason_DuplicateUserRecord(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	userID := snowflake.ID(1234)
	guildID := snowflake.ID(5678)
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 500})

	season := models.CurrencySeason{
		ID:         uuid.New(),
		GuildID:    guildID,
		Name:       "Final Criteria Season",
		StartTime:  time.Now().Add(-2 * time.Hour),
		EndTime:    time.Now().Add(-1 * time.Hour),
		IsActive:   true,
		HasAwarded: false,
		Criteria:   "final",
	}
	_ = gdb.Create(&season)

	// Pre-create GoPointSeasonUser record (simulating points added during season)
	existingSU := models.CurrencySeasonUser{
		SeasonID:     season.ID,
		UserID:       userID,
		GuildID:      guildID,
		PointsEarned: 100,
	}
	_ = gdb.Create(&existingSU)

	// Closing season should not fail with duplicate entry error
	err = gdb.Transaction(func(tx *gorm.DB) error {
		return closeSeasonTx(tx, &season)
	})
	if err != nil {
		t.Fatalf("closeSeasonTx failed with duplicate user record: %v", err)
	}

	var fetchedSU models.CurrencySeasonUser
	if err := gdb.Where("season_id = ? AND user_id = ?", season.ID, userID).First(&fetchedSU).Error; err != nil {
		t.Fatalf("failed to fetch GoPointSeasonUser: %v", err)
	}
	if fetchedSU.PointsEarned != 500 {
		t.Errorf("expected PointsEarned to be updated to 500 for final criteria, got %d", fetchedSU.PointsEarned)
	}
}

func TestGetCurrencyName(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.Guild{}, &models.CurrencyConfig{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	ctx := context.Background()
	dbWrapper := &database.DB{DB: gdb}
	c := components.New(ctx, components.Config{}, dbWrapper)

	guildID := snowflake.ID(9999)

	// Default currency name should be GoPoint
	defaultName := GetCurrencyName(c, guildID)
	if defaultName != "GoPoint" {
		t.Errorf("expected default currency name to be GoPoint, got %s", defaultName)
	}

	// Set custom currency name
	cfg := models.CurrencyConfig{
		GuildID: guildID,
		Name:    "ゴールド",
	}
	if err := gdb.Create(&cfg).Error; err != nil {
		t.Fatalf("failed to create CurrencyConfig: %v", err)
	}

	customName := GetCurrencyName(c, guildID)
	if customName != "ゴールド" {
		t.Errorf("expected custom currency name to be ゴールド, got %s", customName)
	}
}

func TestDeductPointTx_AtomicAndConcurrent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "currency_concurrent.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	userID := snowflake.ID(12345)
	guildID := snowflake.ID(67890)
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 500})

	// Deducting more than balance returns ErrInsufficientPoints and leaves balance untouched
	err = gdb.Transaction(func(tx *gorm.DB) error {
		return DeductPointTx(tx, userID, guildID, 501)
	})
	if !errors.Is(err, ErrInsufficientPoints) {
		t.Fatalf("expected ErrInsufficientPoints, got %v", err)
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to query currency: %v", err)
	}
	if cur.Points != 500 {
		t.Fatalf("expected balance 500 after failed debit, got %d", cur.Points)
	}

	// Concurrent debits of 300 from a 500 balance: at most 1 succeeds, balance never negative
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	succeeded := 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			txErr := gdb.Transaction(func(tx *gorm.DB) error {
				return DeductPointTx(tx, userID, guildID, 300)
			})
			if txErr == nil {
				mu.Lock()
				succeeded++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()

	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to query currency: %v", err)
	}
	if succeeded != 1 {
		t.Errorf("expected exactly 1 debit to succeed, got %d", succeeded)
	}
	if cur.Points != 200 {
		t.Errorf("expected remaining balance 200, got %d", cur.Points)
	}
}
