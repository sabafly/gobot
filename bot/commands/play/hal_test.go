package play

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
)

func setupHALTestDB(t *testing.T, dbName string) (*gorm.DB, *components.Components) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), dbName)
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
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

func TestHALPlay_Same(t *testing.T) {
	// Mock the random card function to control the outcomes deterministically.
	originalRandomCard := randomCardFunc
	originalRandomCardWithoutJoker := randomCardWithoutJokerFunc
	t.Cleanup(func() {
		randomCardFunc = originalRandomCard
		randomCardWithoutJokerFunc = originalRandomCardWithoutJoker
	})

	// Test Case 1: Same suit and same number (SAME guess succeeds)
	t.Run("SameSuit_SameNumber", func(t *testing.T) {
		randomCardFunc = func() Card {
			return NewCard(CardSuitSpades, 5)
		}

		data := &HALData{
			currentPoint: 10.0,
			multiplier:   2.0,
			currentCard:  NewCard(CardSuitSpades, 5), // start with Spade 5
			startOption:  HALStartOption{Multiplier: 1.0, MaxTurns: 99},
		}

		finishState := HALPlay(data, HALResultSame)
		if finishState != HALFinishStateNone {
			t.Errorf("expected finishState to be HALFinishStateNone, got %v", finishState)
		}
		if data.lastResult != HALResultSame {
			t.Errorf("expected lastResult to be HALResultSame, got %v", data.lastResult)
		}

		expectedMultiplier := 2.0 + float64(data.currentCard.Number())*1.0
		if data.multiplier != expectedMultiplier {
			t.Errorf("expected multiplier %f, got %f", expectedMultiplier, data.multiplier)
		}

		expectedPoints := 10.0 * float64(data.currentCard.Number()) * 1.5
		if data.currentPoint != expectedPoints {
			t.Errorf("expected points %f (same suit), got %f", expectedPoints, data.currentPoint)
		}
	})

	// Test Case 2: Different suit and same number (SAME guess succeeds)
	t.Run("DiffSuit_SameNumber", func(t *testing.T) {
		randomCardFunc = func() Card {
			return NewCard(CardSuitHearts, 5)
		}

		data := &HALData{
			currentPoint: 10.0,
			multiplier:   2.0,
			currentCard:  NewCard(CardSuitSpades, 5), // start with Spade 5
			startOption:  HALStartOption{Multiplier: 1.0, MaxTurns: 99},
		}

		finishState := HALPlay(data, HALResultSame)
		if finishState != HALFinishStateNone {
			t.Errorf("expected finishState to be HALFinishStateNone, got %v", finishState)
		}
		if data.lastResult != HALResultSame {
			t.Errorf("expected lastResult to be HALResultSame, got %v", data.lastResult)
		}

		expectedMultiplier := 2.0 + float64(data.currentCard.Number())*1.0
		if data.multiplier != expectedMultiplier {
			t.Errorf("expected multiplier %f, got %f", expectedMultiplier, data.multiplier)
		}

		expectedPoints := 10.0
		if data.currentPoint != expectedPoints {
			t.Errorf("expected points %f (diff suit), got %f", expectedPoints, data.currentPoint)
		}
	})
}

func TestHAL_ConcurrentCancelCreditsOnce(t *testing.T) {
	gdb, c := setupHALTestDB(t, "hal_cancel.db")

	guildID := snowflake.ID(9999)
	userID := snowflake.ID(1111)
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 0})

	data := NewHALData(userID)
	data.started = true
	data.currentPoint = 1000
	hal_values.Set(data.id, data)
	t.Cleanup(func() {
		hal_values.Delete(data.id)
		deleteHALLock(data.id)
	})

	cmd := buildCommand()
	cancelHandler := cmd.ComponentHandlers["play:hal_cancel"].Handler()

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		ev := makeVerifyButtonEvent(t, guildID, userID, "play:hal_cancel:"+data.id.String())
		go func(e *events.ComponentInteractionCreate) {
			defer wg.Done()
			<-start
			_ = cancelHandler(c, e)
		}(ev)
	}
	close(start)
	wg.Wait()

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to fetch user currency: %v", err)
	}
	if cur.Points != 1000 {
		t.Errorf("expected user points to be 1000 (single payout), got %d", cur.Points)
	}

	if _, ok := hal_values.Get(data.id); ok {
		t.Errorf("expected session %s to be deleted from hal_values", data.id)
	}

	halLocksMu.Lock()
	_, lockExists := halLocks[data.id]
	halLocksMu.Unlock()
	if lockExists {
		t.Errorf("expected lock entry for session %s to be cleaned up", data.id)
	}
}

func TestHAL_ConcurrentStartDeductsOnce(t *testing.T) {
	gdb, c := setupHALTestDB(t, "hal_start_same_session.db")

	guildID := snowflake.ID(9999)
	userID := snowflake.ID(2222)
	cost := HALStartOptions[0].Cost
	initialPoints := cost * 10
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: initialPoints})

	data := NewHALData(userID)
	hal_values.Set(data.id, data)
	t.Cleanup(func() {
		hal_values.Delete(data.id)
		deleteHALLock(data.id)
	})

	cmd := buildCommand()
	startHandler := cmd.ComponentHandlers["play:hal_start"].Handler()

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		ev := makeVerifyButtonEvent(t, guildID, userID, "play:hal_start:"+data.id.String())
		go func(e *events.ComponentInteractionCreate) {
			defer wg.Done()
			<-start
			_ = startHandler(c, e)
		}(ev)
	}
	close(start)
	wg.Wait()

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to fetch user currency: %v", err)
	}
	expectedPoints := initialPoints - cost
	if cur.Points != expectedPoints {
		t.Errorf("expected user points to be %d (single deduction of %d), got %d", expectedPoints, cost, cur.Points)
	}

	stored, ok := hal_values.Get(data.id)
	if !ok {
		t.Fatalf("expected session %s to remain in hal_values after start", data.id)
	}
	if !stored.started {
		t.Errorf("expected session %s to be marked started", data.id)
	}
}

func TestHAL_ConcurrentStartMultipleSessionsNoOverdraft(t *testing.T) {
	gdb, c := setupHALTestDB(t, "hal_start_multi_session.db")

	guildID := snowflake.ID(9999)
	userID := snowflake.ID(3333)
	cost := HALStartOptions[0].Cost
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: cost})

	const workers = 6
	sessions := make([]*HALData, workers)
	for i := 0; i < workers; i++ {
		d := NewHALData(userID)
		hal_values.Set(d.id, d)
		sessions[i] = d
		sessionID := d.id
		t.Cleanup(func() {
			hal_values.Delete(sessionID)
			deleteHALLock(sessionID)
		})
	}

	cmd := buildCommand()
	startHandler := cmd.ComponentHandlers["play:hal_start"].Handler()

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		ev := makeVerifyButtonEvent(t, guildID, userID, "play:hal_start:"+sessions[i].id.String())
		go func(e *events.ComponentInteractionCreate) {
			defer wg.Done()
			<-start
			_ = startHandler(c, e)
		}(ev)
	}
	close(start)
	wg.Wait()

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to fetch user currency: %v", err)
	}
	if cur.Points < 0 {
		t.Errorf("expected non-negative balance (no overdraft), got %d", cur.Points)
	}
	if cur.Points != 0 {
		t.Errorf("expected balance to be 0 after exactly one session started, got %d", cur.Points)
	}

	startedCount := 0
	for _, s := range sessions {
		if s.started {
			startedCount++
		}
	}
	if startedCount != 1 {
		t.Errorf("expected exactly 1 session to start, got %d", startedCount)
	}
}

func TestHAL_UnstartedSessionCannotPlayOrCancel(t *testing.T) {
	gdb, c := setupHALTestDB(t, "hal_unstarted.db")

	guildID := snowflake.ID(9999)
	userID := snowflake.ID(4444)
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 0})

	data := NewHALData(userID)
	data.currentPoint = 500
	hal_values.Set(data.id, data)
	t.Cleanup(func() {
		hal_values.Delete(data.id)
		deleteHALLock(data.id)
	})

	cmd := buildCommand()
	for _, action := range []string{"play:hal_high", "play:hal_low", "play:hal_same", "play:hal_cancel"} {
		ev := makeVerifyButtonEvent(t, guildID, userID, action+":"+data.id.String())
		if err := cmd.ComponentHandlers[action].Handler()(c, ev); err != nil {
			t.Fatalf("%s returned unexpected error: %v", action, err)
		}
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to fetch user currency: %v", err)
	}
	if cur.Points != 0 {
		t.Errorf("expected no payout for unstarted session, got %d", cur.Points)
	}
	if data.turn != 0 {
		t.Errorf("expected turn to remain 0 for unstarted session, got %d", data.turn)
	}
}

func TestHAL_InvalidCustomIDDoesNotPanic(t *testing.T) {
	_, c := setupHALTestDB(t, "hal_invalid_id.db")

	guildID := snowflake.ID(9999)
	userID := snowflake.ID(5555)
	cmd := buildCommand()

	for _, action := range []string{"play:hal_select_opt", "play:hal_start", "play:hal_high", "play:hal_low", "play:hal_same", "play:hal_cancel"} {
		for _, customID := range []string{action, action + ":not-a-valid-uuid"} {
			ev := makeVerifyButtonEvent(t, guildID, userID, customID)
			if err := cmd.ComponentHandlers[action].Handler()(c, ev); err == nil {
				t.Errorf("expected error for %s with customID %q, got nil", action, customID)
			}
		}
	}
}
