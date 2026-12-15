package currency

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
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
	if len(activePending) != 1 {
		t.Fatalf("expected 1 active pending tax after overwrite, got %d", len(activePending))
	}
	if activePending[0].ID == oldActiveID || activePending[0].UserID != activeUser || activePending[0].TaxAmount != 200 {
		t.Errorf("unexpected recalculated pending tax: %+v", activePending[0])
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
			res, err := collectPendingTaxes(comp, &guildID, now)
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
			res, err := collectPendingTaxes(comp, &guildID, now)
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

	res, err := collectPendingTaxes(comp, &guildID, now)
	if err != nil {
		t.Fatalf("collectPendingTaxes failed: %v", err)
	}
	if res.Collected != 1 || res.Exempted != 2 {
		t.Fatalf("expected collected=1, exempted=2; got collected=%d, exempted=%d", res.Collected, res.Exempted)
	}

	// Second run must report 0/0.
	res2, err := collectPendingTaxes(comp, &guildID, now)
	if err != nil {
		t.Fatalf("second collectPendingTaxes failed: %v", err)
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
	res, err := collectPendingTaxes(comp, &guildID, now)
	if err != nil {
		t.Fatalf("collectPendingTaxes failed: %v", err)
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
