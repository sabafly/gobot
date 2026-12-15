package play

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/commands/currency"
	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
)

func setupSlotTestDB(t *testing.T, dbName string) (*gorm.DB, *components.Components) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), dbName)
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	dbWrapper := &database.DB{DB: gdb}
	c := components.New(context.Background(), components.Config{}, dbWrapper)
	return gdb, c
}

func newTestSlotData(userID, guildID snowflake.ID, status SlotStatus) *SlotData {
	return &SlotData{
		ID:      uuid.New(),
		UserID:  userID,
		GuildID: guildID,
		Status:  status,
		LastReels: [3][3]string{
			{"🍇", "🔔", "🍒"},
			{"🔄", "7️⃣", "🍇"},
			{"🤡", "⬛", "🔄"},
		},
	}
}

func TestSlotPlay_InsufficientPointsLeavesStateUnchanged(t *testing.T) {
	gdb, c := setupSlotTestDB(t, "slot_insufficient.db")

	guildID := snowflake.ID(9999)
	userID := snowflake.ID(1111)
	missingUserID := snowflake.ID(2222)
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 2})

	activeSeason := models.CurrencySeason{
		ID:        uuid.New(),
		GuildID:   guildID,
		Name:      "Slot Season",
		StartTime: time.Now().Add(-1 * time.Hour),
		EndTime:   time.Now().Add(1 * time.Hour),
		IsActive:  true,
		Criteria:  "earned",
	}
	if err := gdb.Create(&activeSeason).Error; err != nil {
		t.Fatalf("failed to create active season: %v", err)
	}

	// Normal spin costs 3, user only has 2
	data := newTestSlotData(userID, guildID, SlotStatusNormal)
	before := *data

	reason, err := SlotPlay(c, data)
	if err != nil {
		t.Fatalf("expected nil error on insufficient points, got %v", err)
	}
	if reason != "insufficient_points" {
		t.Fatalf("expected reason 'insufficient_points', got %q", reason)
	}
	if *data != before {
		t.Errorf("expected SlotData to remain unchanged, got %+v (want %+v)", *data, before)
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to fetch currency: %v", err)
	}
	if cur.Points != 2 {
		t.Errorf("expected balance to remain 2, got %d", cur.Points)
	}

	var seasonCount int64
	if err := gdb.Model(&models.CurrencySeasonUser{}).Where("season_id = ?", activeSeason.ID).Count(&seasonCount).Error; err != nil {
		t.Fatalf("failed to count season rows: %v", err)
	}
	if seasonCount != 0 {
		t.Errorf("expected 0 season user rows, got %d", seasonCount)
	}

	// User with no currency row at all
	missingData := newTestSlotData(missingUserID, guildID, SlotStatusNormal)
	missingBefore := *missingData
	reason, err = SlotPlay(c, missingData)
	if err != nil {
		t.Fatalf("expected nil error for missing user, got %v", err)
	}
	if reason != "insufficient_points" {
		t.Fatalf("expected 'insufficient_points' for missing user, got %q", reason)
	}
	if *missingData != missingBefore {
		t.Errorf("expected missing user's SlotData to remain unchanged")
	}
	var missingCount int64
	if err := gdb.Model(&models.Currency{}).Where("user_id = ? AND guild_id = ?", missingUserID, guildID).Count(&missingCount).Error; err != nil {
		t.Fatalf("failed to count missing user currency rows: %v", err)
	}
	if missingCount != 0 {
		t.Errorf("expected 0 currency rows for missing user, got %d", missingCount)
	}
}

func TestSlotPlay_DebitsCostAndCreditsWinWithSeasonTracking(t *testing.T) {
	gdb, c := setupSlotTestDB(t, "slot_season.db")

	guildID := snowflake.ID(9999)
	userID := snowflake.ID(3333)
	const initialPoints int64 = 100
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: initialPoints})

	activeSeason := models.CurrencySeason{
		ID:        uuid.New(),
		GuildID:   guildID,
		Name:      "Slot Active Season",
		StartTime: time.Now().Add(-1 * time.Hour),
		EndTime:   time.Now().Add(1 * time.Hour),
		IsActive:  true,
		Criteria:  "earned",
	}
	if err := gdb.Create(&activeSeason).Error; err != nil {
		t.Fatalf("failed to create active season: %v", err)
	}

	// 1. GoGo BB spin (cost = 3, deterministic win = 15, net = +12)
	gogoData := newTestSlotData(userID, guildID, SlotStatusGogo)
	gogoData.BonusType = "BB"
	gogoData.GogoLit = true
	reason, err := SlotPlay(c, gogoData)
	if err != nil || reason != "" {
		t.Fatalf("GoGo SlotPlay failed: reason=%q err=%v", reason, err)
	}
	if gogoData.Status != SlotStatusBB || gogoData.LastSpinWin != 15 || gogoData.TotalSpent != 3 || gogoData.TotalWon != 15 {
		t.Fatalf("unexpected GoGo SlotData: %+v", gogoData)
	}

	// 2. BB bonus spin (cost = 1, deterministic win = 15, net = +14)
	reason, err = SlotPlay(c, gogoData)
	if err != nil || reason != "" {
		t.Fatalf("BB SlotPlay failed: reason=%q err=%v", reason, err)
	}
	if gogoData.LastSpinWin != 15 || gogoData.TotalSpent != 4 || gogoData.TotalWon != 30 {
		t.Fatalf("unexpected BB SlotData: %+v", gogoData)
	}

	// 3. Normal spin (cost = 3, random win >= 0)
	normalData := newTestSlotData(userID, guildID, SlotStatusNormal)
	reason, err = SlotPlay(c, normalData)
	if err != nil || reason != "" {
		t.Fatalf("Normal SlotPlay failed: reason=%q err=%v", reason, err)
	}

	expectedNet := (gogoData.TotalWon - gogoData.TotalSpent) + (normalData.TotalWon - normalData.TotalSpent)
	expectedBalance := initialPoints + expectedNet

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to fetch currency: %v", err)
	}
	if cur.Points != expectedBalance {
		t.Errorf("expected balance %d, got %d", expectedBalance, cur.Points)
	}

	var su models.CurrencySeasonUser
	if err := gdb.Where("season_id = ? AND user_id = ?", activeSeason.ID, userID).First(&su).Error; err != nil {
		t.Fatalf("failed to fetch season user: %v", err)
	}
	if su.PointsEarned != expectedNet {
		t.Errorf("expected season PointsEarned %d, got %d", expectedNet, su.PointsEarned)
	}
}

func TestSlotPlay_ConcurrentSpinsAndDeductCurrencyTx(t *testing.T) {
	gdb, c := setupSlotTestDB(t, "slot_concurrent.db")

	guildID := snowflake.ID(9999)
	userID := snowflake.ID(4444)
	const initialBalance int64 = 6
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: initialBalance})

	activeSeason := models.CurrencySeason{
		ID:        uuid.New(),
		GuildID:   guildID,
		Name:      "Concurrent Slot Season",
		StartTime: time.Now().Add(-1 * time.Hour),
		EndTime:   time.Now().Add(1 * time.Hour),
		IsActive:  true,
		Criteria:  "earned",
	}
	if err := gdb.Create(&activeSeason).Error; err != nil {
		t.Fatalf("failed to create active season: %v", err)
	}

	const slotWorkers = 8
	const deductWorkers = 4
	const deductAmount int64 = 3

	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var totalNet int64
	var slotSuccesses int
	var deductSuccesses int
	var errList []error

	// Spawn parallel SlotPlay calls across separate sessions for the same user
	for i := 0; i < slotWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data := newTestSlotData(userID, guildID, SlotStatusNormal)
			<-start
			reason, err := SlotPlay(c, data)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errList = append(errList, err)
				return
			}
			switch reason {
			case "":
				slotSuccesses++
				totalNet += data.TotalWon - data.TotalSpent
			case "insufficient_points":
				if data.TotalSpins != 0 || data.TotalSpent != 0 || data.TotalWon != 0 {
					t.Errorf("expected unchanged SlotData on insufficient_points, got %+v", data)
				}
			default:
				t.Errorf("unexpected SlotPlay reason: %q", reason)
			}
		}()
	}

	// Spawn parallel DeductCurrencyTx calls for the same user
	for i := 0; i < deductWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			txErr := gdb.Transaction(func(tx *gorm.DB) error {
				return currency.DeductCurrencyTx(tx, userID, guildID, deductAmount)
			})
			mu.Lock()
			defer mu.Unlock()
			if txErr == nil {
				deductSuccesses++
				totalNet -= deductAmount
			} else if !errors.Is(txErr, currency.ErrInsufficientPoints) {
				errList = append(errList, txErr)
			}
		}()
	}

	close(start)
	wg.Wait()

	if len(errList) > 0 {
		t.Fatalf("unexpected concurrent errors: %v", errList)
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to fetch final currency: %v", err)
	}
	if cur.Points < 0 {
		t.Fatalf("balance underflowed to negative: %d", cur.Points)
	}

	expectedBalance := initialBalance + totalNet
	if cur.Points != expectedBalance {
		t.Errorf("expected final balance %d (initial=%d, net=%d, slotSuccesses=%d, deductSuccesses=%d), got %d",
			expectedBalance, initialBalance, totalNet, slotSuccesses, deductSuccesses, cur.Points)
	}

	if slotSuccesses+deductSuccesses == 0 {
		t.Errorf("expected at least one concurrent operation to succeed with initial balance %d", initialBalance)
	}

	var su models.CurrencySeasonUser
	if err := gdb.Where("season_id = ? AND user_id = ?", activeSeason.ID, userID).First(&su).Error; err != nil {
		t.Fatalf("failed to fetch season user: %v", err)
	}
	if su.PointsEarned != totalNet {
		t.Errorf("expected season PointsEarned %d, got %d", totalNet, su.PointsEarned)
	}
}

func TestSlotSpinHandler_InsufficientPointsResponse(t *testing.T) {
	gdb, c := setupSlotTestDB(t, "slot_handler_insufficient.db")

	guildID := snowflake.ID(9999)
	userID := snowflake.ID(5555)
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 2})

	data := newTestSlotData(userID, guildID, SlotStatusNormal)
	slot_values.Set(data.ID, data)
	t.Cleanup(func() {
		slot_values.Delete(data.ID)
	})

	var respondedType discord.InteractionResponseType
	var respondedData discord.InteractionResponseData
	ev := makeVerifyButtonEvent(t, guildID, userID, "play:slot_spin:"+data.ID.String())
	ev.Respond = func(respType discord.InteractionResponseType, respData discord.InteractionResponseData, _ ...rest.RequestOpt) error {
		respondedType = respType
		respondedData = respData
		return nil
	}

	cmd := buildCommand()
	spinHandler := cmd.ComponentHandlers["play:slot_spin"].Handler()
	if err := spinHandler(c, ev); err != nil {
		t.Fatalf("play:slot_spin returned unexpected error: %v", err)
	}

	if respondedType != discord.InteractionResponseTypeCreateMessage {
		t.Errorf("expected InteractionResponseTypeCreateMessage, got %v", respondedType)
	}
	msgCreate, ok := respondedData.(discord.MessageCreate)
	if !ok {
		t.Fatalf("expected discord.MessageCreate response, got %T", respondedData)
	}
	if !msgCreate.Flags.Has(discord.MessageFlagEphemeral) {
		t.Errorf("expected ephemeral insufficient-points response, got flags %v", msgCreate.Flags)
	}
	if msgCreate.Content == "" {
		t.Errorf("expected non-empty localized insufficient-points message")
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to fetch currency: %v", err)
	}
	if cur.Points != 2 {
		t.Errorf("expected balance to remain 2, got %d", cur.Points)
	}
}
