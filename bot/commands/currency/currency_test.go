package currency

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/mysql"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/xppoint"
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

	// 2. Deduct points using DeductPointTx
	err = gdb.Transaction(func(tx *gorm.DB) error {
		return DeductPointTx(tx, userID, guildID, 30)
	})
	if err != nil {
		t.Fatalf("failed to DeductPointTx: %v", err)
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

func TestAddCurrencyTx_RejectsNegativePoints(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	comp := components.New(context.Background(), components.Config{}, dbWrapper)

	guildID := snowflake.ID(5678)
	existingUserID := snowflake.ID(1234)
	missingUserID := snowflake.ID(4321)

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: existingUserID})
	_ = gdb.Create(&models.Currency{UserID: existingUserID, GuildID: guildID, Points: 50})

	activeSeason := models.CurrencySeason{
		ID:        uuid.New(),
		GuildID:   guildID,
		Name:      "Negative Guard Season",
		StartTime: time.Now().Add(-1 * time.Hour),
		EndTime:   time.Now().Add(1 * time.Hour),
		IsActive:  true,
		Criteria:  "earned",
	}
	if err := gdb.Create(&activeSeason).Error; err != nil {
		t.Fatalf("failed to create active season: %v", err)
	}

	// Reject negative delta for existing user via AddCurrencyTx and AddPointTx
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		return AddCurrencyTx(tx, existingUserID, guildID, -10)
	}); err == nil {
		t.Fatal("expected AddCurrencyTx(-10) to return an error, got nil")
	}
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		return AddPointTx(tx, existingUserID, guildID, -1)
	}); err == nil {
		t.Fatal("expected AddPointTx(-1) to return an error, got nil")
	}

	// Reject negative delta via AddCurrency and AddPoint
	if err := AddCurrency(comp, existingUserID, guildID, -5); err == nil {
		t.Fatal("expected AddCurrency(-5) to return an error, got nil")
	}
	if err := AddPoint(comp, existingUserID, guildID, -5); err == nil {
		t.Fatal("expected AddPoint(-5) to return an error, got nil")
	}

	// Existing balance must remain untouched
	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", existingUserID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to fetch existing currency: %v", err)
	}
	if cur.Points != 50 {
		t.Errorf("expected balance to remain 50, got %d", cur.Points)
	}

	// Reject negative delta for user without a currency row (must not insert negative row)
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		return AddCurrencyTx(tx, missingUserID, guildID, -25)
	}); err == nil {
		t.Fatal("expected AddCurrencyTx(-25) for missing user to return an error, got nil")
	}
	var count int64
	if err := gdb.Model(&models.Currency{}).Where("user_id = ? AND guild_id = ?", missingUserID, guildID).Count(&count).Error; err != nil {
		t.Fatalf("failed to count missing user currency rows: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 currency rows for missing user, got %d", count)
	}

	// Active season user table must remain untouched
	var seasonCount int64
	if err := gdb.Model(&models.CurrencySeasonUser{}).Where("season_id = ?", activeSeason.ID).Count(&seasonCount).Error; err != nil {
		t.Fatalf("failed to count season user rows: %v", err)
	}
	if seasonCount != 0 {
		t.Errorf("expected 0 season user rows, got %d", seasonCount)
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func memberJSON(t testing.TB, userID snowflake.ID, username string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"user": map[string]any{
			"id":       userID.String(),
			"username": username,
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal member JSON: %v", err)
	}
	return string(b)
}

func parseMemberUserIDFromPath(path string) (snowflake.ID, error) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 {
		return 0, fmt.Errorf("empty path")
	}
	id, err := strconv.ParseUint(parts[len(parts)-1], 10, 64)
	if err != nil {
		return 0, err
	}
	return snowflake.ID(id), nil
}

var loadTestLocalesOnce sync.Once

func ensureTestLocalesLoaded(tb testing.TB) {
	tb.Helper()
	var loadErr error
	loadTestLocalesOnce.Do(func() {
		loadErr = i18n.LoadLocales(filepath.Join("..", "..", "..", "locales"))
	})
	if loadErr != nil {
		tb.Fatalf("failed to load locales: %v", loadErr)
	}
}

type noopRateLimiter struct{}

func (noopRateLimiter) MaxRetries() int                                     { return 0 }
func (noopRateLimiter) Close(context.Context)                               {}
func (noopRateLimiter) Reset()                                              {}
func (noopRateLimiter) Wait(context.Context, *rest.CompiledEndpoint) error  { return nil }
func (noopRateLimiter) Unlock(*rest.CompiledEndpoint, *http.Response) error { return nil }

func setupRankingTestDB(tb testing.TB, guildID snowflake.ID, entries []models.Currency) *components.Components {
	tb.Helper()
	ensureTestLocalesLoaded(tb)
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		tb.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, ddl := range []string{
		"CREATE TABLE `guilds` (`id` INTEGER PRIMARY KEY, `name` TEXT)",
		"CREATE TABLE `currencies` (`user_id` INTEGER, `guild_id` INTEGER, `points` INTEGER, PRIMARY KEY (`user_id`, `guild_id`))",
		"CREATE TABLE `currency_configs` (`guild_id` INTEGER PRIMARY KEY, `name` TEXT)",
	} {
		if err := gdb.Exec(ddl).Error; err != nil {
			tb.Fatalf("failed to create table: %v", err)
		}
	}
	if err := gdb.Exec("INSERT INTO `guilds` (`id`, `name`) VALUES (?, ?)", guildID, "TestGuild").Error; err != nil {
		tb.Fatalf("failed to insert guild: %v", err)
	}
	for _, e := range entries {
		if err := gdb.Exec("INSERT INTO `currencies` (`user_id`, `guild_id`, `points`) VALUES (?, ?, ?)", e.UserID, e.GuildID, e.Points).Error; err != nil {
			tb.Fatalf("failed to insert currency entry: %v", err)
		}
	}
	return components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
}

func newRankingMockClient(caches cache.Caches, rt http.RoundTripper) *bot.Client {
	httpClient := &http.Client{Transport: rt}
	return &bot.Client{
		ApplicationID: snowflake.ID(999000),
		Caches:        caches,
		Rest:          rest.New(rest.NewClient("Bot test-token", rest.WithHTTPClient(httpClient), rest.WithRateLimiter(noopRateLimiter{}))),
	}
}

func TestInGuildRanking_CacheHits(t *testing.T) {
	guildID := snowflake.ID(1000)
	u1, u2 := snowflake.ID(101), snowflake.ID(102)
	c := setupRankingTestDB(t, guildID, []models.Currency{
		{UserID: u1, GuildID: guildID, Points: 500},
		{UserID: u2, GuildID: guildID, Points: 200},
	})

	var restCalls atomic.Int32
	caches := cache.New(cache.WithCaches(cache.FlagsAll))
	caches.AddMember(discord.Member{GuildID: guildID, User: discord.User{ID: u1, Username: "Alice"}})
	caches.AddMember(discord.Member{GuildID: guildID, User: discord.User{ID: u2, Username: "Bob"}})

	client := newRankingMockClient(caches, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		restCalls.Add(1)
		return jsonHTTPResponse(http.StatusInternalServerError, `{}`), nil
	}))

	got, err := inGuildRanking(c, discord.LocaleJapanese, client, guildID, 10, 0, &u2)
	if err != nil {
		t.Fatalf("inGuildRanking failed: %v", err)
	}
	if restCalls.Load() != 0 {
		t.Fatalf("expected 0 REST calls on full cache hit, got %d", restCalls.Load())
	}

	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 ranking lines, got %d: %q", len(lines), got)
	}
	if !strings.Contains(lines[0], "**Alice**") || !strings.Contains(lines[0], "500") {
		t.Errorf("unexpected rank 1 line: %q", lines[0])
	}
	if !strings.Contains(lines[1], "**Bob**") || !strings.Contains(lines[1], "200") || !strings.Contains(lines[1], "<<あなた>>") {
		t.Errorf("unexpected rank 2 line: %q", lines[1])
	}
}

func TestInGuildRanking_BoundedParallelCacheMisses(t *testing.T) {
	guildID := snowflake.ID(2000)
	const total = 12
	entries := make([]models.Currency, total)
	for i := range total {
		entries[i] = models.Currency{
			UserID:  snowflake.ID(2000 + i + 1),
			GuildID: guildID,
			Points:  int64((total - i) * 100),
		}
	}
	c := setupRankingTestDB(t, guildID, entries)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var restCalls atomic.Int32

	caches := cache.New(cache.WithCaches(cache.FlagsAll))
	client := newRankingMockClient(caches, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		restCalls.Add(1)
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)

		uid, err := parseMemberUserIDFromPath(req.URL.Path)
		if err != nil {
			return jsonHTTPResponse(http.StatusBadRequest, `{}`), nil
		}
		return jsonHTTPResponse(http.StatusOK, memberJSON(t, uid, fmt.Sprintf("User%d", uid))), nil
	}))

	got, err := inGuildRanking(c, discord.LocaleJapanese, client, guildID, total, 0, nil)
	if err != nil {
		t.Fatalf("inGuildRanking failed: %v", err)
	}
	if restCalls.Load() != total {
		t.Fatalf("expected %d REST calls, got %d", total, restCalls.Load())
	}
	if maxInFlight.Load() > rankingMemberFetchConcurrency {
		t.Fatalf("expected max concurrency <= %d, got %d", rankingMemberFetchConcurrency, maxInFlight.Load())
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected parallel execution (max concurrency >= 2), got %d", maxInFlight.Load())
	}

	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != total {
		t.Fatalf("expected %d lines, got %d", total, len(lines))
	}
	for i, e := range entries {
		wantName := fmt.Sprintf("**User%d**", e.UserID)
		if !strings.Contains(lines[i], wantName) {
			t.Errorf("line %d: expected %q in %q", i, wantName, lines[i])
		}
	}
}

func TestInGuildRanking_WriteThroughCache(t *testing.T) {
	guildID := snowflake.ID(3000)
	entries := []models.Currency{
		{UserID: snowflake.ID(301), GuildID: guildID, Points: 300},
		{UserID: snowflake.ID(302), GuildID: guildID, Points: 200},
		{UserID: snowflake.ID(303), GuildID: guildID, Points: 100},
	}
	c := setupRankingTestDB(t, guildID, entries)

	var restCalls atomic.Int32
	caches := cache.New(cache.WithCaches(cache.FlagsAll))
	client := newRankingMockClient(caches, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		restCalls.Add(1)
		uid, err := parseMemberUserIDFromPath(req.URL.Path)
		if err != nil {
			return jsonHTTPResponse(http.StatusBadRequest, `{}`), nil
		}
		return jsonHTTPResponse(http.StatusOK, memberJSON(t, uid, fmt.Sprintf("Cached%d", uid))), nil
	}))

	first, err := inGuildRanking(c, discord.LocaleJapanese, client, guildID, 10, 0, nil)
	if err != nil {
		t.Fatalf("first inGuildRanking failed: %v", err)
	}
	if restCalls.Load() != 3 {
		t.Fatalf("expected 3 REST calls on cold cache, got %d", restCalls.Load())
	}

	second, err := inGuildRanking(c, discord.LocaleJapanese, client, guildID, 10, 0, nil)
	if err != nil {
		t.Fatalf("second inGuildRanking failed: %v", err)
	}
	if restCalls.Load() != 3 {
		t.Fatalf("expected 0 additional REST calls on warm cache, total calls=%d", restCalls.Load())
	}
	if first != second {
		t.Fatalf("expected identical output after cache warm-up:\nfirst:\n%s\nsecond:\n%s", first, second)
	}
}

func TestInGuildRanking_PartialRestErrors(t *testing.T) {
	guildID := snowflake.ID(4000)
	uOK := snowflake.ID(401)
	uFail := snowflake.ID(402)
	uCached := snowflake.ID(403)
	c := setupRankingTestDB(t, guildID, []models.Currency{
		{UserID: uOK, GuildID: guildID, Points: 900},
		{UserID: uFail, GuildID: guildID, Points: 600},
		{UserID: uCached, GuildID: guildID, Points: 300},
	})

	caches := cache.New(cache.WithCaches(cache.FlagsAll))
	caches.AddMember(discord.Member{GuildID: guildID, User: discord.User{ID: uCached, Username: "FromCache"}})

	client := newRankingMockClient(caches, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		uid, err := parseMemberUserIDFromPath(req.URL.Path)
		if err != nil {
			return jsonHTTPResponse(http.StatusBadRequest, `{}`), nil
		}
		if uid == uFail {
			return jsonHTTPResponse(http.StatusNotFound, `{"message":"Unknown Member","code":10007}`), nil
		}
		return jsonHTTPResponse(http.StatusOK, memberJSON(t, uid, "FromRest")), nil
	}))

	got, err := inGuildRanking(c, discord.LocaleJapanese, client, guildID, 10, 0, nil)
	if err != nil {
		t.Fatalf("inGuildRanking failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d: %q", len(lines), got)
	}
	if !strings.Contains(lines[0], "**FromRest**") {
		t.Errorf("expected rank 1 to use REST EffectiveName, got %q", lines[0])
	}
	if !strings.Contains(lines[1], fmt.Sprintf("<@%d>", uFail)) {
		t.Errorf("expected rank 2 to fall back to mention <@%d>, got %q", uFail, lines[1])
	}
	if !strings.Contains(lines[2], "**FromCache**") {
		t.Errorf("expected rank 3 to use cached EffectiveName, got %q", lines[2])
	}
}

func TestInGuildRanking_NilCaches(t *testing.T) {
	guildID := snowflake.ID(5000)
	u1, u2 := snowflake.ID(501), snowflake.ID(502)
	c := setupRankingTestDB(t, guildID, []models.Currency{
		{UserID: u1, GuildID: guildID, Points: 400},
		{UserID: u2, GuildID: guildID, Points: 100},
	})

	var restCalls atomic.Int32
	client := newRankingMockClient(nil, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		restCalls.Add(1)
		uid, err := parseMemberUserIDFromPath(req.URL.Path)
		if err != nil {
			return jsonHTTPResponse(http.StatusBadRequest, `{}`), nil
		}
		return jsonHTTPResponse(http.StatusOK, memberJSON(t, uid, fmt.Sprintf("NoCache%d", uid))), nil
	}))

	got, err := inGuildRanking(c, discord.LocaleJapanese, client, guildID, 10, 0, nil)
	if err != nil {
		t.Fatalf("inGuildRanking failed with nil caches: %v", err)
	}
	if restCalls.Load() != 2 {
		t.Fatalf("expected 2 REST calls with nil caches, got %d", restCalls.Load())
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d: %q", len(lines), got)
	}
	if !strings.Contains(lines[0], "**NoCache501**") || !strings.Contains(lines[1], "**NoCache502**") {
		t.Errorf("unexpected output with nil caches: %q", got)
	}
}

func TestInGuildRanking_OutOfOrderResponsesPreserveRankOrder(t *testing.T) {
	guildID := snowflake.ID(6000)
	entries := []models.Currency{
		{UserID: snowflake.ID(601), GuildID: guildID, Points: 500},
		{UserID: snowflake.ID(602), GuildID: guildID, Points: 400},
		{UserID: snowflake.ID(603), GuildID: guildID, Points: 300},
		{UserID: snowflake.ID(604), GuildID: guildID, Points: 200},
		{UserID: snowflake.ID(605), GuildID: guildID, Points: 100},
	}
	c := setupRankingTestDB(t, guildID, entries)

	delays := map[snowflake.ID]time.Duration{
		601: 50 * time.Millisecond,
		602: 40 * time.Millisecond,
		603: 30 * time.Millisecond,
		604: 20 * time.Millisecond,
		605: 5 * time.Millisecond,
	}

	caches := cache.New(cache.WithCaches(cache.FlagsAll))
	client := newRankingMockClient(caches, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		uid, err := parseMemberUserIDFromPath(req.URL.Path)
		if err != nil {
			return jsonHTTPResponse(http.StatusBadRequest, `{}`), nil
		}
		time.Sleep(delays[uid])
		return jsonHTTPResponse(http.StatusOK, memberJSON(t, uid, fmt.Sprintf("RankUser%d", uid))), nil
	}))

	got, err := inGuildRanking(c, discord.LocaleJapanese, client, guildID, 10, 0, nil)
	if err != nil {
		t.Fatalf("inGuildRanking failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != len(entries) {
		t.Fatalf("expected %d lines, got %d: %q", len(entries), len(lines), got)
	}
	for i, e := range entries {
		wantName := fmt.Sprintf("**RankUser%d**", e.UserID)
		if !strings.Contains(lines[i], wantName) {
			t.Errorf("row %d out of order: expected %q in %q", i, wantName, lines[i])
		}
	}
}

func BenchmarkInGuildRanking(b *testing.B) {
	guildID := snowflake.ID(7000)
	const total = 10
	const restLatency = 5 * time.Millisecond

	entries := make([]models.Currency, total)
	userIDs := make([]snowflake.ID, total)
	for i := range total {
		uid := snowflake.ID(7000 + i + 1)
		userIDs[i] = uid
		entries[i] = models.Currency{
			UserID:  uid,
			GuildID: guildID,
			Points:  int64((total - i) * 100),
		}
	}
	c := setupRankingTestDB(b, guildID, entries)

	newBenchTransport := func(counter *atomic.Int64) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			counter.Add(1)
			time.Sleep(restLatency)
			uid, err := parseMemberUserIDFromPath(req.URL.Path)
			if err != nil {
				return jsonHTTPResponse(http.StatusBadRequest, `{}`), nil
			}
			return jsonHTTPResponse(http.StatusOK, memberJSON(b, uid, fmt.Sprintf("BenchUser%d", uid))), nil
		})
	}

	b.Run("SequentialBaseline", func(b *testing.B) {
		var restCalls atomic.Int64
		client := newRankingMockClient(nil, newBenchTransport(&restCalls))
		b.ResetTimer()
		for range b.N {
			for _, uid := range userIDs {
				if _, err := client.Rest.GetMember(guildID, uid); err != nil {
					b.Fatalf("GetMember failed: %v", err)
				}
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(restCalls.Load())/float64(b.N), "rest-calls/op")
	})

	b.Run("CacheFirstParallel_Cold", func(b *testing.B) {
		var restCalls atomic.Int64
		rt := newBenchTransport(&restCalls)
		b.ResetTimer()
		for range b.N {
			client := newRankingMockClient(cache.New(cache.WithCaches(cache.FlagsAll)), rt)
			if _, err := inGuildRanking(c, discord.LocaleJapanese, client, guildID, total, 0, nil); err != nil {
				b.Fatalf("inGuildRanking failed: %v", err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(restCalls.Load())/float64(b.N), "rest-calls/op")
	})

	b.Run("CacheFirstParallel_Warm", func(b *testing.B) {
		var restCalls atomic.Int64
		client := newRankingMockClient(cache.New(cache.WithCaches(cache.FlagsAll)), newBenchTransport(&restCalls))
		if _, err := inGuildRanking(c, discord.LocaleJapanese, client, guildID, total, 0, nil); err != nil {
			b.Fatalf("warm-up inGuildRanking failed: %v", err)
		}
		restCalls.Store(0)
		b.ResetTimer()
		for range b.N {
			if _, err := inGuildRanking(c, discord.LocaleJapanese, client, guildID, total, 0, nil); err != nil {
				b.Fatalf("inGuildRanking failed: %v", err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(restCalls.Load())/float64(b.N), "rest-calls/op")
	})
}

func setupGiveCurrencyTestDB(t *testing.T) (*components.Components, *gorm.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "give_currency.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return comp, gdb
}

func TestGiveCurrency_Validation(t *testing.T) {
	comp, gdb := setupGiveCurrencyTestDB(t)

	guildID := snowflake.ID(9001)
	senderID := snowflake.ID(1001)
	targetID := snowflake.ID(1002)
	emptySenderID := snowflake.ID(1003)

	if err := gdb.Create(&models.Guild{ID: guildID}).Error; err != nil {
		t.Fatalf("failed to seed guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: senderID}).Error; err != nil {
		t.Fatalf("failed to seed sender: %v", err)
	}
	if err := gdb.Create(&models.User{ID: targetID}).Error; err != nil {
		t.Fatalf("failed to seed target: %v", err)
	}
	if err := gdb.Create(&models.Currency{UserID: senderID, GuildID: guildID, Points: 50}).Error; err != nil {
		t.Fatalf("failed to seed sender currency: %v", err)
	}
	if err := gdb.Create(&models.Currency{UserID: targetID, GuildID: guildID, Points: 10}).Error; err != nil {
		t.Fatalf("failed to seed target currency: %v", err)
	}

	if err := GiveCurrency(comp, senderID, targetID, guildID, 0); err == nil {
		t.Fatal("expected error for zero transfer amount, got nil")
	}
	if err := GiveCurrency(comp, senderID, targetID, guildID, -10); err == nil {
		t.Fatal("expected error for negative transfer amount, got nil")
	}
	if err := GivePoint(comp, senderID, targetID, guildID, -1); err == nil {
		t.Fatal("expected error for negative transfer amount via GivePoint, got nil")
	}
	if err := GiveCurrency(comp, senderID, senderID, guildID, 10); err == nil {
		t.Fatal("expected error for self-transfer, got nil")
	}
	if err := GiveCurrency(comp, senderID, targetID, guildID, 51); err == nil {
		t.Fatal("expected error for insufficient points, got nil")
	} else if !strings.Contains(err.Error(), "not enough points to give") {
		t.Errorf("expected insufficient points error message, got %q", err.Error())
	}
	if err := GiveCurrency(comp, emptySenderID, targetID, guildID, 1); err == nil {
		t.Fatal("expected error when sender has no currency row, got nil")
	} else if !strings.Contains(err.Error(), "not enough points to give") {
		t.Errorf("expected insufficient points error message, got %q", err.Error())
	}

	var senderCur, targetCur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", senderID, guildID).First(&senderCur).Error; err != nil {
		t.Fatalf("failed to query sender currency: %v", err)
	}
	if err := gdb.Where("user_id = ? AND guild_id = ?", targetID, guildID).First(&targetCur).Error; err != nil {
		t.Fatalf("failed to query target currency: %v", err)
	}
	if senderCur.Points != 50 || targetCur.Points != 10 {
		t.Fatalf("expected balances unchanged (50, 10), got (%d, %d)", senderCur.Points, targetCur.Points)
	}
}

func TestGiveCurrency_SuccessAndNoSeasonPoints(t *testing.T) {
	comp, gdb := setupGiveCurrencyTestDB(t)

	guildID := snowflake.ID(9002)
	senderID := snowflake.ID(2001)
	targetID := snowflake.ID(2002)

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: senderID})
	_ = gdb.Create(&models.Currency{UserID: senderID, GuildID: guildID, Points: 100})

	activeSeason := models.CurrencySeason{
		ID:        uuid.New(),
		GuildID:   guildID,
		Name:      "Active Season",
		StartTime: time.Now().Add(-1 * time.Hour),
		EndTime:   time.Now().Add(1 * time.Hour),
		IsActive:  true,
		Criteria:  "earned",
	}
	if err := gdb.Create(&activeSeason).Error; err != nil {
		t.Fatalf("failed to create active season: %v", err)
	}

	// First transfer creates recipient Currency row
	if err := GiveCurrency(comp, senderID, targetID, guildID, 40); err != nil {
		t.Fatalf("first GiveCurrency failed: %v", err)
	}
	// Second transfer updates existing recipient Currency row
	if err := GiveCurrency(comp, senderID, targetID, guildID, 25); err != nil {
		t.Fatalf("second GiveCurrency failed: %v", err)
	}

	var senderCur, targetCur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", senderID, guildID).First(&senderCur).Error; err != nil {
		t.Fatalf("failed to query sender currency: %v", err)
	}
	if err := gdb.Where("user_id = ? AND guild_id = ?", targetID, guildID).First(&targetCur).Error; err != nil {
		t.Fatalf("failed to query target currency: %v", err)
	}
	if senderCur.Points != 35 {
		t.Errorf("expected sender balance 35, got %d", senderCur.Points)
	}
	if targetCur.Points != 65 {
		t.Errorf("expected target balance 65, got %d", targetCur.Points)
	}

	var seasonUsers []models.CurrencySeasonUser
	if err := gdb.Where("season_id = ?", activeSeason.ID).Find(&seasonUsers).Error; err != nil {
		t.Fatalf("failed to query season users: %v", err)
	}
	if len(seasonUsers) != 0 {
		t.Errorf("expected peer transfers not to modify season points, got %+v", seasonUsers)
	}
}

func TestGiveCurrency_AtomicRollbackOnCreditFailure(t *testing.T) {
	t.Run("NewRecipientInsertFails", func(t *testing.T) {
		comp, gdb := setupGiveCurrencyTestDB(t)

		guildID := snowflake.ID(9003)
		senderID := snowflake.ID(3001)
		targetID := snowflake.ID(3002)

		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.User{ID: senderID})
		_ = gdb.Create(&models.User{ID: targetID})
		_ = gdb.Create(&models.Currency{UserID: senderID, GuildID: guildID, Points: 100})

		triggerSQL := fmt.Sprintf(`
			CREATE TRIGGER fail_recipient_insert
			BEFORE INSERT ON currencies
			WHEN NEW.user_id = %d
			BEGIN
				SELECT RAISE(ABORT, 'simulated recipient insert failure');
			END;
		`, targetID)
		if err := gdb.Exec(triggerSQL).Error; err != nil {
			t.Fatalf("failed to create trigger: %v", err)
		}

		if err := GiveCurrency(comp, senderID, targetID, guildID, 40); err == nil {
			t.Fatal("expected error when recipient insert fails, got nil")
		}

		var senderCur models.Currency
		if err := gdb.Where("user_id = ? AND guild_id = ?", senderID, guildID).First(&senderCur).Error; err != nil {
			t.Fatalf("failed to query sender currency: %v", err)
		}
		if senderCur.Points != 100 {
			t.Errorf("expected sender balance to roll back to 100, got %d", senderCur.Points)
		}

		var targetCount int64
		if err := gdb.Model(&models.Currency{}).Where("user_id = ? AND guild_id = ?", targetID, guildID).Count(&targetCount).Error; err != nil {
			t.Fatalf("failed to count target currency: %v", err)
		}
		if targetCount != 0 {
			t.Errorf("expected no target currency row after rollback, got %d", targetCount)
		}
	})

	t.Run("ExistingRecipientUpdateFails", func(t *testing.T) {
		comp, gdb := setupGiveCurrencyTestDB(t)

		guildID := snowflake.ID(9004)
		senderID := snowflake.ID(3003)
		targetID := snowflake.ID(3004)

		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.User{ID: senderID})
		_ = gdb.Create(&models.User{ID: targetID})
		_ = gdb.Create(&models.Currency{UserID: senderID, GuildID: guildID, Points: 100})
		_ = gdb.Create(&models.Currency{UserID: targetID, GuildID: guildID, Points: 20})

		triggerSQL := fmt.Sprintf(`
			CREATE TRIGGER fail_recipient_update
			BEFORE UPDATE ON currencies
			WHEN NEW.user_id = %d
			BEGIN
				SELECT RAISE(ABORT, 'simulated recipient update failure');
			END;
		`, targetID)
		if err := gdb.Exec(triggerSQL).Error; err != nil {
			t.Fatalf("failed to create trigger: %v", err)
		}

		if err := GiveCurrency(comp, senderID, targetID, guildID, 40); err == nil {
			t.Fatal("expected error when recipient update fails, got nil")
		}

		var senderCur, targetCur models.Currency
		if err := gdb.Where("user_id = ? AND guild_id = ?", senderID, guildID).First(&senderCur).Error; err != nil {
			t.Fatalf("failed to query sender currency: %v", err)
		}
		if err := gdb.Where("user_id = ? AND guild_id = ?", targetID, guildID).First(&targetCur).Error; err != nil {
			t.Fatalf("failed to query target currency: %v", err)
		}
		if senderCur.Points != 100 {
			t.Errorf("expected sender balance to roll back to 100, got %d", senderCur.Points)
		}
		if targetCur.Points != 20 {
			t.Errorf("expected target balance to remain 20, got %d", targetCur.Points)
		}
	})
}

func TestGiveCurrency_ConcurrentDoubleSpend(t *testing.T) {
	comp, gdb := setupGiveCurrencyTestDB(t)

	guildID := snowflake.ID(9005)
	senderID := snowflake.ID(4000)
	recipientIDs := make([]snowflake.ID, 10)
	for i := range recipientIDs {
		recipientIDs[i] = snowflake.ID(4001 + i)
	}

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: senderID})
	_ = gdb.Create(&models.Currency{UserID: senderID, GuildID: guildID, Points: 100})
	for _, rid := range recipientIDs {
		_ = gdb.Create(&models.User{ID: rid})
		_ = gdb.Create(&models.Currency{UserID: rid, GuildID: guildID, Points: 0})
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var successes atomic.Int64
	for _, rid := range recipientIDs {
		wg.Add(1)
		go func(target snowflake.ID) {
			defer wg.Done()
			<-start
			if err := GiveCurrency(comp, senderID, target, guildID, 100); err == nil {
				successes.Add(1)
			}
		}(rid)
	}
	close(start)
	wg.Wait()

	if got := successes.Load(); got != 1 {
		t.Fatalf("expected exactly 1 transfer to succeed, got %d", got)
	}

	var senderCur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", senderID, guildID).First(&senderCur).Error; err != nil {
		t.Fatalf("failed to query sender currency: %v", err)
	}
	if senderCur.Points != 0 {
		t.Errorf("expected sender balance 0, got %d", senderCur.Points)
	}

	var recipientSum int64
	for _, rid := range recipientIDs {
		var cur models.Currency
		if err := gdb.Where("user_id = ? AND guild_id = ?", rid, guildID).First(&cur).Error; err != nil {
			t.Fatalf("failed to query recipient %d currency: %v", rid, err)
		}
		recipientSum += cur.Points
	}
	if recipientSum != 100 {
		t.Errorf("expected sum of recipient balances to be 100, got %d", recipientSum)
	}

	var totalGuildPoints int64
	if err := gdb.Model(&models.Currency{}).Where("guild_id = ?", guildID).Select("COALESCE(SUM(points), 0)").Scan(&totalGuildPoints).Error; err != nil {
		t.Fatalf("failed to sum guild currency: %v", err)
	}
	if totalGuildPoints != 100 {
		t.Errorf("expected total guild currency to remain 100, got %d", totalGuildPoints)
	}
}

func TestGiveCurrency_ConcurrentFirstTimeRecipient(t *testing.T) {
	comp, gdb := setupGiveCurrencyTestDB(t)

	guildID := snowflake.ID(9006)
	targetID := snowflake.ID(5000)
	senderIDs := make([]snowflake.ID, 5)
	for i := range senderIDs {
		senderIDs[i] = snowflake.ID(5001 + i)
	}

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: targetID})
	for _, sid := range senderIDs {
		_ = gdb.Create(&models.User{ID: sid})
		_ = gdb.Create(&models.Currency{UserID: sid, GuildID: guildID, Points: 100})
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var successes atomic.Int64
	errs := make(chan error, len(senderIDs))
	for _, sid := range senderIDs {
		wg.Add(1)
		go func(sender snowflake.ID) {
			defer wg.Done()
			<-start
			if err := GiveCurrency(comp, sender, targetID, guildID, 40); err != nil {
				errs <- err
				return
			}
			successes.Add(1)
		}(sid)
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("unexpected error during concurrent first-time recipient credit: %v", err)
	}
	if got := successes.Load(); got != int64(len(senderIDs)) {
		t.Fatalf("expected %d successful transfers, got %d", len(senderIDs), got)
	}

	var targetCur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", targetID, guildID).First(&targetCur).Error; err != nil {
		t.Fatalf("failed to query target currency: %v", err)
	}
	if targetCur.Points != 200 {
		t.Errorf("expected target balance 200, got %d", targetCur.Points)
	}
}

type sqlCounterLogger struct {
	mu      sync.Mutex
	queries []string
}

func (l *sqlCounterLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *sqlCounterLogger) Info(context.Context, string, ...any)     {}
func (l *sqlCounterLogger) Warn(context.Context, string, ...any)     {}
func (l *sqlCounterLogger) Error(context.Context, string, ...any)    {}
func (l *sqlCounterLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sqlStr, _ := fc()
	l.mu.Lock()
	l.queries = append(l.queries, sqlStr)
	l.mu.Unlock()
}

func (l *sqlCounterLogger) reset() {
	l.mu.Lock()
	l.queries = nil
	l.mu.Unlock()
}

func (l *sqlCounterLogger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.queries)
}

func (l *sqlCounterLogger) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.queries))
	copy(out, l.queries)
	return out
}

func setupCountingSQLiteDB(t *testing.T, tableModels ...any) (*gorm.DB, *sqlCounterLogger) {
	t.Helper()
	counter := &sqlCounterLogger{}
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: counter,
	})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, m := range tableModels {
		if err := createSQLiteTable(gdb, m); err != nil {
			t.Fatalf("failed to create table for %T: %v", m, err)
		}
	}
	return gdb, counter
}

func TestDetermineGuildTaxesTx_QueryCountAndBehavior(t *testing.T) {
	t.Run("OverwriteFalse_N100", func(t *testing.T) {
		gdb, counter := setupCountingSQLiteDB(t,
			&models.Guild{},
			&models.User{},
			&models.Currency{},
			&models.CurrencyTaxConfig{},
			&models.CurrencyPendingTax{},
		)

		guildID := snowflake.ID(10001)
		now := time.Now().Truncate(time.Second)
		nextTaxTime := now.Add(7 * 24 * time.Hour)
		cfg := models.CurrencyTaxConfig{
			GuildID:      guildID,
			Rate:         10,
			IntervalDays: 7,
			NextTaxTime:  now.Add(-time.Hour),
			Enabled:      true,
			MinPoints:    500,
		}
		if err := gdb.Create(&cfg).Error; err != nil {
			t.Fatalf("seed tax config: %v", err)
		}

		// Seed 100 positive-balance users:
		// - users 1..10: points < MinPoints (exempted on determination)
		// - users 11..100: points >= MinPoints (taxable)
		// - users 11..15: already have an active pending tax (must be skipped when overwrite=false)
		// - user 101: 0 points (excluded by points > 0)
		currencies := make([]models.Currency, 0, 101)
		for i := 1; i <= 100; i++ {
			pts := int64(1000)
			if i <= 10 {
				pts = 100
			}
			currencies = append(currencies, models.Currency{
				UserID:  snowflake.ID(20000 + i),
				GuildID: guildID,
				Points:  pts,
			})
		}
		currencies = append(currencies, models.Currency{
			UserID:  snowflake.ID(20101),
			GuildID: guildID,
			Points:  0,
		})
		if err := gdb.CreateInBatches(&currencies, 100).Error; err != nil {
			t.Fatalf("seed currencies: %v", err)
		}

		existingIDs := make(map[snowflake.ID]uuid.UUID)
		for i := 11; i <= 15; i++ {
			uid := snowflake.ID(20000 + i)
			id := uuid.New()
			existingIDs[uid] = id
			if err := gdb.Create(&models.CurrencyPendingTax{
				ID:            id,
				GuildID:       guildID,
				UserID:        uid,
				BasePoints:    999,
				TaxAmount:     99,
				CalculateTime: now.Add(-24 * time.Hour),
				CollectTime:   now.Add(6 * 24 * time.Hour),
				Collected:     false,
				Exempted:      false,
			}).Error; err != nil {
				t.Fatalf("seed existing pending tax: %v", err)
			}
		}

		counter.reset()
		var calcCount int
		err := gdb.Transaction(func(tx *gorm.DB) error {
			var errDet error
			calcCount, errDet = determineGuildTaxesTx(tx, &cfg, now, false, nextTaxTime)
			return errDet
		})
		if err != nil {
			t.Fatalf("determineGuildTaxesTx failed: %v", err)
		}

		if got := counter.count(); got != 4 {
			t.Errorf("expected 4 SQL statements for N=100 determination (overwrite=false), got %d: %v", got, counter.snapshot())
		}
		if calcCount != 95 {
			t.Errorf("expected calcCount=95 (5 skipped), got %d", calcCount)
		}

		var allPending []models.CurrencyPendingTax
		if err := gdb.Where("guild_id = ?", guildID).Find(&allPending).Error; err != nil {
			t.Fatalf("query pending taxes: %v", err)
		}
		if len(allPending) != 100 {
			t.Fatalf("expected 100 total pending tax rows (5 existing + 95 new), got %d", len(allPending))
		}

		var exemptedRows int
		for _, pt := range allPending {
			if origID, ok := existingIDs[pt.UserID]; ok {
				if pt.ID != origID || pt.BasePoints != 999 {
					t.Errorf("existing pending tax for user %d was unexpectedly modified: %+v", pt.UserID, pt)
				}
			}
			if pt.Exempted {
				exemptedRows++
			}
		}
		if exemptedRows != 10 {
			t.Errorf("expected 10 exempted rows (below MinPoints), got %d", exemptedRows)
		}

		var savedCfg models.CurrencyTaxConfig
		if err := gdb.Where("guild_id = ?", guildID).First(&savedCfg).Error; err != nil {
			t.Fatalf("fetch saved config: %v", err)
		}
		if !savedCfg.NextTaxTime.Equal(nextTaxTime) {
			t.Errorf("expected NextTaxTime=%v, got %v", nextTaxTime, savedCfg.NextTaxTime)
		}
	})

	t.Run("OverwriteTrue_N100_PreservesZeroBalancePendingTax", func(t *testing.T) {
		gdb, counter := setupCountingSQLiteDB(t,
			&models.Guild{},
			&models.User{},
			&models.Currency{},
			&models.CurrencyTaxConfig{},
			&models.CurrencyPendingTax{},
		)

		guildID := snowflake.ID(10002)
		now := time.Now().Truncate(time.Second)
		nextTaxTime := now.Add(7 * 24 * time.Hour)
		cfg := models.CurrencyTaxConfig{
			GuildID:      guildID,
			Rate:         10,
			IntervalDays: 7,
			NextTaxTime:  now.Add(-time.Hour),
			Enabled:      true,
			MinPoints:    0,
		}
		if err := gdb.Create(&cfg).Error; err != nil {
			t.Fatalf("seed tax config: %v", err)
		}

		currencies := make([]models.Currency, 0, 101)
		for i := 1; i <= 100; i++ {
			currencies = append(currencies, models.Currency{
				UserID:  snowflake.ID(21000 + i),
				GuildID: guildID,
				Points:  1000,
			})
		}
		zeroUserID := snowflake.ID(21999)
		currencies = append(currencies, models.Currency{
			UserID:  zeroUserID,
			GuildID: guildID,
			Points:  0,
		})
		if err := gdb.CreateInBatches(&currencies, 100).Error; err != nil {
			t.Fatalf("seed currencies: %v", err)
		}

		// Seed existing active pending taxes for 5 positive-balance users and 1 zero-balance user
		replacedIDs := make(map[uuid.UUID]bool)
		for i := 1; i <= 5; i++ {
			id := uuid.New()
			replacedIDs[id] = true
			if err := gdb.Create(&models.CurrencyPendingTax{
				ID:            id,
				GuildID:       guildID,
				UserID:        snowflake.ID(21000 + i),
				BasePoints:    500,
				TaxAmount:     50,
				CalculateTime: now.Add(-24 * time.Hour),
				CollectTime:   now.Add(6 * 24 * time.Hour),
			}).Error; err != nil {
				t.Fatalf("seed positive pending tax: %v", err)
			}
		}
		zeroUserTaxID := uuid.New()
		if err := gdb.Create(&models.CurrencyPendingTax{
			ID:            zeroUserTaxID,
			GuildID:       guildID,
			UserID:        zeroUserID,
			BasePoints:    500,
			TaxAmount:     50,
			CalculateTime: now.Add(-24 * time.Hour),
			CollectTime:   now.Add(6 * 24 * time.Hour),
		}).Error; err != nil {
			t.Fatalf("seed zero-balance pending tax: %v", err)
		}

		counter.reset()
		var calcCount int
		err := gdb.Transaction(func(tx *gorm.DB) error {
			var errDet error
			calcCount, errDet = determineGuildTaxesTx(tx, &cfg, now, true, nextTaxTime)
			return errDet
		})
		if err != nil {
			t.Fatalf("determineGuildTaxesTx overwrite failed: %v", err)
		}

		if got := counter.count(); got != 4 {
			t.Errorf("expected 4 SQL statements for N=100 determination (overwrite=true), got %d: %v", got, counter.snapshot())
		}
		if calcCount != 100 {
			t.Errorf("expected calcCount=100, got %d", calcCount)
		}

		var allPending []models.CurrencyPendingTax
		if err := gdb.Where("guild_id = ?", guildID).Find(&allPending).Error; err != nil {
			t.Fatalf("query pending taxes: %v", err)
		}
		if len(allPending) != 101 {
			t.Fatalf("expected 101 pending taxes (100 new + 1 preserved zero-balance), got %d", len(allPending))
		}
		foundZeroTax := false
		for _, pt := range allPending {
			if replacedIDs[pt.ID] {
				t.Errorf("old pending tax %s for positive-balance user %d should have been deleted", pt.ID, pt.UserID)
			}
			if pt.ID == zeroUserTaxID {
				foundZeroTax = true
			}
		}
		if !foundZeroTax {
			t.Errorf("expected zero-balance user's existing pending tax %s to be preserved", zeroUserTaxID)
		}
	})
}

func TestCollectPendingTaxes_QueryCountAndEdgeCases(t *testing.T) {
	t.Run("N100_SingleGuild_QueryCountAndMissingCurrency", func(t *testing.T) {
		gdb, counter := setupCountingSQLiteDB(t,
			&models.Guild{},
			&models.User{},
			&models.Currency{},
			&models.CurrencyPendingTax{},
		)

		guildID := snowflake.ID(11001)
		now := time.Now().Truncate(time.Second)

		// 80 users collected (points=1000 >= base=1000, tax=100)
		// 15 users exempted (points=500 < base=1000, tax=100) -> increments exemptedCount
		// 5 users missing Currency row -> marked exempted, does NOT increment exemptedCount
		currencies := make([]models.Currency, 0, 95)
		pending := make([]models.CurrencyPendingTax, 0, 100)
		for i := 1; i <= 100; i++ {
			uid := snowflake.ID(22000 + i)
			pending = append(pending, models.CurrencyPendingTax{
				ID:            uuid.New(),
				GuildID:       guildID,
				UserID:        uid,
				BasePoints:    1000,
				TaxAmount:     100,
				CalculateTime: now.Add(-7 * 24 * time.Hour),
				CollectTime:   now.Add(-time.Minute),
			})
			if i <= 80 {
				currencies = append(currencies, models.Currency{UserID: uid, GuildID: guildID, Points: 1000})
			} else if i <= 95 {
				currencies = append(currencies, models.Currency{UserID: uid, GuildID: guildID, Points: 500})
			}
		}
		if err := gdb.CreateInBatches(&currencies, 100).Error; err != nil {
			t.Fatalf("seed currencies: %v", err)
		}
		if err := gdb.CreateInBatches(&pending, 100).Error; err != nil {
			t.Fatalf("seed pending taxes: %v", err)
		}

		counter.reset()
		var due []models.CurrencyPendingTax
		if err := gdb.Where("guild_id = ? AND collected = ? AND exempted = ? AND collect_time <= ?", guildID, false, false, now).Find(&due).Error; err != nil {
			t.Fatalf("find due taxes: %v", err)
		}
		collected, exempted, err := collectPendingTaxes(gdb, due)
		if err != nil {
			t.Fatalf("collectPendingTaxes failed: %v", err)
		}

		if got := counter.count(); got != 6 {
			t.Errorf("expected 6 SQL statements (1 find + 5 in 1 tx) for N=100 collection, got %d: %v", got, counter.snapshot())
		}
		if collected != 80 {
			t.Errorf("expected collected=80, got %d", collected)
		}
		if exempted != 15 {
			t.Errorf("expected exempted=15 (missing currency rows must not increment exemptedCount), got %d", exempted)
		}

		var collectedRows, exemptedRows int64
		_ = gdb.Model(&models.CurrencyPendingTax{}).Where("guild_id = ? AND collected = ?", guildID, true).Count(&collectedRows)
		_ = gdb.Model(&models.CurrencyPendingTax{}).Where("guild_id = ? AND exempted = ?", guildID, true).Count(&exemptedRows)
		if collectedRows != 80 || exemptedRows != 20 {
			t.Errorf("expected 80 collected and 20 exempted rows in DB, got %d collected, %d exempted", collectedRows, exemptedRows)
		}

		var c1, c81 models.Currency
		_ = gdb.Where("user_id = ? AND guild_id = ?", snowflake.ID(22001), guildID).First(&c1)
		_ = gdb.Where("user_id = ? AND guild_id = ?", snowflake.ID(22081), guildID).First(&c81)
		if c1.Points != 900 {
			t.Errorf("expected collected user balance 900, got %d", c1.Points)
		}
		if c81.Points != 500 {
			t.Errorf("expected exempted user balance unchanged at 500, got %d", c81.Points)
		}
	})

	t.Run("MultipleDueTaxesSameUser_SequentialDeductionAndClamp", func(t *testing.T) {
		gdb, _ := setupCountingSQLiteDB(t,
			&models.Guild{},
			&models.User{},
			&models.Currency{},
			&models.CurrencyPendingTax{},
		)

		guildA := snowflake.ID(11002)
		guildB := snowflake.ID(11003)
		userA := snowflake.ID(23001)
		userB := snowflake.ID(23002)
		userC := snowflake.ID(23003)
		now := time.Now().Truncate(time.Second)

		_ = gdb.Create(&models.Currency{UserID: userA, GuildID: guildA, Points: 100})
		_ = gdb.Create(&models.Currency{UserID: userB, GuildID: guildA, Points: 50})
		_ = gdb.Create(&models.Currency{UserID: userC, GuildID: guildB, Points: 200})

		due := []models.CurrencyPendingTax{
			// userA: 100 >= 100 -> deduct 40 (balance becomes 60)
			{ID: uuid.New(), GuildID: guildA, UserID: userA, BasePoints: 100, TaxAmount: 40, CalculateTime: now.Add(-time.Hour), CollectTime: now.Add(-time.Minute)},
			// userA: 60 < 80 -> exempted because earlier deduction reduced balance
			{ID: uuid.New(), GuildID: guildA, UserID: userA, BasePoints: 80, TaxAmount: 10, CalculateTime: now.Add(-time.Hour), CollectTime: now.Add(-time.Minute)},
			// userB: 50 >= 50 -> deduct 60, clamped to 0
			{ID: uuid.New(), GuildID: guildA, UserID: userB, BasePoints: 50, TaxAmount: 60, CalculateTime: now.Add(-time.Hour), CollectTime: now.Add(-time.Minute)},
			// userB: 0 >= 0 -> deduct 10, stays clamped at 0
			{ID: uuid.New(), GuildID: guildA, UserID: userB, BasePoints: 0, TaxAmount: 10, CalculateTime: now.Add(-time.Hour), CollectTime: now.Add(-time.Minute)},
			// guildB userC: 200 >= 200 -> deduct 20 (balance becomes 180)
			{ID: uuid.New(), GuildID: guildB, UserID: userC, BasePoints: 200, TaxAmount: 20, CalculateTime: now.Add(-time.Hour), CollectTime: now.Add(-time.Minute)},
		}
		if err := gdb.Create(&due).Error; err != nil {
			t.Fatalf("seed due taxes: %v", err)
		}

		collected, exempted, err := collectPendingTaxes(gdb, due)
		if err != nil {
			t.Fatalf("collectPendingTaxes failed: %v", err)
		}
		if collected != 4 || exempted != 1 {
			t.Fatalf("expected collected=4, exempted=1, got collected=%d, exempted=%d", collected, exempted)
		}

		var curA, curB, curC models.Currency
		_ = gdb.Where("user_id = ? AND guild_id = ?", userA, guildA).First(&curA)
		_ = gdb.Where("user_id = ? AND guild_id = ?", userB, guildA).First(&curB)
		_ = gdb.Where("user_id = ? AND guild_id = ?", userC, guildB).First(&curC)
		if curA.Points != 60 {
			t.Errorf("expected userA balance 60, got %d", curA.Points)
		}
		if curB.Points != 0 {
			t.Errorf("expected userB balance clamped at 0, got %d", curB.Points)
		}
		if curC.Points != 180 {
			t.Errorf("expected userC balance 180, got %d", curC.Points)
		}
	})
}

func TestResetPointsByLevelTx_QueryCountAndBehavior(t *testing.T) {
	gdb, counter := setupCountingSQLiteDB(t,
		&models.Guild{},
		&models.User{},
		&models.Member{},
		&models.Currency{},
	)

	guildID := snowflake.ID(12001)
	members := make([]models.Member, 100)
	var currencies []models.Currency
	for i := range 100 {
		uid := snowflake.ID(24000 + i + 1)
		members[i] = models.Member{
			ID:      i + 1,
			GuildID: guildID,
			UserID:  uid,
			XP:      xppoint.XP((i + 1) * 250),
			LastXP:  time.Now(),
		}
		if i < 60 {
			currencies = append(currencies, models.Currency{
				UserID:  uid,
				GuildID: guildID,
				Points:  999999,
			})
		}
	}
	// 20 non-member currency rows that must be reset to 0
	for i := range 20 {
		currencies = append(currencies, models.Currency{
			UserID:  snowflake.ID(25000 + i + 1),
			GuildID: guildID,
			Points:  777,
		})
	}
	if err := gdb.CreateInBatches(&members, 100).Error; err != nil {
		t.Fatalf("seed members: %v", err)
	}
	if err := gdb.CreateInBatches(&currencies, 100).Error; err != nil {
		t.Fatalf("seed currencies: %v", err)
	}

	counter.reset()
	err := gdb.Transaction(func(tx *gorm.DB) error {
		return resetPointsByLevelTx(tx, guildID)
	})
	if err != nil {
		t.Fatalf("resetPointsByLevelTx failed: %v", err)
	}

	if got := counter.count(); got != 3 {
		t.Errorf("expected 3 SQL statements for N=100 by_level reset, got %d: %v", got, counter.snapshot())
	}

	var allCur []models.Currency
	if err := gdb.Where("guild_id = ?", guildID).Find(&allCur).Error; err != nil {
		t.Fatalf("query currencies: %v", err)
	}
	if len(allCur) != 120 {
		t.Fatalf("expected 120 currency rows, got %d", len(allCur))
	}
	balMap := make(map[snowflake.ID]int64, len(allCur))
	for _, cur := range allCur {
		balMap[cur.UserID] = cur.Points
	}
	for _, m := range members {
		want := int64(xppoint.TotalPoint(m.XP.Level()))
		if got := balMap[m.UserID]; got != want {
			t.Errorf("member %d: expected %d points, got %d", m.UserID, want, got)
		}
	}
	for i := range 20 {
		uid := snowflake.ID(25000 + i + 1)
		if got := balMap[uid]; got != 0 {
			t.Errorf("non-member %d: expected 0 points, got %d", uid, got)
		}
	}
}

func TestCloseSeasonTx_FinalCriteria_QueryCountAndBehavior(t *testing.T) {
	gdb, counter := setupCountingSQLiteDB(t,
		&models.Guild{},
		&models.User{},
		&models.Currency{},
		&models.CurrencySeason{},
		&models.CurrencySeasonUser{},
	)

	guildID := snowflake.ID(13001)
	season := models.CurrencySeason{
		ID:         uuid.New(),
		GuildID:    guildID,
		Name:       "Batch Final Season",
		StartTime:  time.Now().Add(-2 * time.Hour),
		EndTime:    time.Now().Add(-time.Hour),
		IsActive:   true,
		HasAwarded: false,
		Criteria:   "final",
	}
	if err := gdb.Create(&season).Error; err != nil {
		t.Fatalf("seed season: %v", err)
	}

	currencies := make([]models.Currency, 100)
	var preExisting []models.CurrencySeasonUser
	for i := range 100 {
		uid := snowflake.ID(26000 + i + 1)
		currencies[i] = models.Currency{
			UserID:  uid,
			GuildID: guildID,
			Points:  int64((i + 1) * 10),
		}
		if i < 20 {
			preExisting = append(preExisting, models.CurrencySeasonUser{
				SeasonID:     season.ID,
				UserID:       uid,
				GuildID:      guildID,
				PointsEarned: 1,
			})
		}
	}
	if err := gdb.CreateInBatches(&currencies, 100).Error; err != nil {
		t.Fatalf("seed currencies: %v", err)
	}
	if err := gdb.CreateInBatches(&preExisting, 100).Error; err != nil {
		t.Fatalf("seed pre-existing season users: %v", err)
	}

	counter.reset()
	err := gdb.Transaction(func(tx *gorm.DB) error {
		return closeSeasonTx(tx, &season)
	})
	if err != nil {
		t.Fatalf("closeSeasonTx failed: %v", err)
	}

	if got := counter.count(); got != 3 {
		t.Errorf("expected 3 SQL statements for N=100 closeSeasonTx, got %d: %v", got, counter.snapshot())
	}
	if season.IsActive || !season.HasAwarded {
		t.Errorf("expected season closed (IsActive=false, HasAwarded=true), got IsActive=%v HasAwarded=%v", season.IsActive, season.HasAwarded)
	}

	var results []models.CurrencySeasonUser
	if err := gdb.Where("season_id = ?", season.ID).Find(&results).Error; err != nil {
		t.Fatalf("query season users: %v", err)
	}
	if len(results) != 100 {
		t.Fatalf("expected 100 season user rows, got %d", len(results))
	}
	gotPoints := make(map[snowflake.ID]int64, len(results))
	for _, r := range results {
		gotPoints[r.UserID] = r.PointsEarned
	}
	for _, c := range currencies {
		if got := gotPoints[c.UserID]; got != c.Points {
			t.Errorf("user %d: expected PointsEarned=%d, got %d", c.UserID, c.Points, got)
		}
	}
}

func newTestSlashInteractionEvent(
	t *testing.T,
	client *bot.Client,
	guildID snowflake.ID,
	subcommand string,
	options []map[string]any,
) (*events.ApplicationCommandInteractionCreate, *discord.InteractionResponseType, *discord.MessageFlags) {
	t.Helper()

	payload, err := json.Marshal(map[string]any{
		"id":             "8000001",
		"application_id": client.ApplicationID.String(),
		"type":           int(discord.InteractionTypeApplicationCommand),
		"token":          "currency-admin-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"locale":         string(discord.LocaleJapanese),
		"channel": map[string]any{
			"id":   "8000002",
			"type": 0,
		},
		"member": map[string]any{
			"user": map[string]any{
				"id":       "8000003",
				"username": "admin",
			},
			"permissions": strconv.FormatInt(int64(discord.PermissionsAll), 10),
		},
		"data": map[string]any{
			"id":   "8000004",
			"name": "currency",
			"type": int(discord.ApplicationCommandTypeSlash),
			"options": []map[string]any{
				{
					"name":    subcommand,
					"type":    int(discord.ApplicationCommandOptionTypeSubCommand),
					"options": options,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal interaction payload: %v", err)
	}

	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
	}

	var deferred bool
	var deferType discord.InteractionResponseType
	var deferFlags discord.MessageFlags
	ev := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			if deferred {
				return errors.New("interaction already acknowledged")
			}
			deferred = true
			deferType = respType
			if msg, ok := data.(discord.MessageCreate); ok {
				deferFlags = msg.Flags
			}
			return nil
		},
	}
	return ev, &deferType, &deferFlags
}

func TestAdminHandlers_DeferCreateMessage(t *testing.T) {
	ensureTestLocalesLoaded(t)

	cases := []struct {
		name          string
		subcommand    string
		options       []map[string]any
		wantEphemeral bool
		invoke        func(*components.Components, *events.ApplicationCommandInteractionCreate) error
	}{
		{
			name:          "TaxForceHandler",
			subcommand:    "tax-force",
			wantEphemeral: true,
			invoke: func(c *components.Components, ev *events.ApplicationCommandInteractionCreate) error {
				if err := TaxForceHandler(c, ev); err != nil {
					return err
				}
				return nil
			},
		},
		{
			name:       "ResetPointsHandler_ByLevel",
			subcommand: "reset",
			options: []map[string]any{
				{"name": "by_level", "type": int(discord.ApplicationCommandOptionTypeBool), "value": true},
			},
			wantEphemeral: false,
			invoke: func(c *components.Components, ev *events.ApplicationCommandInteractionCreate) error {
				if err := ResetPointsHandler(c, ev); err != nil {
					return err
				}
				return nil
			},
		},
		{
			name:          "SeasonEndHandler",
			subcommand:    "season-end",
			wantEphemeral: true,
			invoke: func(c *components.Components, ev *events.ApplicationCommandInteractionCreate) error {
				if err := SeasonEndHandler(c, ev); err != nil {
					return err
				}
				return nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gdb, _ := setupCountingSQLiteDB(t,
				&models.Guild{},
				&models.User{},
				&models.Member{},
				&models.Currency{},
				&models.CurrencyConfig{},
				&models.CurrencyTaxConfig{},
				&models.CurrencyPendingTax{},
				&models.CurrencySeason{},
				&models.CurrencySeasonUser{},
			)
			comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})

			var updateCalls atomic.Int32
			client := newRankingMockClient(cache.New(cache.WithCaches(cache.FlagsAll)), roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/messages/@original") {
					updateCalls.Add(1)
					return jsonHTTPResponse(http.StatusOK, `{"id":"9999"}`), nil
				}
				return jsonHTTPResponse(http.StatusOK, `{}`), nil
			}))

			ev, deferType, deferFlags := newTestSlashInteractionEvent(t, client, snowflake.ID(14001), tc.subcommand, tc.options)
			if err := tc.invoke(comp, ev); err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}

			if *deferType != discord.InteractionResponseTypeDeferredCreateMessage {
				t.Errorf("expected InteractionResponseTypeDeferredCreateMessage, got %v", *deferType)
			}
			gotEphemeral := deferFlags.Has(discord.MessageFlagEphemeral)
			if gotEphemeral != tc.wantEphemeral {
				t.Errorf("expected ephemeral=%v, got %v (flags=%v)", tc.wantEphemeral, gotEphemeral, *deferFlags)
			}
			if updateCalls.Load() != 1 {
				t.Errorf("expected 1 UpdateInteractionResponse call after defer, got %d", updateCalls.Load())
			}
		})
	}
}

func TestAnnounceSeasonResults_CacheParallelOrderAndFallback(t *testing.T) {
	ensureTestLocalesLoaded(t)

	gdb, _ := setupCountingSQLiteDB(t,
		&models.Guild{},
		&models.User{},
		&models.CurrencyConfig{},
		&models.CurrencySeason{},
		&models.CurrencySeasonUser{},
	)
	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})

	guildID := snowflake.ID(15001)
	channelID := snowflake.ID(15002)
	season := models.CurrencySeason{
		ID:         uuid.New(),
		GuildID:    guildID,
		Name:       "Season Alpha",
		StartTime:  time.Now().Add(-48 * time.Hour),
		EndTime:    time.Now().Add(-time.Hour),
		IsActive:   false,
		HasAwarded: true,
		ChannelID:  channelID,
		Criteria:   "final",
	}
	if err := gdb.Create(&season).Error; err != nil {
		t.Fatalf("seed season: %v", err)
	}

	const total = 10
	failUserID := snowflake.ID(27004) // rank 4 -> 404 fallback to <@userID>
	userIDs := make([]snowflake.ID, total)
	for i := range total {
		uid := snowflake.ID(27000 + i + 1)
		userIDs[i] = uid
		if err := gdb.Create(&models.CurrencySeasonUser{
			SeasonID:     season.ID,
			UserID:       uid,
			GuildID:      guildID,
			PointsEarned: int64((total - i) * 100),
		}).Error; err != nil {
			t.Fatalf("seed season user: %v", err)
		}
	}

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var getMemberCalls atomic.Int32
	var mu sync.Mutex
	var postedContents []string

	caches := cache.New(cache.WithCaches(cache.FlagsAll))
	caches.AddGuild(discord.CacheGuild{Guild: discord.Guild{ID: guildID, PreferredLocale: "ja"}})

	client := newRankingMockClient(caches, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/messages") {
			var body struct {
				Content string `json:"content"`
			}
			raw, _ := io.ReadAll(req.Body)
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			postedContents = append(postedContents, body.Content)
			mu.Unlock()
			return jsonHTTPResponse(http.StatusOK, `{"id":"12345"}`), nil
		}

		if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/members/") {
			getMemberCalls.Add(1)
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			uid, err := parseMemberUserIDFromPath(req.URL.Path)
			if err != nil {
				inFlight.Add(-1)
				return jsonHTTPResponse(http.StatusBadRequest, `{}`), nil
			}
			// Out-of-order delays: rank 1 slowest, rank 10 fastest
			rankIdx := int(uid - 27001)
			time.Sleep(time.Duration(total-rankIdx) * 5 * time.Millisecond)
			inFlight.Add(-1)

			if uid == failUserID {
				return jsonHTTPResponse(http.StatusNotFound, `{"message":"Unknown Member","code":10007}`), nil
			}
			return jsonHTTPResponse(http.StatusOK, memberJSON(t, uid, fmt.Sprintf("Winner%d", uid))), nil
		}

		return jsonHTTPResponse(http.StatusOK, `{}`), nil
	}))

	// 1. Cold cache: bounded-parallel REST fetches, preserved medal order, <@userID> fallback
	announceSeasonResults(comp, client, season.ID)

	if got := getMemberCalls.Load(); got != total {
		t.Fatalf("expected %d GetMember REST calls on cold cache, got %d", total, got)
	}
	if maxInFlight.Load() > rankingMemberFetchConcurrency {
		t.Fatalf("expected max concurrency <= %d, got %d", rankingMemberFetchConcurrency, maxInFlight.Load())
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected parallel execution (max concurrency >= 2), got %d", maxInFlight.Load())
	}

	if len(postedContents) != 1 {
		t.Fatalf("expected 1 announcement message, got %d", len(postedContents))
	}
	content := postedContents[0]
	expectedMedals := []string{"🥇 ", "🥈 ", "🥉 ", "`#4` ", "`#5` ", "`#6` ", "`#7` ", "`#8` ", "`#9` ", "`#10` "}
	lastPos := -1
	for i, uid := range userIDs {
		expectedName := fmt.Sprintf("**Winner%d**", uid)
		if uid == failUserID {
			expectedName = fmt.Sprintf("<@%d>", uid)
		}
		needle := expectedMedals[i] + expectedName
		pos := strings.Index(content, needle)
		if pos == -1 {
			t.Errorf("rank %d: expected %q in announcement:\n%s", i+1, needle, content)
			continue
		}
		if pos <= lastPos {
			t.Errorf("rank %d: expected %q after previous rank (pos=%d <= lastPos=%d)", i+1, needle, pos, lastPos)
		}
		lastPos = pos
	}

	// 2. Warm cache: add the previously failing user to cache, reset counter, expect 0 GetMember calls
	caches.AddMember(discord.Member{GuildID: guildID, User: discord.User{ID: failUserID, Username: "CachedWinner4"}})
	getMemberCalls.Store(0)

	announceSeasonResults(comp, client, season.ID)

	if got := getMemberCalls.Load(); got != 0 {
		t.Fatalf("expected 0 GetMember REST calls on warm cache, got %d", got)
	}
	if len(postedContents) != 2 {
		t.Fatalf("expected 2nd announcement message, got %d total", len(postedContents))
	}
	if !strings.Contains(postedContents[1], "`#4` **CachedWinner4**") {
		t.Errorf("expected warm cache announcement to contain cached winner name, got:\n%s", postedContents[1])
	}
}

type currencySQLCounter struct {
	mu         sync.Mutex
	statements []string
}

func (l *currencySQLCounter) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *currencySQLCounter) Info(context.Context, string, ...any)     {}
func (l *currencySQLCounter) Warn(context.Context, string, ...any)     {}
func (l *currencySQLCounter) Error(context.Context, string, ...any)    {}
func (l *currencySQLCounter) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	l.mu.Lock()
	l.statements = append(l.statements, sql)
	l.mu.Unlock()
}

func (l *currencySQLCounter) reset() {
	l.mu.Lock()
	l.statements = nil
	l.mu.Unlock()
}

func (l *currencySQLCounter) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.statements))
	copy(out, l.statements)
	return out
}

func setupCurrencyQueryCountDB(t *testing.T) (*components.Components, *gorm.DB, *currencySQLCounter) {
	t.Helper()
	counter := &currencySQLCounter{}
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: counter,
	})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{
		&models.User{},
		&models.Guild{},
		&models.Currency{},
		&models.CurrencySeason{},
		&models.CurrencySeasonUser{},
	} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return comp, gdb, counter
}

func TestAddCurrency_ZeroPointSkipsAllQueries(t *testing.T) {
	comp, gdb, counter := setupCurrencyQueryCountDB(t)

	guildID := snowflake.ID(9100)
	userID := snowflake.ID(9101)
	if err := gdb.Create(&models.Guild{ID: guildID}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	counter.reset()
	if err := AddCurrency(comp, userID, guildID, 0); err != nil {
		t.Fatalf("AddCurrency(0) returned error: %v", err)
	}
	if err := AddPoint(comp, userID, guildID, 0); err != nil {
		t.Fatalf("AddPoint(0) returned error: %v", err)
	}
	if stmts := counter.snapshot(); len(stmts) != 0 {
		t.Fatalf("expected 0 SQL statements for zero-point AddCurrency/AddPoint, got %d: %v", len(stmts), stmts)
	}

	counter.reset()
	err := gdb.Transaction(func(tx *gorm.DB) error {
		if err := AddCurrencyTx(tx, userID, guildID, 0); err != nil {
			return err
		}
		return AddPointTx(tx, userID, guildID, 0)
	})
	if err != nil {
		t.Fatalf("AddCurrencyTx/AddPointTx(0) returned error: %v", err)
	}
	if stmts := counter.snapshot(); len(stmts) != 0 {
		t.Fatalf("expected 0 SQL statements for zero-point AddCurrencyTx/AddPointTx, got %d: %v", len(stmts), stmts)
	}

	var userCount int64
	if err := gdb.Model(&models.User{}).Count(&userCount).Error; err != nil {
		t.Fatalf("count users: %v", err)
	}
	if userCount != 0 {
		t.Fatalf("expected 0 users created on zero-point calls, got %d", userCount)
	}
}

func TestAddCurrencyTx_SkipsGetOrCreateUserWhenCurrencyExists(t *testing.T) {
	_, gdb, counter := setupCurrencyQueryCountDB(t)

	guildID := snowflake.ID(9200)
	userID := snowflake.ID(9201)
	if err := gdb.Create(&models.Guild{ID: guildID}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: userID}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 100}).Error; err != nil {
		t.Fatalf("create currency: %v", err)
	}

	counter.reset()
	err := gdb.Transaction(func(tx *gorm.DB) error {
		return AddCurrencyTx(tx, userID, guildID, 50)
	})
	if err != nil {
		t.Fatalf("AddCurrencyTx failed: %v", err)
	}

	stmts := counter.snapshot()
	var userQueries, currencyUpdates, currencyInserts int
	for _, s := range stmts {
		u := strings.ToUpper(strings.TrimSpace(s))
		if strings.Contains(u, "`USERS`") {
			userQueries++
		}
		if strings.HasPrefix(u, "UPDATE") && strings.Contains(u, "`CURRENCIES`") {
			currencyUpdates++
		}
		if strings.HasPrefix(u, "INSERT") && strings.Contains(u, "`CURRENCIES`") {
			currencyInserts++
		}
	}
	if userQueries != 0 {
		t.Fatalf("expected 0 queries on users when currency row exists, got %d; stmts=%v", userQueries, stmts)
	}
	if currencyUpdates != 1 || currencyInserts != 0 {
		t.Fatalf("expected 1 UPDATE and 0 INSERT on currencies, got updates=%d inserts=%d; stmts=%v", currencyUpdates, currencyInserts, stmts)
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("query currency: %v", err)
	}
	if cur.Points != 150 {
		t.Fatalf("expected balance 150, got %d", cur.Points)
	}
}

func TestAddCurrencyTx_CreatesMissingUserAndCurrencyWhenRowsAffectedZero(t *testing.T) {
	_, gdb, counter := setupCurrencyQueryCountDB(t)

	guildID := snowflake.ID(9300)
	userID := snowflake.ID(9301)
	if err := gdb.Create(&models.Guild{ID: guildID}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	counter.reset()
	err := gdb.Transaction(func(tx *gorm.DB) error {
		return AddCurrencyTx(tx, userID, guildID, 75)
	})
	if err != nil {
		t.Fatalf("AddCurrencyTx failed for new user: %v", err)
	}

	var user models.User
	if err := gdb.Where("id = ?", userID).First(&user).Error; err != nil {
		t.Fatalf("expected user row to be created, got error: %v", err)
	}
	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("expected currency row to be created, got error: %v", err)
	}
	if cur.Points != 75 {
		t.Fatalf("expected balance 75, got %d", cur.Points)
	}

	stmts := counter.snapshot()
	var sawCurrencyUpdate, sawUserInsert, sawCurrencyInsert bool
	for _, s := range stmts {
		u := strings.ToUpper(strings.TrimSpace(s))
		if strings.HasPrefix(u, "UPDATE") && strings.Contains(u, "`CURRENCIES`") {
			sawCurrencyUpdate = true
		}
		if strings.HasPrefix(u, "INSERT") && strings.Contains(u, "`USERS`") {
			sawUserInsert = true
		}
		if strings.HasPrefix(u, "INSERT") && strings.Contains(u, "`CURRENCIES`") {
			sawCurrencyInsert = true
		}
	}
	if !sawCurrencyUpdate || !sawUserInsert || !sawCurrencyInsert {
		t.Fatalf("expected currency UPDATE, users INSERT, and currencies INSERT, got stmts=%v", stmts)
	}
}

func TestCollectPendingTaxes_InterleavedMutationsNoLostUpdate(t *testing.T) {
	t.Run("InterleavedGiveCurrency_DoesNotDuplicatePoints", func(t *testing.T) {
		gdb, _ := setupCountingSQLiteDB(t,
			&models.Guild{},
			&models.User{},
			&models.Currency{},
			&models.CurrencyPendingTax{},
		)

		guildID := snowflake.ID(16001)
		senderID := snowflake.ID(28001)
		recipientID := snowflake.ID(28002)
		now := time.Now().Truncate(time.Second)

		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.User{ID: senderID})
		_ = gdb.Create(&models.User{ID: recipientID})
		_ = gdb.Create(&models.Currency{UserID: senderID, GuildID: guildID, Points: 1000})
		_ = gdb.Create(&models.Currency{UserID: recipientID, GuildID: guildID, Points: 0})

		due := []models.CurrencyPendingTax{
			{
				ID:            uuid.New(),
				GuildID:       guildID,
				UserID:        senderID,
				BasePoints:    1000,
				TaxAmount:     100,
				CalculateTime: now.Add(-time.Hour),
				CollectTime:   now.Add(-time.Minute),
			},
		}
		if err := gdb.Create(&due).Error; err != nil {
			t.Fatalf("seed pending tax: %v", err)
		}

		// Simulate an interleaved GiveCurrency(sender -> recipient, 500) committing
		// between collectPendingTaxes's SELECT on currencies and its balance UPDATE.
		var interleaved atomic.Bool
		if err := gdb.Callback().Query().After("gorm:query").Register("test:interleave_give_currency", func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table != "currencies" {
				return
			}
			if !interleaved.CompareAndSwap(false, true) {
				return
			}
			cleanTx := tx.Session(&gorm.Session{NewDB: true})
			if err := cleanTx.Exec(
				"UPDATE `currencies` SET `points` = `points` - ? WHERE `user_id` = ? AND `guild_id` = ? AND `points` >= ?",
				500, senderID, guildID, 500,
			).Error; err != nil {
				_ = tx.AddError(err)
				return
			}
			if err := cleanTx.Exec(
				"UPDATE `currencies` SET `points` = `points` + ? WHERE `user_id` = ? AND `guild_id` = ?",
				500, recipientID, guildID,
			).Error; err != nil {
				_ = tx.AddError(err)
			}
		}); err != nil {
			t.Fatalf("register callback: %v", err)
		}

		collected, exempted, err := collectPendingTaxes(gdb, due)
		if err != nil {
			t.Fatalf("collectPendingTaxes failed: %v", err)
		}
		if !interleaved.Load() {
			t.Fatal("expected interleaved GiveCurrency callback to run")
		}
		if collected != 1 || exempted != 0 {
			t.Fatalf("expected collected=1, exempted=0, got collected=%d, exempted=%d", collected, exempted)
		}

		var senderCur, recipientCur models.Currency
		if err := gdb.Where("user_id = ? AND guild_id = ?", senderID, guildID).First(&senderCur).Error; err != nil {
			t.Fatalf("query sender currency: %v", err)
		}
		if err := gdb.Where("user_id = ? AND guild_id = ?", recipientID, guildID).First(&recipientCur).Error; err != nil {
			t.Fatalf("query recipient currency: %v", err)
		}
		finalTotal := senderCur.Points + recipientCur.Points
		if senderCur.Points != 400 || recipientCur.Points != 500 || finalTotal > 1000 {
			t.Fatalf("lost update detected: sender=%d (want 400), recipient=%d (want 500), total=%d (must be <= 1000)",
				senderCur.Points, recipientCur.Points, finalTotal)
		}
	})

	t.Run("InterleavedAddCurrency_PreservesNewWinnings", func(t *testing.T) {
		gdb, _ := setupCountingSQLiteDB(t,
			&models.Guild{},
			&models.User{},
			&models.Currency{},
			&models.CurrencySeason{},
			&models.CurrencySeasonUser{},
			&models.CurrencyPendingTax{},
		)

		guildID := snowflake.ID(16002)
		userID := snowflake.ID(28003)
		now := time.Now().Truncate(time.Second)

		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.User{ID: userID})
		_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

		due := []models.CurrencyPendingTax{
			{
				ID:            uuid.New(),
				GuildID:       guildID,
				UserID:        userID,
				BasePoints:    1000,
				TaxAmount:     100,
				CalculateTime: now.Add(-time.Hour),
				CollectTime:   now.Add(-time.Minute),
			},
		}
		if err := gdb.Create(&due).Error; err != nil {
			t.Fatalf("seed pending tax: %v", err)
		}

		var interleaved atomic.Bool
		if err := gdb.Callback().Query().After("gorm:query").Register("test:interleave_add_currency", func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table != "currencies" {
				return
			}
			if !interleaved.CompareAndSwap(false, true) {
				return
			}
			cleanTx := tx.Session(&gorm.Session{NewDB: true})
			if err := AddCurrencyTx(cleanTx, userID, guildID, 250); err != nil {
				_ = tx.AddError(err)
			}
		}); err != nil {
			t.Fatalf("register callback: %v", err)
		}

		collected, exempted, err := collectPendingTaxes(gdb, due)
		if err != nil {
			t.Fatalf("collectPendingTaxes failed: %v", err)
		}
		if !interleaved.Load() {
			t.Fatal("expected interleaved AddCurrencyTx callback to run")
		}
		if collected != 1 || exempted != 0 {
			t.Fatalf("expected collected=1, exempted=0, got collected=%d, exempted=%d", collected, exempted)
		}

		var cur models.Currency
		if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
			t.Fatalf("query currency: %v", err)
		}
		if cur.Points != 1150 {
			t.Fatalf("expected balance 1150 (1000 + 250 - 100), got %d", cur.Points)
		}
	})

	t.Run("InterleavedLargeDebit_ClampsAtZeroWithoutUnderflow", func(t *testing.T) {
		gdb, _ := setupCountingSQLiteDB(t,
			&models.Guild{},
			&models.User{},
			&models.Currency{},
			&models.CurrencyPendingTax{},
		)

		guildID := snowflake.ID(16003)
		userID := snowflake.ID(28004)
		now := time.Now().Truncate(time.Second)

		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.User{ID: userID})
		_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

		due := []models.CurrencyPendingTax{
			{
				ID:            uuid.New(),
				GuildID:       guildID,
				UserID:        userID,
				BasePoints:    1000,
				TaxAmount:     100,
				CalculateTime: now.Add(-time.Hour),
				CollectTime:   now.Add(-time.Minute),
			},
		}
		if err := gdb.Create(&due).Error; err != nil {
			t.Fatalf("seed pending tax: %v", err)
		}

		var interleaved atomic.Bool
		if err := gdb.Callback().Query().After("gorm:query").Register("test:interleave_large_debit", func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table != "currencies" {
				return
			}
			if !interleaved.CompareAndSwap(false, true) {
				return
			}
			cleanTx := tx.Session(&gorm.Session{NewDB: true})
			if err := cleanTx.Exec(
				"UPDATE `currencies` SET `points` = `points` - ? WHERE `user_id` = ? AND `guild_id` = ? AND `points` >= ?",
				950, userID, guildID, 950,
			).Error; err != nil {
				_ = tx.AddError(err)
			}
		}); err != nil {
			t.Fatalf("register callback: %v", err)
		}

		if _, _, err := collectPendingTaxes(gdb, due); err != nil {
			t.Fatalf("collectPendingTaxes failed: %v", err)
		}

		var cur models.Currency
		if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
			t.Fatalf("query currency: %v", err)
		}
		if cur.Points != 0 {
			t.Fatalf("expected balance clamped at 0, got %d", cur.Points)
		}
	})
}

func TestCollectPendingTaxes_NoDoubleCollection(t *testing.T) {
	gdb, _ := setupCountingSQLiteDB(t,
		&models.Guild{},
		&models.User{},
		&models.Currency{},
		&models.CurrencyPendingTax{},
	)

	guildID := snowflake.ID(16004)
	userID := snowflake.ID(28005)
	now := time.Now().Truncate(time.Second)

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	tax := models.CurrencyPendingTax{
		ID:            uuid.New(),
		GuildID:       guildID,
		UserID:        userID,
		BasePoints:    1000,
		TaxAmount:     100,
		CalculateTime: now.Add(-time.Hour),
		CollectTime:   now.Add(-time.Minute),
	}
	if err := gdb.Create(&tax).Error; err != nil {
		t.Fatalf("seed pending tax: %v", err)
	}

	// Simulate two concurrent callers (e.g. ProcessBackgroundTasks and TaxForceHandler)
	// reading the same uncollected snapshot before either commits.
	stalePending := []models.CurrencyPendingTax{tax}

	collected1, exempted1, err := collectPendingTaxes(gdb, stalePending)
	if err != nil {
		t.Fatalf("first collectPendingTaxes failed: %v", err)
	}
	if collected1 != 1 || exempted1 != 0 {
		t.Fatalf("first call: expected collected=1, exempted=0, got collected=%d, exempted=%d", collected1, exempted1)
	}

	collected2, exempted2, err := collectPendingTaxes(gdb, stalePending)
	if err != nil {
		t.Fatalf("second collectPendingTaxes failed: %v", err)
	}
	if collected2 != 0 || exempted2 != 0 {
		t.Fatalf("second call with stale pending slice: expected collected=0, exempted=0, got collected=%d, exempted=%d", collected2, exempted2)
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("query currency: %v", err)
	}
	if cur.Points != 900 {
		t.Fatalf("expected balance 900 (tax collected once), got %d", cur.Points)
	}
}

type noopDryRunConnPool struct{}

func (noopDryRunConnPool) PrepareContext(context.Context, string) (*sql.Stmt, error) { return nil, nil }
func (noopDryRunConnPool) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, nil
}
func (noopDryRunConnPool) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, nil
}
func (noopDryRunConnPool) QueryRowContext(context.Context, string, ...any) *sql.Row { return nil }

func TestCollectPendingTaxes_MySQLForUpdateLocking(t *testing.T) {
	dryDB, err := gorm.Open(mysql.New(mysql.Config{
		Conn:                      noopDryRunConnPool{},
		SkipInitializeWithVersion: true,
	}), &gorm.Config{
		DryRun: true,
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open dry-run mysql gorm.DB: %v", err)
	}

	guildID := snowflake.ID(16005)
	userIDs := []snowflake.ID{snowflake.ID(28010), snowflake.ID(28020)}
	taxIDs := []uuid.UUID{uuid.New(), uuid.New()}

	var lockedTaxes []models.CurrencyPendingTax
	taxStmt := lockForUpdate(dryDB).
		Where("id IN ? AND collected = ? AND exempted = ?", taxIDs, false, false).
		Order("id ASC").
		Find(&lockedTaxes).Statement
	taxSQL := strings.ToUpper(taxStmt.SQL.String())
	if !strings.Contains(taxSQL, "FOR UPDATE") {
		t.Errorf("expected FOR UPDATE on currency_pending_taxes query, got SQL: %s", taxStmt.SQL.String())
	}
	if !strings.Contains(taxSQL, "ORDER BY ID ASC") {
		t.Errorf("expected deterministic ORDER BY id ASC on currency_pending_taxes query, got SQL: %s", taxStmt.SQL.String())
	}

	var currencies []models.Currency
	curStmt := lockForUpdate(dryDB).
		Where("guild_id = ? AND user_id IN ?", guildID, userIDs).
		Order("user_id ASC").
		Find(&currencies).Statement
	curSQL := strings.ToUpper(curStmt.SQL.String())
	if !strings.Contains(curSQL, "FOR UPDATE") {
		t.Errorf("expected FOR UPDATE on currencies query, got SQL: %s", curStmt.SQL.String())
	}
	if !strings.Contains(curSQL, "ORDER BY USER_ID ASC") {
		t.Errorf("expected deterministic ORDER BY user_id ASC on currencies query, got SQL: %s", curStmt.SQL.String())
	}
}

func setupTaxConcurrencyTestDB(t *testing.T) (*components.Components, *gorm.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "tax_concurrency.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{
		&models.User{},
		&models.Guild{},
		&models.Currency{},
		&models.CurrencySeason{},
		&models.CurrencySeasonUser{},
		&models.CurrencyTaxConfig{},
		&models.CurrencyPendingTax{},
	} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return comp, gdb
}

func TestTaxDetermination_ConcurrentNoDuplicates(t *testing.T) {
	comp, gdb := setupTaxConcurrencyTestDB(t)

	guildID := snowflake.ID(9400)
	userIDs := []snowflake.ID{9401, 9402, 9403}
	now := time.Now().Truncate(time.Second)

	if err := gdb.Create(&models.Guild{ID: guildID}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	for _, uid := range userIDs {
		if err := gdb.Create(&models.User{ID: uid}).Error; err != nil {
			t.Fatalf("create user %d: %v", uid, err)
		}
		if err := gdb.Create(&models.Currency{UserID: uid, GuildID: guildID, Points: 1000}).Error; err != nil {
			t.Fatalf("create currency %d: %v", uid, err)
		}
	}
	cfg := models.CurrencyTaxConfig{
		GuildID:      guildID,
		Rate:         10,
		IntervalDays: 7,
		NextTaxTime:  now.Add(-1 * time.Minute),
		Enabled:      true,
		MinPoints:    100,
	}
	if err := gdb.Create(&cfg).Error; err != nil {
		t.Fatalf("create tax config: %v", err)
	}

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	var totalCreated atomic.Int64
	errs := make(chan error, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			force := idx%2 == 0
			created, err := determineGuildTax(comp, guildID, now, force, false)
			if err != nil {
				errs <- err
				return
			}
			totalCreated.Add(int64(created))
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("unexpected error during concurrent tax determination: %v", err)
	}

	if got := totalCreated.Load(); got != int64(len(userIDs)) {
		t.Fatalf("expected total created pending taxes to be %d across all workers, got %d", len(userIDs), got)
	}

	for _, uid := range userIDs {
		var count int64
		if err := gdb.Model(&models.CurrencyPendingTax{}).
			Where("guild_id = ? AND user_id = ? AND collected = ? AND exempted = ?", guildID, uid, false, false).
			Count(&count).Error; err != nil {
			t.Fatalf("count pending taxes for user %d: %v", uid, err)
		}
		if count != 1 {
			t.Errorf("expected exactly 1 active pending tax for user %d, got %d", uid, count)
		}
	}

	var updatedCfg models.CurrencyTaxConfig
	if err := gdb.Where("guild_id = ?", guildID).First(&updatedCfg).Error; err != nil {
		t.Fatalf("fetch tax config: %v", err)
	}
	if !updatedCfg.NextTaxTime.After(now) {
		t.Errorf("expected next_tax_time to advance past %v, got %v", now, updatedCfg.NextTaxTime)
	}
}

func TestTaxDetermination_OverwriteReplacesAtomically(t *testing.T) {
	comp, gdb := setupTaxConcurrencyTestDB(t)

	guildID := snowflake.ID(9410)
	activeUser := snowflake.ID(9411)
	zeroBalanceUser := snowflake.ID(9412)
	now := time.Now().Truncate(time.Second)

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: activeUser})
	_ = gdb.Create(&models.User{ID: zeroBalanceUser})
	_ = gdb.Create(&models.Currency{UserID: activeUser, GuildID: guildID, Points: 2000})
	_ = gdb.Create(&models.Currency{UserID: zeroBalanceUser, GuildID: guildID, Points: 0})
	_ = gdb.Create(&models.CurrencyTaxConfig{
		GuildID:      guildID,
		Rate:         10,
		IntervalDays: 7,
		NextTaxTime:  now.Add(24 * time.Hour),
		Enabled:      true,
	})

	// Seed existing uncollected pending taxes plus one historical collected row.
	oldActiveID := uuid.New()
	oldZeroID := uuid.New()
	historicalID := uuid.New()
	_ = gdb.Create(&models.CurrencyPendingTax{
		ID:            oldActiveID,
		GuildID:       guildID,
		UserID:        activeUser,
		BasePoints:    1000,
		TaxAmount:     100,
		CalculateTime: now.Add(-2 * time.Hour),
		CollectTime:   now.Add(7 * 24 * time.Hour),
	})
	_ = gdb.Create(&models.CurrencyPendingTax{
		ID:            oldZeroID,
		GuildID:       guildID,
		UserID:        zeroBalanceUser,
		BasePoints:    500,
		TaxAmount:     50,
		CalculateTime: now.Add(-2 * time.Hour),
		CollectTime:   now.Add(7 * 24 * time.Hour),
	})
	_ = gdb.Create(&models.CurrencyPendingTax{
		ID:            historicalID,
		GuildID:       guildID,
		UserID:        activeUser,
		BasePoints:    500,
		TaxAmount:     50,
		CalculateTime: now.Add(-14 * 24 * time.Hour),
		CollectTime:   now.Add(-7 * 24 * time.Hour),
		Collected:     true,
	})

	created, err := determineGuildTax(comp, guildID, now, true, true)
	if err != nil {
		t.Fatalf("determineGuildTax overwrite failed: %v", err)
	}
	if created != 1 {
		t.Fatalf("expected 1 recalculated pending tax, got %d", created)
	}

	var activePending []models.CurrencyPendingTax
	if err := gdb.Where("guild_id = ? AND collected = ? AND exempted = ?", guildID, false, false).Find(&activePending).Error; err != nil {
		t.Fatalf("query active pending taxes: %v", err)
	}
	if len(activePending) != 2 {
		t.Fatalf("expected 2 active pending taxes after overwrite (1 recalculated + 1 preserved zero-balance), got %d", len(activePending))
	}
	var foundNewActive, foundZero bool
	for _, pt := range activePending {
		if pt.ID == oldActiveID {
			t.Errorf("expected old active pending tax %s to be replaced", oldActiveID)
		}
		if pt.UserID == activeUser && pt.TaxAmount == 200 {
			foundNewActive = true
		}
		if pt.ID == oldZeroID && pt.UserID == zeroBalanceUser {
			foundZero = true
		}
	}
	if !foundNewActive {
		t.Errorf("expected recalculated pending tax for activeUser with TaxAmount=200, got %+v", activePending)
	}
	if !foundZero {
		t.Errorf("expected zero-balance user's pending tax %s to be preserved, got %+v", oldZeroID, activePending)
	}

	var histCount int64
	if err := gdb.Model(&models.CurrencyPendingTax{}).Where("id = ? AND collected = ?", historicalID, true).Count(&histCount).Error; err != nil {
		t.Fatalf("count historical row: %v", err)
	}
	if histCount != 1 {
		t.Errorf("expected historical collected row to be preserved, got count=%d", histCount)
	}
}

func TestTaxCollection_ConcurrentNoDoubleDeduction(t *testing.T) {
	comp, gdb := setupTaxConcurrencyTestDB(t)

	guildID := snowflake.ID(9420)
	userID := snowflake.ID(9421)
	now := time.Now().Truncate(time.Second)

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	pendingTax := models.CurrencyPendingTax{
		ID:            uuid.New(),
		GuildID:       guildID,
		UserID:        userID,
		BasePoints:    1000,
		TaxAmount:     150,
		CalculateTime: now.Add(-7 * 24 * time.Hour),
		CollectTime:   now.Add(-1 * time.Minute),
		Collected:     false,
		Exempted:      false,
	}
	if err := gdb.Create(&pendingTax).Error; err != nil {
		t.Fatalf("create pending tax: %v", err)
	}

	const workers = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	var totalCollected, totalExempted atomic.Int64
	errs := make(chan error, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if idx%3 == 0 {
				if err := ProcessBackgroundTasks(comp, nil); err != nil {
					errs <- err
				}
				return
			}
			res, err := collectDuePendingTaxes(comp, &guildID, now)
			if err != nil {
				errs <- err
				return
			}
			totalCollected.Add(int64(res.Collected))
			totalExempted.Add(int64(res.Exempted))
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("unexpected error during concurrent tax collection: %v", err)
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("query currency: %v", err)
	}
	if cur.Points != 850 {
		t.Errorf("expected balance 850 after single tax deduction, got %d", cur.Points)
	}

	var tax models.CurrencyPendingTax
	if err := gdb.Where("id = ?", pendingTax.ID).First(&tax).Error; err != nil {
		t.Fatalf("query pending tax: %v", err)
	}
	if !tax.Collected || tax.Exempted {
		t.Errorf("expected tax to be collected=true, exempted=false; got collected=%v exempted=%v", tax.Collected, tax.Exempted)
	}
	if totalCollected.Load() > 1 {
		t.Errorf("expected at most 1 worker to report collected=1, got %d", totalCollected.Load())
	}
	if totalExempted.Load() != 0 {
		t.Errorf("expected 0 workers to report exempted, got %d", totalExempted.Load())
	}
}

func TestTaxCollection_PreservesConcurrentAddCurrencyTx(t *testing.T) {
	comp, gdb := setupTaxConcurrencyTestDB(t)

	guildID := snowflake.ID(9430)
	userID := snowflake.ID(9431)
	now := time.Now().Truncate(time.Second)

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	pendingTax := models.CurrencyPendingTax{
		ID:            uuid.New(),
		GuildID:       guildID,
		UserID:        userID,
		BasePoints:    1000,
		TaxAmount:     100,
		CalculateTime: now.Add(-7 * 24 * time.Hour),
		CollectTime:   now.Add(-1 * time.Minute),
	}
	if err := gdb.Create(&pendingTax).Error; err != nil {
		t.Fatalf("create pending tax: %v", err)
	}

	const creditWorkers = 10
	const creditAmount int64 = 25
	const taxWorkers = 4

	start := make(chan struct{})
	var wg sync.WaitGroup
	var totalCollected atomic.Int64
	errs := make(chan error, creditWorkers+taxWorkers)

	for range creditWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := comp.GormDB().Transaction(func(tx *gorm.DB) error {
				return AddCurrencyTx(tx, userID, guildID, creditAmount)
			})
			if err != nil {
				errs <- err
			}
		}()
	}

	for range taxWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := collectDuePendingTaxes(comp, &guildID, now)
			if err != nil {
				errs <- err
				return
			}
			totalCollected.Add(int64(res.Collected))
		}()
	}

	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("unexpected error during concurrent tax collection and credits: %v", err)
	}

	if got := totalCollected.Load(); got != 1 {
		t.Fatalf("expected exactly 1 tax collection across workers, got %d", got)
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("query currency: %v", err)
	}
	wantPoints := int64(1000) + creditWorkers*creditAmount - 100
	if cur.Points != wantPoints {
		t.Errorf("expected balance %d (all concurrent credits preserved with single tax deduction), got %d", wantPoints, cur.Points)
	}
}

func TestTaxCollection_ExemptionsAndNonNegativeClamp(t *testing.T) {
	comp, gdb := setupTaxConcurrencyTestDB(t)

	guildID := snowflake.ID(9440)
	belowBaseUser := snowflake.ID(9441)
	missingBalanceUser := snowflake.ID(9442)
	clampUser := snowflake.ID(9443)
	now := time.Now().Truncate(time.Second)

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: belowBaseUser})
	_ = gdb.Create(&models.User{ID: missingBalanceUser})
	_ = gdb.Create(&models.User{ID: clampUser})
	_ = gdb.Create(&models.Currency{UserID: belowBaseUser, GuildID: guildID, Points: 400})
	_ = gdb.Create(&models.Currency{UserID: clampUser, GuildID: guildID, Points: 50})

	belowTax := models.CurrencyPendingTax{
		ID:            uuid.New(),
		GuildID:       guildID,
		UserID:        belowBaseUser,
		BasePoints:    500,
		TaxAmount:     50,
		CalculateTime: now.Add(-7 * 24 * time.Hour),
		CollectTime:   now.Add(-1 * time.Minute),
	}
	missingTax := models.CurrencyPendingTax{
		ID:            uuid.New(),
		GuildID:       guildID,
		UserID:        missingBalanceUser,
		BasePoints:    500,
		TaxAmount:     50,
		CalculateTime: now.Add(-7 * 24 * time.Hour),
		CollectTime:   now.Add(-1 * time.Minute),
	}
	clampTax := models.CurrencyPendingTax{
		ID:            uuid.New(),
		GuildID:       guildID,
		UserID:        clampUser,
		BasePoints:    50,
		TaxAmount:     80,
		CalculateTime: now.Add(-7 * 24 * time.Hour),
		CollectTime:   now.Add(-1 * time.Minute),
	}
	for _, txRow := range []models.CurrencyPendingTax{belowTax, missingTax, clampTax} {
		if err := gdb.Create(&txRow).Error; err != nil {
			t.Fatalf("create pending tax: %v", err)
		}
	}

	res, err := collectDuePendingTaxes(comp, &guildID, now)
	if err != nil {
		t.Fatalf("collectDuePendingTaxes failed: %v", err)
	}
	if res.Collected != 1 || res.Exempted != 1 {
		t.Fatalf("expected collected=1, exempted=1 (missing currency row marked exempted without incrementing count); got collected=%d, exempted=%d", res.Collected, res.Exempted)
	}

	var exemptedDBCount int64
	if err := gdb.Model(&models.CurrencyPendingTax{}).Where("guild_id = ? AND exempted = ?", guildID, true).Count(&exemptedDBCount).Error; err != nil {
		t.Fatalf("count exempted rows: %v", err)
	}
	if exemptedDBCount != 2 {
		t.Fatalf("expected 2 exempted rows in DB (belowBase + missingBalance), got %d", exemptedDBCount)
	}

	// Second run must report 0/0.
	res2, err := collectDuePendingTaxes(comp, &guildID, now)
	if err != nil {
		t.Fatalf("second collectDuePendingTaxes failed: %v", err)
	}
	if res2.Collected != 0 || res2.Exempted != 0 {
		t.Fatalf("expected second run to report 0/0, got collected=%d, exempted=%d", res2.Collected, res2.Exempted)
	}

	var belowCur, clampCur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", belowBaseUser, guildID).First(&belowCur).Error; err != nil {
		t.Fatalf("query belowBaseUser currency: %v", err)
	}
	if belowCur.Points != 400 {
		t.Errorf("expected exempted user balance to remain 400, got %d", belowCur.Points)
	}
	if err := gdb.Where("user_id = ? AND guild_id = ?", clampUser, guildID).First(&clampCur).Error; err != nil {
		t.Fatalf("query clampUser currency: %v", err)
	}
	if clampCur.Points != 0 {
		t.Errorf("expected clamped balance to be 0, got %d", clampCur.Points)
	}
}

func TestTaxTransactions_SQLStatements(t *testing.T) {
	counter := &currencySQLCounter{}
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: counter,
	})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{
		&models.User{},
		&models.Guild{},
		&models.Currency{},
		&models.CurrencyTaxConfig{},
		&models.CurrencyPendingTax{},
	} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})

	guildID := snowflake.ID(9450)
	userID := snowflake.ID(9451)
	now := time.Now().Truncate(time.Second)

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})
	_ = gdb.Create(&models.CurrencyTaxConfig{
		GuildID:      guildID,
		Rate:         10,
		IntervalDays: 7,
		NextTaxTime:  now.Add(-1 * time.Minute),
		Enabled:      true,
	})

	counter.reset()
	created, err := determineGuildTax(comp, guildID, now, false, false)
	if err != nil {
		t.Fatalf("determineGuildTax failed: %v", err)
	}
	if created != 1 {
		t.Fatalf("expected 1 created pending tax, got %d", created)
	}

	var sawTargetedConfigUpdate bool
	for _, s := range counter.snapshot() {
		u := strings.ToUpper(strings.TrimSpace(s))
		if strings.HasPrefix(u, "UPDATE") && strings.Contains(u, "`CURRENCY_TAX_CONFIGS`") {
			if strings.Contains(u, "`RATE`") || strings.Contains(u, "`ENABLED`") || strings.Contains(u, "`BRACKETS`") {
				t.Fatalf("expected determination to update only next_tax_time, got full-struct update: %s", s)
			}
			if strings.Contains(u, "`NEXT_TAX_TIME`") {
				sawTargetedConfigUpdate = true
			}
		}
	}
	if !sawTargetedConfigUpdate {
		t.Fatalf("expected targeted UPDATE of next_tax_time on currency_tax_configs, got stmts=%v", counter.snapshot())
	}

	// Make the pending tax due and inspect collection SQL statements.
	if err := gdb.Model(&models.CurrencyPendingTax{}).Where("guild_id = ?", guildID).Update("collect_time", now.Add(-1*time.Minute)).Error; err != nil {
		t.Fatalf("update collect_time: %v", err)
	}

	counter.reset()
	res, err := collectDuePendingTaxes(comp, &guildID, now)
	if err != nil {
		t.Fatalf("collectDuePendingTaxes failed: %v", err)
	}
	if res.Collected != 1 || res.Exempted != 0 {
		t.Fatalf("expected collected=1, exempted=0; got %+v", res)
	}

	var sawConditionalClaim, sawAtomicDeduct bool
	for _, s := range counter.snapshot() {
		u := strings.ToUpper(strings.TrimSpace(s))
		if strings.HasPrefix(u, "UPDATE") && strings.Contains(u, "`CURRENCY_PENDING_TAXES`") {
			if strings.Contains(u, "COLLECTED =") && strings.Contains(u, "EXEMPTED =") {
				sawConditionalClaim = true
			}
		}
		if strings.HasPrefix(u, "UPDATE") && strings.Contains(u, "`CURRENCIES`") {
			if strings.Contains(u, "CASE WHEN POINTS >") {
				sawAtomicDeduct = true
			}
		}
	}
	if !sawConditionalClaim {
		t.Fatalf("expected conditional claim UPDATE on currency_pending_taxes, got stmts=%v", counter.snapshot())
	}
	if !sawAtomicDeduct {
		t.Fatalf("expected atomic CASE WHEN deduction UPDATE on currencies, got stmts=%v", counter.snapshot())
	}
}

func TestAddCurrencyBatchTx_ValidationAndEdgeCases(t *testing.T) {
	gdb, counter := setupCountingSQLiteDB(t,
		&models.User{},
		&models.Guild{},
		&models.Currency{},
		&models.CurrencySeason{},
		&models.CurrencySeasonUser{},
	)

	guildID := snowflake.ID(7001)
	existingUser := snowflake.ID(1001)
	optedOutUser := snowflake.ID(1002)
	missingUser := snowflake.ID(1003)

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: existingUser, DMEnabled: true})
	_ = gdb.Create(&models.User{ID: optedOutUser, DMEnabled: false})
	_ = gdb.Create(&models.Currency{UserID: existingUser, GuildID: guildID, Points: 50})
	// Note: Create with DMEnabled=false needs Select or Update because of default:true tag.
	if err := gdb.Model(&models.User{}).Where("id = ?", optedOutUser).Update("dm_enabled", false).Error; err != nil {
		t.Fatalf("set optedOutUser dm_enabled=false: %v", err)
	}

	season := models.CurrencySeason{
		ID:        uuid.New(),
		GuildID:   guildID,
		Name:      "Batch Season",
		StartTime: time.Now().Add(-time.Hour),
		EndTime:   time.Now().Add(time.Hour),
		IsActive:  true,
		Criteria:  "earned",
	}
	if err := gdb.Create(&season).Error; err != nil {
		t.Fatalf("create season: %v", err)
	}

	// 1. Empty and all-zero slices execute zero SQL statements.
	counter.reset()
	if err := AddCurrencyBatchTx(gdb, guildID, nil); err != nil {
		t.Fatalf("empty batch failed: %v", err)
	}
	if err := AddCurrencyBatchTx(gdb, guildID, []CurrencyCredit{{UserID: existingUser, Amount: 0}}); err != nil {
		t.Fatalf("all-zero batch failed: %v", err)
	}
	if got := counter.count(); got != 0 {
		t.Fatalf("expected 0 SQL statements for empty/zero batch, got %d: %v", got, counter.snapshot())
	}

	// 2. Negative amount anywhere (including mixed with positive or same UserID) rejects before any SQL write.
	counter.reset()
	err := AddCurrencyBatchTx(gdb, guildID, []CurrencyCredit{
		{UserID: existingUser, Amount: 100},
		{UserID: existingUser, Amount: -1},
	})
	if err == nil {
		t.Fatal("expected error for negative credit in batch, got nil")
	}
	if got := counter.count(); got != 0 {
		t.Fatalf("expected 0 SQL statements on negative validation failure, got %d: %v", got, counter.snapshot())
	}

	// 3. Duplicate user ID overflow rejects before any SQL write.
	counter.reset()
	err = AddCurrencyBatchTx(gdb, guildID, []CurrencyCredit{
		{UserID: existingUser, Amount: math.MaxInt64 - 10},
		{UserID: existingUser, Amount: 20},
	})
	if err == nil {
		t.Fatal("expected error for int64 overflow in duplicate credits, got nil")
	}
	if got := counter.count(); got != 0 {
		t.Fatalf("expected 0 SQL statements on overflow validation failure, got %d: %v", got, counter.snapshot())
	}

	// 4. Valid batch merges duplicates, skips zeros, preserves opted-out user's DMEnabled=false,
	// creates missing user with DMEnabled=true, and updates currencies + active season points.
	counter.reset()
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		return AddCurrencyBatchTx(tx, guildID, []CurrencyCredit{
			{UserID: missingUser, Amount: 30},
			{UserID: existingUser, Amount: 0},
			{UserID: optedOutUser, Amount: 40},
			{UserID: existingUser, Amount: 25},
			{UserID: existingUser, Amount: 15},
		})
	}); err != nil {
		t.Fatalf("AddCurrencyBatchTx failed: %v", err)
	}

	// Check balances.
	expectedBalances := map[snowflake.ID]int64{
		existingUser: 50 + 25 + 15,
		optedOutUser: 40,
		missingUser:  30,
	}
	for uid, want := range expectedBalances {
		var cur models.Currency
		if err := gdb.Where("user_id = ? AND guild_id = ?", uid, guildID).First(&cur).Error; err != nil {
			t.Fatalf("get currency for %d: %v", uid, err)
		}
		if cur.Points != want {
			t.Errorf("user %d balance: want %d, got %d", uid, want, cur.Points)
		}
	}

	// Check season points.
	expectedSeason := map[snowflake.ID]int64{
		existingUser: 40,
		optedOutUser: 40,
		missingUser:  30,
	}
	for uid, want := range expectedSeason {
		var su models.CurrencySeasonUser
		if err := gdb.Where("season_id = ? AND user_id = ?", season.ID, uid).First(&su).Error; err != nil {
			t.Fatalf("get season user for %d: %v", uid, err)
		}
		if su.PointsEarned != want {
			t.Errorf("user %d season points: want %d, got %d", uid, want, su.PointsEarned)
		}
	}

	// Check DMEnabled preservation for existing opted-out user and default true for newly created user.
	var uOptOut, uMissing models.User
	if err := gdb.First(&uOptOut, "id = ?", optedOutUser).Error; err != nil {
		t.Fatalf("fetch optedOutUser: %v", err)
	}
	if uOptOut.DMEnabled {
		t.Errorf("expected existing opted-out user to retain DMEnabled=false")
	}
	if err := gdb.First(&uMissing, "id = ?", missingUser).Error; err != nil {
		t.Fatalf("fetch missingUser: %v", err)
	}
	if !uMissing.DMEnabled {
		t.Errorf("expected newly created user to have DMEnabled=true")
	}
}

func TestAddCurrencyBatchTx_ChunkingAndQueryCount(t *testing.T) {
	gdb, counter := setupCountingSQLiteDB(t,
		&models.User{},
		&models.Guild{},
		&models.Currency{},
		&models.CurrencySeason{},
		&models.CurrencySeasonUser{},
	)

	guildID := snowflake.ID(7002)
	_ = gdb.Create(&models.Guild{ID: guildID})
	season := models.CurrencySeason{
		ID:        uuid.New(),
		GuildID:   guildID,
		Name:      "Chunk Season",
		StartTime: time.Now().Add(-time.Hour),
		EndTime:   time.Now().Add(time.Hour),
		IsActive:  true,
		Criteria:  "earned",
	}
	if err := gdb.Create(&season).Error; err != nil {
		t.Fatalf("create season: %v", err)
	}

	const nUsers = 150 // 2 chunks (100 + 50)
	credits := make([]CurrencyCredit, nUsers)
	for i := range nUsers {
		uid := snowflake.ID(20000 + nUsers - i) // intentionally reverse order
		if i%2 == 0 {
			_ = gdb.Create(&models.User{ID: uid, DMEnabled: true})
			_ = gdb.Create(&models.Currency{UserID: uid, GuildID: guildID, Points: 10})
			_ = gdb.Create(&models.CurrencySeasonUser{SeasonID: season.ID, UserID: uid, GuildID: guildID, PointsEarned: -5})
		}
		credits[i] = CurrencyCredit{UserID: uid, Amount: int64(i + 1)}
	}

	counter.reset()
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		return AddCurrencyBatchTx(tx, guildID, credits)
	}); err != nil {
		t.Fatalf("AddCurrencyBatchTx(150) failed: %v", err)
	}

	// 1 active season SELECT + 2 chunks * 3 upserts (users, currencies, currency_season_users) = 7 statements.
	stmts := counter.snapshot()
	if len(stmts) > 10 {
		t.Fatalf("expected <= 10 SQL statements for 2 chunks (150 users), got %d: %v", len(stmts), stmts)
	}

	for i := range nUsers {
		uid := snowflake.ID(20000 + nUsers - i)
		wantBal := int64(i + 1)
		wantSeason := int64(i + 1)
		if i%2 == 0 {
			wantBal += 10
			wantSeason -= 5
		}
		var cur models.Currency
		if err := gdb.Where("user_id = ? AND guild_id = ?", uid, guildID).First(&cur).Error; err != nil {
			t.Fatalf("get currency for %d: %v", uid, err)
		}
		if cur.Points != wantBal {
			t.Fatalf("user %d balance: want %d, got %d", uid, wantBal, cur.Points)
		}
		var su models.CurrencySeasonUser
		if err := gdb.Where("season_id = ? AND user_id = ?", season.ID, uid).First(&su).Error; err != nil {
			t.Fatalf("get season user for %d: %v", uid, err)
		}
		if su.PointsEarned != wantSeason {
			t.Fatalf("user %d season points: want %d, got %d", uid, wantSeason, su.PointsEarned)
		}
	}
}

func TestAddCurrencyBatchTx_MySQLDryRunSQL(t *testing.T) {
	counter := &sqlCounterLogger{}
	dryDB, err := gorm.Open(mysql.New(mysql.Config{
		Conn:                      noopDryRunConnPool{},
		SkipInitializeWithVersion: true,
	}), &gorm.Config{
		DryRun: true,
		Logger: counter,
	})
	if err != nil {
		t.Fatalf("failed to open mysql dry-run db: %v", err)
	}

	guildID := snowflake.ID(7003)
	credits := []CurrencyCredit{
		{UserID: snowflake.ID(3002), Amount: 20},
		{UserID: snowflake.ID(3001), Amount: 10},
	}

	counter.reset()
	if err := AddCurrencyBatchTx(dryDB, guildID, credits); err != nil {
		t.Fatalf("AddCurrencyBatchTx dry-run failed: %v", err)
	}

	var sawUsersUpsert, sawCurrencyUpsert, sawSeasonUpsert bool
	for _, s := range counter.snapshot() {
		u := strings.ToUpper(s)
		switch {
		case strings.Contains(u, "`USERS`") && strings.Contains(u, "ON DUPLICATE KEY UPDATE"):
			sawUsersUpsert = true
		case strings.Contains(u, "`CURRENCIES`") && strings.Contains(u, "ON DUPLICATE KEY UPDATE") && strings.Contains(u, "POINTS + VALUES(POINTS)"):
			sawCurrencyUpsert = true
		case strings.Contains(u, "`CURRENCY_SEASON_USERS`") && strings.Contains(u, "ON DUPLICATE KEY UPDATE") && strings.Contains(u, "POINTS_EARNED + VALUES(POINTS_EARNED)"):
			sawSeasonUpsert = true
		}
	}
	if !sawUsersUpsert {
		t.Errorf("expected MySQL users ON DUPLICATE KEY UPDATE, got: %v", counter.snapshot())
	}
	if !sawCurrencyUpsert {
		t.Errorf("expected MySQL currencies ON DUPLICATE KEY UPDATE with points + VALUES(points), got: %v", counter.snapshot())
	}
	if !sawSeasonUpsert {
		t.Errorf("expected MySQL currency_season_users ON DUPLICATE KEY UPDATE with points_earned + VALUES(points_earned), got: %v", counter.snapshot())
	}
}
