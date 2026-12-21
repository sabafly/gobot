package play

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
)

func TestFX_GetLiquidationPrice(t *testing.T) {
	tests := []struct {
		name      string
		direction models.FXPositionDirection
		entry     float64
		leverage  int
		want      float64
	}{
		{
			name:      "Buy 10x",
			direction: models.FXPositionDirectionBuy,
			entry:     150.0,
			leverage:  10,
			want:      138.0, // 150 * (1 - 0.8 / 10)
		},
		{
			name:      "Buy 25x",
			direction: models.FXPositionDirectionBuy,
			entry:     100.0,
			leverage:  25,
			want:      96.8, // 100 * (1 - 0.8 / 25)
		},
		{
			name:      "Sell 10x",
			direction: models.FXPositionDirectionSell,
			entry:     150.0,
			leverage:  10,
			want:      162.0, // 150 * (1 + 0.8 / 10)
		},
		{
			name:      "Sell 25x",
			direction: models.FXPositionDirectionSell,
			entry:     100.0,
			leverage:  25,
			want:      103.2, // 100 * (1 + 0.8 / 25)
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pos := &models.FXPosition{
				Direction:     tt.direction,
				EntryPrice:    tt.entry,
				Margin:        100,
				InitialMargin: 100,
				Leverage:      tt.leverage,
			}
			got := getLiquidationPrice(pos)
			if got != tt.want {
				t.Errorf("getLiquidationPrice() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFX_PnLCalculation(t *testing.T) {
	// Test BUY (Long)
	t.Run("Buy PnL Positive", func(t *testing.T) {
		pos := &models.FXPosition{
			Direction:     models.FXPositionDirectionBuy,
			EntryPrice:    160.0,
			Margin:        100,
			InitialMargin: 100,
			Leverage:      10,
		}
		currentPrice := 161.6
		pnl := getPnL(pos, currentPrice)
		if int64(pnl) != 10 {
			t.Errorf("expected PnL to be 10, got %d (raw float: %v)", int64(pnl), pnl)
		}
	})

	t.Run("Buy PnL Negative", func(t *testing.T) {
		pos := &models.FXPosition{
			Direction:     models.FXPositionDirectionBuy,
			EntryPrice:    160.0,
			Margin:        100,
			InitialMargin: 100,
			Leverage:      10,
		}
		currentPrice := 158.4
		pnl := getPnL(pos, currentPrice)
		if int64(pnl) != -10 {
			t.Errorf("expected PnL to be -10, got %d (raw float: %v)", int64(pnl), pnl)
		}
	})

	// Test SELL (Short)
	t.Run("Sell PnL Positive", func(t *testing.T) {
		pos := &models.FXPosition{
			Direction:     models.FXPositionDirectionSell,
			EntryPrice:    160.0,
			Margin:        100,
			InitialMargin: 100,
			Leverage:      10,
		}
		currentPrice := 158.4
		pnl := getPnL(pos, currentPrice)
		if int64(pnl) != 10 {
			t.Errorf("expected PnL to be 10, got %d (raw float: %v)", int64(pnl), pnl)
		}
	})

	t.Run("Sell PnL Negative", func(t *testing.T) {
		pos := &models.FXPosition{
			Direction:     models.FXPositionDirectionSell,
			EntryPrice:    160.0,
			Margin:        100,
			InitialMargin: 100,
			Leverage:      10,
		}
		currentPrice := 161.6
		pnl := getPnL(pos, currentPrice)
		if int64(pnl) != -10 {
			t.Errorf("expected PnL to be -10, got %d (raw float: %v)", int64(pnl), pnl)
		}
	})
}

func TestFX_MinRatioMarginRequirement(t *testing.T) {
	tests := []struct {
		name       string
		levIdx     int // index in fxLeverages
		points     int64
		margin     int64
		wantValid  bool
		wantMinVal int64
	}{
		{
			name:       "25x Leverage, Ratio 0.05, Margin 50 on 1000 points (Valid)",
			levIdx:     1, // 25x, ratio 0.05
			points:     1000,
			margin:     50,
			wantValid:  true,
			wantMinVal: 50,
		},
		{
			name:       "25x Leverage, Ratio 0.05, Margin 49 on 1000 points (Invalid)",
			levIdx:     1, // 25x, ratio 0.05
			points:     1000,
			margin:     49,
			wantValid:  false,
			wantMinVal: 50,
		},
		{
			name:       "50x Leverage, Ratio 0.10, Margin 100 on 1000 points (Valid)",
			levIdx:     2, // 50x, ratio 0.10
			points:     1000,
			margin:     100,
			wantValid:  true,
			wantMinVal: 100,
		},
		{
			name:       "50x Leverage, Ratio 0.10, Margin 99 on 1000 points (Invalid)",
			levIdx:     2, // 50x, ratio 0.10
			points:     1000,
			margin:     99,
			wantValid:  false,
			wantMinVal: 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opt := fxLeverages[tt.levIdx]
			minMargin := max(int64(float64(tt.points)*opt.MinRatio), 1)

			if minMargin != tt.wantMinVal {
				t.Errorf("expected minMargin to be %d, got %d", tt.wantMinVal, minMargin)
			}

			isValid := tt.margin >= minMargin
			if isValid != tt.wantValid {
				t.Errorf("expected validity to be %v, got %v (margin: %d, minMargin: %d)", tt.wantValid, isValid, tt.margin, minMargin)
			}
		})
	}
}

func TestFX_MarginCallAndAddedMargin(t *testing.T) {
	pos := &models.FXPosition{
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        100,
		InitialMargin: 100,
		Leverage:      10,
	}

	// 1. Initial liquidation price (no added margin)
	liqPrice1 := getLiquidationPrice(pos)
	if math.Abs(liqPrice1-138.0) > 1e-9 {
		t.Errorf("expected liqPrice1 to be 138.0, got %f", liqPrice1)
	}

	// 2. Add margin (so Margin becomes 200)
	pos.Margin = 200
	liqPrice2 := getLiquidationPrice(pos)
	if math.Abs(liqPrice2-123.0) > 1e-9 {
		t.Errorf("expected liqPrice2 to be 123.0, got %f", liqPrice2)
	}

	// 3. Maintenance ratio calculation:
	// Entry = 150. Current = 142.5. PnL = 100 * 10 * (142.5/150 - 1) = 1000 * (-0.05) = -50
	// Valuation = Margin (200) + PnL (-50) = 150
	// Maintenance ratio = Valuation / InitialMargin (100) * 100 = 150%
	currentPrice := 142.5
	pnl := float64(pos.GetInitialMargin()) * float64(pos.Leverage) * ((currentPrice / pos.EntryPrice) - 1.0)
	if int64(pnl) != -50 {
		t.Errorf("expected PnL to be -50, got %d (raw float: %f)", int64(pnl), pnl)
	}

	ratio := float64(pos.Margin+int64(pnl)) / float64(pos.GetInitialMargin()) * 100.0
	if int64(ratio) != 150 {
		t.Errorf("expected maintenance ratio to be 150%%, got %d%% (raw float: %f)", int64(ratio), ratio)
	}

	// 4. Test margin call trigger threshold (< 50%)
	// With Margin = 100, InitialMargin = 100:
	// Valuation < 50 => Margin + PnL < 50 => PnL < -50
	pos.Margin = 100
	pnlMC := -51.0
	ratioMC := (float64(pos.Margin) + pnlMC) / float64(pos.GetInitialMargin()) * 100.0
	isMarginCall := ratioMC < 50.0
	if !isMarginCall {
		t.Errorf("expected margin call to trigger below 50%% ratio, got ratio: %f%%", ratioMC)
	}
}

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
		switch field.GORMDataType {
		case "time":
			colType = "DATETIME"
		case "int", "uint":
			colType = "INTEGER"
		case "float":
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

func TestFX_LiquidationWithDeficitCoverage(t *testing.T) {
	// Setup SQLite in-memory DB
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	ctx := context.Background()
	c := components.New(ctx, components.Config{}, dbWrapper)

	userID := snowflake.ID(12345)
	guildID := snowflake.ID(67890)

	// Seed User, Guild, and GoPoint
	err = gdb.Create(&models.User{ID: userID}).Error
	if err != nil {
		t.Fatalf("failed to create user: %v", err)
	}
	err = gdb.Create(&models.Guild{ID: guildID}).Error
	if err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}

	// Seed initial GoPoints balance
	err = gdb.Create(&models.Currency{
		UserID:  userID,
		GuildID: guildID,
		Points:  1000,
	}).Error
	if err != nil {
		t.Fatalf("failed to create gopoints: %v", err)
	}

	// Insert positions
	// Position 1: margin 100, leverage 10 -> size 1000. Under BUY, Entry 150.
	// We will liquidate pos1.
	pos1 := &models.FXPosition{
		ID:            uuid.New(),
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        100,
		InitialMargin: 100,
		Leverage:      10,
	}
	err = gdb.Create(pos1).Error
	if err != nil {
		t.Fatalf("failed to create pos1: %v", err)
	}

	// Position 2: margin 200, leverage 10 -> size 2000. Under BUY, Entry 150.
	pos2 := &models.FXPosition{
		ID:            uuid.New(),
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        200,
		InitialMargin: 200,
		Leverage:      10,
	}
	err = gdb.Create(pos2).Error
	if err != nil {
		t.Fatalf("failed to create pos2: %v", err)
	}

	// Deficit calculations:
	// Let's liquidate pos1 at price 127.5 (pnl = -150). Deficit = 50.
	// Pos2 is at price 157.5 (pnl = +100, valuation = 300).
	// When pos1 liquidates, it should close pos2 as well because of deficit.
	// Valuation of pos2 (300) covers deficit (50), leaving 250.
	// Remaining 250 is added back to points.
	// Total points should be: initial (1000) + 250 = 1250.
	// Pos1 and pos2 should both be deleted.
	ticker := &TickerResponse{
		Data: []TickerData{
			{Symbol: "USD_JPY", Ask: "157.5", Bid: "157.5"},
		},
	}

	err = liquidatePosition(c, nil, pos1, ticker, 127.5, -150.0)
	if err != nil {
		t.Fatalf("liquidatePosition failed: %v", err)
	}

	// Verify pos1 and pos2 are deleted
	var count int64
	gdb.Model(&models.FXPosition{}).Count(&count)
	if count != 0 {
		t.Errorf("expected 0 positions remaining, got %d", count)
	}

	// Verify points balance
	var gp models.Currency
	err = gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&gp).Error
	if err != nil {
		t.Fatalf("failed to query gopoints: %v", err)
	}

	if gp.Points != 1250 {
		t.Errorf("expected points balance to be 1250, got %d", gp.Points)
	}
}

func TestFX_LiquidationWithRefund(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	ctx := context.Background()
	c := components.New(ctx, components.Config{}, dbWrapper)

	userID := snowflake.ID(12345)
	guildID := snowflake.ID(67890)

	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	// Seed position with 100 margin, 10 leverage, entry 150.0
	pos := &models.FXPosition{
		ID:            uuid.New(),
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        100,
		InitialMargin: 100,
		Leverage:      10,
	}
	_ = gdb.Create(pos)

	// Liquidate at 142.5 -> PnL = -50 -> Valuation = 50.
	// Remaining 50 should be refunded to user points.
	// Total points should be: 1000 + 50 = 1050.
	ticker := &TickerResponse{
		Data: []TickerData{
			{Symbol: "USD_JPY", Ask: "142.5", Bid: "142.5"},
		},
	}

	err = liquidatePosition(c, nil, pos, ticker, 142.5, -50.0)
	if err != nil {
		t.Fatalf("liquidatePosition failed: %v", err)
	}

	// Verify position is deleted
	var count int64
	gdb.Model(&models.FXPosition{}).Count(&count)
	if count != 0 {
		t.Errorf("expected position to be deleted, got count %d", count)
	}

	// Verify points balance is refunded
	var gp models.Currency
	err = gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&gp).Error
	if err != nil {
		t.Fatalf("failed to query gopoints: %v", err)
	}

	if gp.Points != 1050 {
		t.Errorf("expected points balance to be 1050, got %d", gp.Points)
	}
}

func TestFX_PendingOrders(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	ctx := context.Background()
	c := components.New(ctx, components.Config{}, dbWrapper)

	userID := snowflake.ID(99999)
	guildID := snowflake.ID(88888)

	// Seed User, Guild, and GoPoint
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	// 1. Create a pending LIMIT BUY order (Target: 145.000, current price is higher, e.g. 150.000)
	orderID := uuid.New()
	order := &models.FXOrder{
		ID:          orderID,
		UserID:      userID,
		GuildID:     guildID,
		Symbol:      "USD_JPY",
		Direction:   models.FXPositionDirectionBuy,
		OrderType:   "LIMIT",
		TargetPrice: 145.0,
		Margin:      100,
		Leverage:    25,
	}
	err = gdb.Create(order).Error
	if err != nil {
		t.Fatalf("failed to create order: %v", err)
	}

	// 2. Run CheckAllPositionsLiquidation with price = 146.000. It should NOT trigger.
	ticker := &TickerResponse{
		Data: []TickerData{
			{Symbol: "USD_JPY", Ask: "146.0", Bid: "146.0"},
		},
	}
	tickerCacheMu.Lock()
	tickerCache = ticker
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	err = CheckAllPositionsLiquidation(c, nil)
	if err != nil {
		t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
	}

	// Verify order still exists
	var count int64
	gdb.Model(&models.FXOrder{}).Count(&count)
	if count != 1 {
		t.Errorf("expected order to remain, count was %d", count)
	}

	// 3. Run CheckAllPositionsLiquidation with price = 144.500. It SHOULD trigger LIMIT BUY.
	ticker.Data[0].Ask = "144.5"
	ticker.Data[0].Bid = "144.5"
	tickerCacheMu.Lock()
	tickerCache = ticker
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	err = CheckAllPositionsLiquidation(c, nil)
	if err != nil {
		t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
	}

	// Verify order is deleted
	gdb.Model(&models.FXOrder{}).Count(&count)
	if count != 0 {
		t.Errorf("expected order to be deleted, count was %d", count)
	}

	// Verify position is created with correct fields
	var pos models.FXPosition
	err = gdb.First(&pos).Error
	if err != nil {
		t.Fatalf("expected position to be created: %v", err)
	}

	if pos.ID != orderID {
		t.Errorf("expected position ID to match order ID, got %s vs %s", pos.ID, orderID)
	}
	if pos.EntryPrice != 144.5 {
		t.Errorf("expected entry price to be 144.5, got %f", pos.EntryPrice)
	}
}

func TestFX_ActivePositionTPSL(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	ctx := context.Background()
	c := components.New(ctx, components.Config{}, dbWrapper)

	userID := snowflake.ID(77777)
	guildID := snowflake.ID(66666)

	// Seed User, Guild, and GoPoint
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	// 1. Create a position with BUY entry at 150.0, Margin 100, Leverage 25.
	// We set TakeProfitPrice to 155.0.
	tpPrice := 155.0
	pos := &models.FXPosition{
		ID:              uuid.New(),
		UserID:          userID,
		GuildID:         guildID,
		Symbol:          "USD_JPY",
		Direction:       models.FXPositionDirectionBuy,
		EntryPrice:      150.0,
		Margin:          100,
		InitialMargin:   100,
		Leverage:        25,
		TakeProfitPrice: &tpPrice,
	}
	err = gdb.Create(pos).Error
	if err != nil {
		t.Fatalf("failed to create position: %v", err)
	}

	// 2. Run CheckAllPositionsLiquidation with price = 152.0. It should NOT trigger.
	ticker := &TickerResponse{
		Data: []TickerData{
			{Symbol: "USD_JPY", Ask: "152.0", Bid: "152.0"},
		},
	}
	tickerCacheMu.Lock()
	tickerCache = ticker
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	err = CheckAllPositionsLiquidation(c, nil)
	if err != nil {
		t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
	}

	var count int64
	gdb.Model(&models.FXPosition{}).Count(&count)
	if count != 1 {
		t.Errorf("expected position to remain, count was %d", count)
	}

	// 3. Run CheckAllPositionsLiquidation with price = 156.0. It SHOULD trigger TP.
	ticker.Data[0].Ask = "156.0"
	ticker.Data[0].Bid = "156.0"
	tickerCacheMu.Lock()
	tickerCache = ticker
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	err = CheckAllPositionsLiquidation(c, nil)
	if err != nil {
		t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
	}

	// Verify position is deleted
	gdb.Model(&models.FXPosition{}).Count(&count)
	if count != 0 {
		t.Errorf("expected position to be deleted by TP, count was %d", count)
	}

	// Verify points balance
	// PnL at live bid (156.0): (156.0 - 150.0) / 150.0 * 100 * 25 = 100 pt.
	// Valuation: 100 + 100 = 200 pt.
	// Total points: 1000 + 200 = 1200 pt.
	var gp models.Currency
	err = gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&gp).Error
	if err != nil {
		t.Fatalf("failed to query points: %v", err)
	}
	if gp.Points != 1200 {
		t.Errorf("expected points balance to be 1200, got %d", gp.Points)
	}
}

func TestFX_PortfolioLogic(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	ctx := context.Background()
	c := components.New(ctx, components.Config{}, dbWrapper)

	userID := snowflake.ID(77777)
	guildID := snowflake.ID(66666)

	// Seed User, Guild, GoPoint
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	// 1. Check getFXPositions and getFXOrders when empty
	positions, err := getFXPositions(c, userID, guildID)
	if err != nil {
		t.Fatalf("failed to get positions: %v", err)
	}
	if len(positions) != 0 {
		t.Errorf("expected 0 positions, got %d", len(positions))
	}

	orders, err := getFXOrders(c, userID, guildID)
	if err != nil {
		t.Fatalf("failed to get orders: %v", err)
	}
	if len(orders) != 0 {
		t.Errorf("expected 0 orders, got %d", len(orders))
	}

	// 2. Add a position and an order
	pos := &models.FXPosition{
		ID:            uuid.New(),
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        100,
		InitialMargin: 100,
		Leverage:      25,
	}
	if err := gdb.Create(pos).Error; err != nil {
		t.Fatalf("failed to create position: %v", err)
	}

	order := &models.FXOrder{
		ID:          uuid.New(),
		UserID:      userID,
		GuildID:     guildID,
		Symbol:      "EUR_USD",
		Direction:   models.FXPositionDirectionSell,
		OrderType:   "LIMIT",
		TargetPrice: 1.10,
		Margin:      50,
		Leverage:    10,
	}
	if err := gdb.Create(order).Error; err != nil {
		t.Fatalf("failed to create order: %v", err)
	}

	// 3. Retrieve and verify
	positions, err = getFXPositions(c, userID, guildID)
	if err != nil {
		t.Fatalf("failed to get positions: %v", err)
	}
	if len(positions) != 1 {
		t.Errorf("expected 1 position, got %d", len(positions))
	}
	if positions[0].Symbol != "USD_JPY" {
		t.Errorf("expected symbol USD_JPY, got %s", positions[0].Symbol)
	}

	orders, err = getFXOrders(c, userID, guildID)
	if err != nil {
		t.Fatalf("failed to get orders: %v", err)
	}
	if len(orders) != 1 {
		t.Errorf("expected 1 order, got %d", len(orders))
	}
	if orders[0].Symbol != "EUR_USD" {
		t.Errorf("expected symbol EUR_USD, got %s", orders[0].Symbol)
	}
}

func TestFX_MarginCallRedirection(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	userID := snowflake.ID(77777)
	guildID := snowflake.ID(66666)

	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	// 1. Create a warned position (under margin call)
	// Leverage = 25 -> MarginCallRatio = 50.0%
	// Entry = 150.0. Bid = 145.5.
	// PnL = 100 * 25 * (145.5 / 150.0 - 1.0) = 2500 * (-0.03) = -75
	// Valuation = Margin (100) + PnL (-75) = 25
	// Ratio = 25 / 100 * 100 = 25% (under 50%)
	// Needed to reach 50% ratio:
	// initMargin = 100, opt.MarginCallRatio = 50% -> target valuation = 50.
	// Current valuation = 25.
	// needed = 50 - 25 = 25.
	warnedPos := &models.FXPosition{
		ID:            uuid.New(),
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        100,
		InitialMargin: 100,
		Leverage:      25,
	}
	if err := gdb.Create(warnedPos).Error; err != nil {
		t.Fatalf("failed to create warned position: %v", err)
	}

	// 2. Create a healthy position
	// Entry = 100.0, Bid = 110.0, Leverage = 1.
	// PnL = 100 * 1 * (110 / 100 - 1) = 10.
	// refund = 100 + 10 = 110.
	healthyPos := &models.FXPosition{
		ID:            uuid.New(),
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "EUR_USD",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    100.0,
		Margin:        100,
		InitialMargin: 100,
		Leverage:      1,
	}
	if err := gdb.Create(healthyPos).Error; err != nil {
		t.Fatalf("failed to create healthy position: %v", err)
	}

	// Construct mock TickerResponse
	ticker := &TickerResponse{
		Data: []TickerData{
			{
				Symbol: "USD_JPY",
				Ask:    "145.500",
				Bid:    "145.500",
			},
			{
				Symbol: "EUR_USD",
				Ask:    "110.000",
				Bid:    "110.000",
			},
		},
	}

	// 3. Test redirectRefundToMarginCalls
	// We close healthyPos. Its refund is 100 + 10 = 110.
	// Since warnedPos is warned and needs 25 pt to clear the margin call:
	// redirectRefundToMarginCalls should:
	// - add 25 to warnedPos.Margin (so it becomes 125)
	// - return the remaining 85 (110 - 25)
	err = gdb.Transaction(func(tx *gorm.DB) error {
		remainingRefund, errRedirect := redirectRefundToMarginCalls(tx, userID, guildID, healthyPos.ID, 110, ticker)
		if errRedirect != nil {
			return errRedirect
		}
		if remainingRefund != 85 {
			t.Errorf("expected remaining refund to be 85, got %d", remainingRefund)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("transaction failed: %v", err)
	}

	// Verify warned position margin is updated to 125
	var updatedWarned models.FXPosition
	if err := gdb.Where("id = ?", warnedPos.ID).First(&updatedWarned).Error; err != nil {
		t.Fatalf("failed to get updated warned position: %v", err)
	}
	if updatedWarned.Margin != 125 {
		t.Errorf("expected warned position margin to be 125, got %d", updatedWarned.Margin)
	}
}

func TestFX_MarketOrders(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	ctx := context.Background()
	c := components.New(ctx, components.Config{}, dbWrapper)

	userID := snowflake.ID(99999)
	guildID := snowflake.ID(88888)

	// Seed User, Guild, and GoPoint
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	// 1. Create a pending MARKET BUY order that should execute successfully
	orderID := uuid.New()
	order := &models.FXOrder{
		ID:                orderID,
		UserID:            userID,
		GuildID:           guildID,
		Symbol:            "USD_JPY",
		Direction:         models.FXPositionDirectionBuy,
		OrderType:         "MARKET",
		TargetPrice:       150.0,
		ExpectedPrice:     150.0,
		SlippageTolerance: 0.002, // 0.2%
		Margin:            100,
		Leverage:          25,
	}
	err = gdb.Create(order).Error
	if err != nil {
		t.Fatalf("failed to create order: %v", err)
	}

	// Ticker price matches ExpectedPrice (150.0)
	ticker := &TickerResponse{
		Data: []TickerData{
			{Symbol: "USD_JPY", Ask: "150.0", Bid: "150.0"},
		},
	}
	tickerCacheMu.Lock()
	tickerCache = ticker
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	err = CheckAllPositionsLiquidation(c, nil)
	if err != nil {
		t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
	}

	// Verify order is deleted (since it was processed)
	var count int64
	gdb.Model(&models.FXOrder{}).Count(&count)
	if count != 0 {
		t.Errorf("expected market order to be processed and deleted, count was %d", count)
	}

	// Verify position is created
	var pos models.FXPosition
	err = gdb.First(&pos).Error
	if err != nil {
		t.Fatalf("expected position to be created, error: %v", err)
	}
	if pos.EntryPrice < 150.0*0.999 || pos.EntryPrice > 150.0*1.002 {
		t.Errorf("unexpected entry price: %f", pos.EntryPrice)
	}

	// Clean up position
	gdb.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&models.FXPosition{})

	// 2. Create another MARKET BUY order that should be canceled due to high slippage
	orderID2 := uuid.New()
	order2 := &models.FXOrder{
		ID:                orderID2,
		UserID:            userID,
		GuildID:           guildID,
		Symbol:            "USD_JPY",
		Direction:         models.FXPositionDirectionBuy,
		OrderType:         "MARKET",
		TargetPrice:       150.0,
		ExpectedPrice:     150.0,
		SlippageTolerance: 0.002, // 0.2%
		Margin:            100,
		Leverage:          25,
	}
	err = gdb.Create(order2).Error
	if err != nil {
		t.Fatalf("failed to create order: %v", err)
	}

	// Ticker price jumps to 151.0 (above 150.0 * 1.002 tolerance price)
	ticker.Data[0].Ask = "151.0"
	ticker.Data[0].Bid = "151.0"
	tickerCacheMu.Lock()
	tickerCache = ticker
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	err = CheckAllPositionsLiquidation(c, nil)
	if err != nil {
		t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
	}

	// Verify order is deleted
	gdb.Model(&models.FXOrder{}).Count(&count)
	if count != 0 {
		t.Errorf("expected market order to be deleted, count was %d", count)
	}

	// Verify position was NOT created
	gdb.Model(&models.FXPosition{}).Count(&count)
	if count != 0 {
		t.Errorf("expected no position to be created, count was %d", count)
	}
}

func TestFX_MarketCloseOrders(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	ctx := context.Background()
	c := components.New(ctx, components.Config{}, dbWrapper)

	userID := snowflake.ID(99999)
	guildID := snowflake.ID(88888)

	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	// 1. Successful MARKET_CLOSE execution
	posID := uuid.New()
	pos := &models.FXPosition{
		ID:            posID,
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        100,
		InitialMargin: 100,
		Leverage:      25,
	}
	if err := gdb.Create(pos).Error; err != nil {
		t.Fatalf("failed to create position: %v", err)
	}

	closeOrderID := uuid.New()
	closeOrder := &models.FXOrder{
		ID:                closeOrderID,
		UserID:            userID,
		GuildID:           guildID,
		Symbol:            "USD_JPY",
		Direction:         models.FXPositionDirectionBuy,
		OrderType:         "MARKET_CLOSE",
		TargetPrice:       150.0,
		ExpectedPrice:     150.0,
		SlippageTolerance: 0.002,
		Margin:            100,
		Leverage:          25,
		PositionID:        &posID,
	}
	if err := gdb.Create(closeOrder).Error; err != nil {
		t.Fatalf("failed to create close order: %v", err)
	}

	ticker := &TickerResponse{
		Data: []TickerData{
			{Symbol: "USD_JPY", Ask: "150.0", Bid: "150.0"},
		},
	}
	tickerCacheMu.Lock()
	tickerCache = ticker
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	err = CheckAllPositionsLiquidation(c, nil)
	if err != nil {
		t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
	}

	var count int64
	gdb.Model(&models.FXOrder{}).Count(&count)
	if count != 0 {
		t.Errorf("expected close order to be processed and deleted, count was %d", count)
	}

	gdb.Model(&models.FXPosition{}).Count(&count)
	if count != 0 {
		t.Errorf("expected position to be closed and deleted, count was %d", count)
	}

	// 2. MARKET_CLOSE canceled due to high slippage (market crash)
	posID2 := uuid.New()
	pos2 := &models.FXPosition{
		ID:            posID2,
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        100,
		InitialMargin: 100,
		Leverage:      25,
	}
	if err := gdb.Create(pos2).Error; err != nil {
		t.Fatalf("failed to create position 2: %v", err)
	}

	closeOrderID2 := uuid.New()
	closeOrder2 := &models.FXOrder{
		ID:                closeOrderID2,
		UserID:            userID,
		GuildID:           guildID,
		Symbol:            "USD_JPY",
		Direction:         models.FXPositionDirectionBuy,
		OrderType:         "MARKET_CLOSE",
		TargetPrice:       150.0,
		ExpectedPrice:     150.0,
		SlippageTolerance: 0.002,
		Margin:            100,
		Leverage:          25,
		PositionID:        &posID2,
	}
	if err := gdb.Create(closeOrder2).Error; err != nil {
		t.Fatalf("failed to create close order 2: %v", err)
	}

	ticker.Data[0].Ask = "148.0"
	ticker.Data[0].Bid = "148.0"
	tickerCacheMu.Lock()
	tickerCache = ticker
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	err = CheckAllPositionsLiquidation(c, nil)
	if err != nil {
		t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
	}

	gdb.Model(&models.FXOrder{}).Count(&count)
	if count != 0 {
		t.Errorf("expected close order to be deleted due to slippage, count was %d", count)
	}

	gdb.Model(&models.FXPosition{}).Count(&count)
	if count != 1 {
		t.Errorf("expected position to remain open due to slippage cancellation, count was %d", count)
	}
}

func makeFXModalEvent(t *testing.T, guildID snowflake.ID, userID snowflake.ID, customID string, fields map[string]string) *events.ModalSubmitInteractionCreate {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"type":           discord.InteractionTypeModalSubmit,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "test-modal-token",
		"guild_id":       guildID.String(),
		"locale":         "ja",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member":         map[string]any{"user": map[string]any{"id": userID.String(), "username": "tester"}},
		"message":        map[string]any{"id": "777001", "channel_id": "555001", "content": ""},
		"data": map[string]any{
			"custom_id": customID,
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal modal interaction: %v", err)
	}
	var mi discord.ModalSubmitInteraction
	if err := json.Unmarshal(payload, &mi); err != nil {
		t.Fatalf("failed to unmarshal modal interaction: %v", err)
	}
	comps := make([]discord.LayoutComponent, 0, len(fields))
	for k, v := range fields {
		comps = append(comps, discord.NewLabel(k, discord.TextInputComponent{
			CustomID: k,
			Style:    discord.TextInputStyleShort,
			Value:    v,
		}))
	}
	mi.Data.Components = comps
	return &events.ModalSubmitInteractionCreate{
		GenericEvent:           events.NewGenericEvent(nil, 0, 0),
		ModalSubmitInteraction: mi,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}
}

func TestFX_ConcurrentLiquidatePositionRefundsOnce(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fx_liquidate.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	c := components.New(context.Background(), components.Config{}, dbWrapper)

	userID := snowflake.ID(12345)
	guildID := snowflake.ID(67890)
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 0})

	pos := &models.FXPosition{
		ID:            uuid.New(),
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        500,
		InitialMargin: 500,
		Leverage:      10,
	}
	if err := gdb.Create(pos).Error; err != nil {
		t.Fatalf("failed to create position: %v", err)
	}

	ticker := &TickerResponse{
		Status: 0,
		Data: []TickerData{
			{Symbol: "USD_JPY", Ask: "145.0", Bid: "145.0", Status: "OPEN"},
		},
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		posCopy := *pos
		go func(p models.FXPosition) {
			defer wg.Done()
			<-start
			_ = liquidatePosition(c, nil, &p, ticker, 145.0, -450)
		}(posCopy)
	}
	close(start)
	wg.Wait()

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to query currency: %v", err)
	}
	if cur.Points != 50 {
		t.Errorf("expected currency points to be 50 (single refund), got %d", cur.Points)
	}
}

func TestFX_ConcurrentCancelOrderRefundsOnce(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fx_cancel_order.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	c := components.New(context.Background(), components.Config{}, dbWrapper)

	userID := snowflake.ID(12345)
	guildID := snowflake.ID(67890)
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 0})

	orderID := uuid.New()
	if err := gdb.Create(&models.FXOrder{
		ID:          orderID,
		UserID:      userID,
		GuildID:     guildID,
		Symbol:      "USD_JPY",
		Direction:   models.FXPositionDirectionBuy,
		OrderType:   "LIMIT",
		TargetPrice: 140.0,
		Margin:      300,
		Leverage:    10,
	}).Error; err != nil {
		t.Fatalf("failed to create order: %v", err)
	}

	tickerCacheMu.Lock()
	tickerCache = &TickerResponse{
		Status: 0,
		Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.0", Bid: "150.0", Status: "OPEN"}},
	}
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	sessionID := uuid.New()
	fx_sessions.Set(sessionID, &FXSession{
		ID:               sessionID,
		UserID:           userID,
		GuildID:          guildID,
		SelectedSymbol:   "USD_JPY",
		SelectedMargin:   300,
		SelectedLeverage: 0,
		ActivePositionID: &orderID,
	})
	defer fx_sessions.Delete(sessionID)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(4)
	for i := 0; i < 4; i++ {
		ev := makeVerifyButtonEvent(t, guildID, userID, "play:fx_cancel_order:"+sessionID.String())
		go func(e *events.ComponentInteractionCreate) {
			defer wg.Done()
			<-start
			_ = FXCancelOrderHandler(c, e)
		}(ev)
	}
	close(start)
	wg.Wait()

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to query currency: %v", err)
	}
	if cur.Points != 300 {
		t.Errorf("expected currency points to be 300 (single refund), got %d", cur.Points)
	}
}

func TestFX_AddMarginDoesNotResurrectLiquidatedPosition(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fx_add_margin.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.FXPosition{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	c := components.New(context.Background(), components.Config{}, dbWrapper)

	userID := snowflake.ID(12345)
	guildID := snowflake.ID(67890)
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	// Position ID that was already liquidated (does not exist in DB)
	deletedPosID := uuid.New()
	sessionID := uuid.New()
	fx_sessions.Set(sessionID, &FXSession{
		ID:               sessionID,
		UserID:           userID,
		GuildID:          guildID,
		SelectedSymbol:   "USD_JPY",
		SelectedMargin:   100,
		SelectedLeverage: 0,
		ActivePositionID: &deletedPosID,
	})
	defer fx_sessions.Delete(sessionID)

	ev := makeFXModalEvent(t, guildID, userID, "play:fx_add_margin_modal:"+sessionID.String(), map[string]string{
		"amount": "200",
	})
	if err := FXAddMarginModalHandler(c, ev); err != nil {
		t.Fatalf("FXAddMarginModalHandler returned error: %v", err)
	}

	var posCount int64
	gdb.Model(&models.FXPosition{}).Where("id = ?", deletedPosID).Count(&posCount)
	if posCount != 0 {
		t.Errorf("expected liquidated position not to be resurrected, count=%d", posCount)
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to query currency: %v", err)
	}
	if cur.Points != 1000 {
		t.Errorf("expected points to remain 1000, got %d", cur.Points)
	}
}

func TestFX_TPSLModalDoesNotResurrectClosedPosition(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fx_tpsl_no_resurrect.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})

	userID := snowflake.ID(12345)
	guildID := snowflake.ID(67890)
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 0})

	posID := uuid.New()
	if err := gdb.Create(&models.FXPosition{
		ID:            posID,
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        1000,
		InitialMargin: 1000,
		Leverage:      10,
	}).Error; err != nil {
		t.Fatalf("failed to create position: %v", err)
	}

	if err := gdb.Create(&models.FXOrder{
		ID:                uuid.New(),
		UserID:            userID,
		GuildID:           guildID,
		Symbol:            "USD_JPY",
		Direction:         models.FXPositionDirectionBuy,
		OrderType:         "MARKET_CLOSE",
		TargetPrice:       150.0,
		ExpectedPrice:     150.0,
		SlippageTolerance: 0.01,
		Margin:            1000,
		Leverage:          10,
		PositionID:        &posID,
	}).Error; err != nil {
		t.Fatalf("failed to create MARKET_CLOSE order: %v", err)
	}

	var forexCalls atomic.Int64
	var closeErr error
	forexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if forexCalls.Add(1) == 1 {
			closeErr = CheckAllPositionsLiquidation(c, nil)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TickerResponse{
			Status: 0,
			Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.05", Bid: "150.00", Status: "OPEN"}},
		})
	}))
	defer forexSrv.Close()

	cryptoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TickerResponse{
			Status: 0,
			Data:   []TickerData{},
		})
	}))
	defer cryptoSrv.Close()

	origForexURL := fxForexTickerURL
	origCryptoURL := fxCryptoTickerURL
	origClient := fxTickerHTTPClient
	fxForexTickerURL = forexSrv.URL
	fxCryptoTickerURL = cryptoSrv.URL
	fxTickerHTTPClient = &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(func() {
		fxForexTickerURL = origForexURL
		fxCryptoTickerURL = origCryptoURL
		fxTickerHTTPClient = origClient
	})

	tickerCacheMu.Lock()
	tickerCache = nil
	lastFetchTime = time.Time{}
	tickerCacheMu.Unlock()

	sessionID := uuid.New()
	fx_sessions.Set(sessionID, &FXSession{
		ID:               sessionID,
		UserID:           userID,
		GuildID:          guildID,
		SelectedSymbol:   "USD_JPY",
		SelectedMargin:   1000,
		SelectedLeverage: 10,
		ActivePositionID: &posID,
	})
	defer fx_sessions.Delete(sessionID)

	ev := makeFXModalEvent(t, guildID, userID, "play:fx_tpsl_modal:"+sessionID.String(), map[string]string{
		"take_profit": "155.0",
		"stop_loss":   "145.0",
	})
	if err := FXTPSLModalHandler(c, ev); err != nil {
		t.Fatalf("FXTPSLModalHandler returned error: %v", err)
	}
	if closeErr != nil {
		t.Fatalf("concurrent CheckAllPositionsLiquidation returned error: %v", closeErr)
	}

	var posCount int64
	gdb.Model(&models.FXPosition{}).Where("id = ?", posID).Count(&posCount)
	if posCount != 0 {
		t.Errorf("expected closed position not to be resurrected by FXTPSLModalHandler, count=%d", posCount)
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to query currency: %v", err)
	}
	if cur.Points != 1000 {
		t.Errorf("expected points to be 1000 after single close, got %d", cur.Points)
	}

	// Verify a second MARKET_CLOSE cannot trigger a duplicate refund.
	if err := gdb.Create(&models.FXOrder{
		ID:                uuid.New(),
		UserID:            userID,
		GuildID:           guildID,
		Symbol:            "USD_JPY",
		Direction:         models.FXPositionDirectionBuy,
		OrderType:         "MARKET_CLOSE",
		TargetPrice:       150.0,
		ExpectedPrice:     150.0,
		SlippageTolerance: 0.01,
		Margin:            1000,
		Leverage:          10,
		PositionID:        &posID,
	}).Error; err != nil {
		t.Fatalf("failed to create second MARKET_CLOSE order: %v", err)
	}
	if err := CheckAllPositionsLiquidation(c, nil); err != nil {
		t.Fatalf("second CheckAllPositionsLiquidation returned error: %v", err)
	}
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to query currency: %v", err)
	}
	if cur.Points != 1000 {
		t.Errorf("expected points to remain 1000 (no duplicate refund), got %d", cur.Points)
	}
}

func TestFX_ConcurrentOrderModalDebitNoOverdraft(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fx_order_debit.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	c := components.New(context.Background(), components.Config{}, dbWrapper)

	userID := snowflake.ID(12345)
	guildID := snowflake.ID(67890)
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 500})

	tickerCacheMu.Lock()
	tickerCache = &TickerResponse{
		Status: 0,
		Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.0", Bid: "150.0", Status: "OPEN"}},
	}
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	sessionID := uuid.New()
	fx_sessions.Set(sessionID, &FXSession{
		ID:               sessionID,
		UserID:           userID,
		GuildID:          guildID,
		SelectedSymbol:   "USD_JPY",
		SelectedMargin:   300,
		SelectedLeverage: 0,
	})
	defer fx_sessions.Delete(sessionID)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(4)
	for i := 0; i < 4; i++ {
		ev := makeVerifyButtonEvent(t, guildID, userID, "play:fx_buy:"+sessionID.String())
		go func(e *events.ComponentInteractionCreate) {
			defer wg.Done()
			<-start
			_ = FXBuyHandler(c, e)
		}(ev)
	}
	close(start)
	wg.Wait()

	var orderCount int64
	gdb.Model(&models.FXOrder{}).Where("user_id = ? AND guild_id = ?", userID, guildID).Count(&orderCount)
	if orderCount != 1 {
		t.Errorf("expected exactly 1 order to be created, got %d", orderCount)
	}

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to query currency: %v", err)
	}
	if cur.Points != 200 {
		t.Errorf("expected remaining points to be 200, got %d", cur.Points)
	}
}

func makeFXOrderModalEvent(t *testing.T, guildID snowflake.ID, userID snowflake.ID, customID string, targetPrice string, direction string, orderType string) *events.ModalSubmitInteractionCreate {
	t.Helper()
	ev := makeFXModalEvent(t, guildID, userID, customID, map[string]string{
		"target_price": targetPrice,
	})
	ev.Data.Components = append(ev.Data.Components,
		discord.NewLabel("direction", discord.StringSelectMenuComponent{
			CustomID: "direction",
			Values:   []string{direction},
		}),
		discord.NewLabel("order_type", discord.StringSelectMenuComponent{
			CustomID: "order_type",
			Values:   []string{orderType},
		}),
	)
	return ev
}

func TestFX_OrderModalValidation(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	c := components.New(context.Background(), components.Config{}, dbWrapper)

	userID := snowflake.ID(12345)
	guildID := snowflake.ID(67890)
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 10000})

	tickerCacheMu.Lock()
	tickerCache = &TickerResponse{
		Status: 0,
		Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.200", Bid: "150.000", Status: "OPEN"}},
	}
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	sessionID := uuid.New()
	fx_sessions.Set(sessionID, &FXSession{
		ID:               sessionID,
		UserID:           userID,
		GuildID:          guildID,
		SelectedSymbol:   "USD_JPY",
		SelectedMargin:   100,
		SelectedLeverage: 0,
	})
	defer fx_sessions.Delete(sessionID)

	tests := []struct {
		name        string
		targetPrice string
		direction   string
		orderType   string
		wantCreated bool
	}{
		{name: "Reject NaN", targetPrice: "NaN", direction: "BUY", orderType: "LIMIT", wantCreated: false},
		{name: "Reject +Inf", targetPrice: "+Inf", direction: "BUY", orderType: "STOP", wantCreated: false},
		{name: "Reject -Inf", targetPrice: "-Inf", direction: "SELL", orderType: "LIMIT", wantCreated: false},
		{name: "Reject STOP BUY below ask", targetPrice: "0.0001", direction: "BUY", orderType: "STOP", wantCreated: false},
		{name: "Reject STOP BUY equal ask", targetPrice: "150.200", direction: "BUY", orderType: "STOP", wantCreated: false},
		{name: "Reject STOP SELL equal bid", targetPrice: "150.000", direction: "SELL", orderType: "STOP", wantCreated: false},
		{name: "Reject STOP SELL above bid", targetPrice: "155.000", direction: "SELL", orderType: "STOP", wantCreated: false},
		{name: "Reject LIMIT BUY equal ask", targetPrice: "150.200", direction: "BUY", orderType: "LIMIT", wantCreated: false},
		{name: "Reject LIMIT BUY above ask", targetPrice: "155.000", direction: "BUY", orderType: "LIMIT", wantCreated: false},
		{name: "Reject LIMIT SELL equal bid", targetPrice: "150.000", direction: "SELL", orderType: "LIMIT", wantCreated: false},
		{name: "Reject LIMIT SELL below bid", targetPrice: "145.000", direction: "SELL", orderType: "LIMIT", wantCreated: false},
		{name: "Accept STOP BUY above ask", targetPrice: "151.000", direction: "BUY", orderType: "STOP", wantCreated: true},
		{name: "Accept STOP SELL below bid", targetPrice: "149.000", direction: "SELL", orderType: "STOP", wantCreated: true},
		{name: "Accept LIMIT BUY below ask", targetPrice: "149.500", direction: "BUY", orderType: "LIMIT", wantCreated: true},
		{name: "Accept LIMIT SELL above bid", targetPrice: "151.000", direction: "SELL", orderType: "LIMIT", wantCreated: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gdb.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&models.FXOrder{})
			gdb.Model(&models.Currency{}).Where("user_id = ? AND guild_id = ?", userID, guildID).Update("points", 10000)

			ev := makeFXOrderModalEvent(t, guildID, userID, "play:fx_order_modal:"+sessionID.String(), tt.targetPrice, tt.direction, tt.orderType)
			if err := FXOrderModalHandler(c, ev); err != nil {
				t.Fatalf("FXOrderModalHandler returned unexpected error: %v", err)
			}

			var count int64
			gdb.Model(&models.FXOrder{}).Count(&count)
			if tt.wantCreated && count != 1 {
				t.Errorf("expected 1 order to be created, got %d", count)
			}
			if !tt.wantCreated && count != 0 {
				t.Errorf("expected 0 orders to be created, got %d", count)
			}
		})
	}
}

func TestFX_TPSLModalValidation(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	c := components.New(context.Background(), components.Config{}, dbWrapper)

	userID := snowflake.ID(12345)
	guildID := snowflake.ID(67890)
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	tests := []struct {
		name       string
		direction  models.FXPositionDirection
		entryPrice float64
		ask        string
		bid        string
		tpInput    string
		slInput    string
		wantSaved  bool
	}{
		{
			name:       "BUY rejects NaN TP",
			direction:  models.FXPositionDirectionBuy,
			entryPrice: 150.0,
			ask:        "150.2",
			bid:        "150.0",
			tpInput:    "NaN",
			slInput:    "",
			wantSaved:  false,
		},
		{
			name:       "BUY rejects +Inf SL",
			direction:  models.FXPositionDirectionBuy,
			entryPrice: 150.0,
			ask:        "150.2",
			bid:        "150.0",
			tpInput:    "",
			slInput:    "+Inf",
			wantSaved:  false,
		},
		{
			name:       "BUY underwater rejects already-breached SL above bid",
			direction:  models.FXPositionDirectionBuy,
			entryPrice: 150.0,
			ask:        "140.2",
			bid:        "140.0",
			tpInput:    "",
			slInput:    "149.99",
			wantSaved:  false,
		},
		{
			name:       "BUY underwater rejects SL equal to bid",
			direction:  models.FXPositionDirectionBuy,
			entryPrice: 150.0,
			ask:        "140.2",
			bid:        "140.0",
			tpInput:    "",
			slInput:    "140.0",
			wantSaved:  false,
		},
		{
			name:       "BUY in-profit rejects already-breached TP below bid",
			direction:  models.FXPositionDirectionBuy,
			entryPrice: 150.0,
			ask:        "160.2",
			bid:        "160.0",
			tpInput:    "155.0",
			slInput:    "",
			wantSaved:  false,
		},
		{
			name:       "BUY accepts valid TP and SL relative to entry and bid",
			direction:  models.FXPositionDirectionBuy,
			entryPrice: 150.0,
			ask:        "140.2",
			bid:        "140.0",
			tpInput:    "155.0",
			slInput:    "139.0",
			wantSaved:  true,
		},
		{
			name:       "SELL underwater rejects already-breached SL below ask",
			direction:  models.FXPositionDirectionSell,
			entryPrice: 150.0,
			ask:        "160.0",
			bid:        "159.8",
			tpInput:    "",
			slInput:    "150.01",
			wantSaved:  false,
		},
		{
			name:       "SELL in-profit rejects already-breached TP above ask",
			direction:  models.FXPositionDirectionSell,
			entryPrice: 150.0,
			ask:        "140.0",
			bid:        "139.8",
			tpInput:    "145.0",
			slInput:    "",
			wantSaved:  false,
		},
		{
			name:       "SELL accepts valid TP and SL relative to entry and ask",
			direction:  models.FXPositionDirectionSell,
			entryPrice: 150.0,
			ask:        "160.0",
			bid:        "159.8",
			tpInput:    "145.0",
			slInput:    "161.0",
			wantSaved:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gdb.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&models.FXPosition{})

			posID := uuid.New()
			pos := &models.FXPosition{
				ID:            posID,
				UserID:        userID,
				GuildID:       guildID,
				Symbol:        "USD_JPY",
				Direction:     tt.direction,
				EntryPrice:    tt.entryPrice,
				Margin:        100,
				InitialMargin: 100,
				Leverage:      10,
			}
			if err := gdb.Create(pos).Error; err != nil {
				t.Fatalf("failed to create position: %v", err)
			}

			tickerCacheMu.Lock()
			tickerCache = &TickerResponse{
				Status: 0,
				Data:   []TickerData{{Symbol: "USD_JPY", Ask: tt.ask, Bid: tt.bid, Status: "OPEN"}},
			}
			lastFetchTime = time.Now().Add(time.Hour)
			tickerCacheMu.Unlock()

			sessionID := uuid.New()
			fx_sessions.Set(sessionID, &FXSession{
				ID:               sessionID,
				UserID:           userID,
				GuildID:          guildID,
				SelectedSymbol:   "USD_JPY",
				SelectedMargin:   100,
				SelectedLeverage: 0,
				ActivePositionID: &posID,
			})
			defer fx_sessions.Delete(sessionID)

			ev := makeFXModalEvent(t, guildID, userID, "play:fx_tpsl_modal:"+sessionID.String(), map[string]string{
				"take_profit": tt.tpInput,
				"stop_loss":   tt.slInput,
			})
			if err := FXTPSLModalHandler(c, ev); err != nil {
				t.Fatalf("FXTPSLModalHandler returned unexpected error: %v", err)
			}

			var updated models.FXPosition
			if err := gdb.Where("id = ?", posID).First(&updated).Error; err != nil {
				t.Fatalf("failed to query position: %v", err)
			}
			saved := updated.TakeProfitPrice != nil || updated.StopLossPrice != nil
			if saved != tt.wantSaved {
				t.Errorf("expected saved=%v, got saved=%v (tp=%v, sl=%v)", tt.wantSaved, saved, updated.TakeProfitPrice, updated.StopLossPrice)
			}
		})
	}
}

func TestFX_CheckAllPositionsLiquidationSettlesAtLiveMarketPrice(t *testing.T) {
	t.Run("Pending STOP and LIMIT orders settle at live ask/bid", func(t *testing.T) {
		gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}

		for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("failed to create table for %T: %v", model, err)
			}
		}

		dbWrapper := &database.DB{DB: gdb}
		c := components.New(context.Background(), components.Config{}, dbWrapper)

		userID := snowflake.ID(12345)
		guildID := snowflake.ID(67890)
		_ = gdb.Create(&models.User{ID: userID})
		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

		stopBuyID := uuid.New()
		limitSellID := uuid.New()
		if err := gdb.Create(&models.FXOrder{
			ID:          stopBuyID,
			UserID:      userID,
			GuildID:     guildID,
			Symbol:      "USD_JPY",
			Direction:   models.FXPositionDirectionBuy,
			OrderType:   "STOP",
			TargetPrice: 0.0001,
			Margin:      100,
			Leverage:    10,
		}).Error; err != nil {
			t.Fatalf("failed to create stop buy order: %v", err)
		}
		if err := gdb.Create(&models.FXOrder{
			ID:          limitSellID,
			UserID:      userID,
			GuildID:     guildID,
			Symbol:      "USD_JPY",
			Direction:   models.FXPositionDirectionSell,
			OrderType:   "LIMIT",
			TargetPrice: 145.0,
			Margin:      100,
			Leverage:    10,
		}).Error; err != nil {
			t.Fatalf("failed to create limit sell order: %v", err)
		}

		tickerCacheMu.Lock()
		tickerCache = &TickerResponse{
			Status: 0,
			Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.2", Bid: "150.0", Status: "OPEN"}},
		}
		lastFetchTime = time.Now().Add(time.Hour)
		tickerCacheMu.Unlock()

		if err := CheckAllPositionsLiquidation(c, nil); err != nil {
			t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
		}

		var stopBuyPos models.FXPosition
		if err := gdb.Where("id = ?", stopBuyID).First(&stopBuyPos).Error; err != nil {
			t.Fatalf("expected stop buy position to be created: %v", err)
		}
		if stopBuyPos.EntryPrice != 150.2 {
			t.Errorf("expected STOP BUY entry price to settle at live ask 150.2, got %f", stopBuyPos.EntryPrice)
		}

		var limitSellPos models.FXPosition
		if err := gdb.Where("id = ?", limitSellID).First(&limitSellPos).Error; err != nil {
			t.Fatalf("expected limit sell position to be created: %v", err)
		}
		if limitSellPos.EntryPrice != 150.0 {
			t.Errorf("expected LIMIT SELL entry price to settle at live bid 150.0, got %f", limitSellPos.EntryPrice)
		}
	})

	t.Run("TP/SL closure settles at live bid/ask even across gaps", func(t *testing.T) {
		gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}

		for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("failed to create table for %T: %v", model, err)
			}
		}

		dbWrapper := &database.DB{DB: gdb}
		c := components.New(context.Background(), components.Config{}, dbWrapper)

		userID := snowflake.ID(12345)
		guildID := snowflake.ID(67890)
		_ = gdb.Create(&models.User{ID: userID})
		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 900})

		// Underwater BUY position with pre-existing SL=149.99 while live bid is 140.0.
		// PnL at live bid 140.0: 100 * 10 * (140.0/150.0 - 1.0) = -66.666 -> int64(-66).
		// Refund = 100 - 66 = 34 -> balance = 934 (not 1000).
		sl := 149.99
		if err := gdb.Create(&models.FXPosition{
			ID:            uuid.New(),
			UserID:        userID,
			GuildID:       guildID,
			Symbol:        "USD_JPY",
			Direction:     models.FXPositionDirectionBuy,
			EntryPrice:    150.0,
			Margin:        100,
			InitialMargin: 100,
			Leverage:      10,
			StopLossPrice: &sl,
		}).Error; err != nil {
			t.Fatalf("failed to create position: %v", err)
		}

		tickerCacheMu.Lock()
		tickerCache = &TickerResponse{
			Status: 0,
			Data:   []TickerData{{Symbol: "USD_JPY", Ask: "140.2", Bid: "140.0", Status: "OPEN"}},
		}
		lastFetchTime = time.Now().Add(time.Hour)
		tickerCacheMu.Unlock()

		if err := CheckAllPositionsLiquidation(c, nil); err != nil {
			t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
		}

		var count int64
		gdb.Model(&models.FXPosition{}).Count(&count)
		if count != 0 {
			t.Errorf("expected position to be closed by SL, count was %d", count)
		}

		var cur models.Currency
		if err := gdb.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&cur).Error; err != nil {
			t.Fatalf("failed to query currency: %v", err)
		}
		if cur.Points != 934 {
			t.Errorf("expected points balance to be 934 (settled at live bid 140.0), got %d", cur.Points)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newMockFXDiscordClient(rt http.RoundTripper) *bot.Client {
	httpClient := &http.Client{Transport: rt}
	restClient := rest.NewClient(
		"Bot test-token",
		rest.WithHTTPClient(httpClient),
		rest.WithRateLimiter(rest.NewNoopRateLimiter()),
	)
	return &bot.Client{
		Rest: rest.New(restClient),
	}
}

func swapFXDMDispatcher(d *fxDMDispatcher) *fxDMDispatcher {
	fxDMDispatcherMu.Lock()
	prev := fxDMDispatcherVal
	fxDMDispatcherVal = d
	fxDMDispatcherMu.Unlock()
	return prev
}

func TestFX_IdleTickSkipsTickerFetch(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	var httpCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":0,"responsetime":"2026-01-01T00:00:00Z","data":[]}`))
	}))
	defer srv.Close()

	origForexURL := fxForexTickerURL
	origCryptoURL := fxCryptoTickerURL
	origClient := fxTickerHTTPClient
	fxForexTickerURL = srv.URL
	fxCryptoTickerURL = srv.URL
	fxTickerHTTPClient = srv.Client()
	t.Cleanup(func() {
		fxForexTickerURL = origForexURL
		fxCryptoTickerURL = origCryptoURL
		fxTickerHTTPClient = origClient
	})

	tickerCacheMu.Lock()
	tickerCache = nil
	lastFetchTime = time.Time{}
	tickerCacheMu.Unlock()

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	if err := CheckAllPositionsLiquidation(c, nil); err != nil {
		t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
	}
	if got := httpCalls.Load(); got != 0 {
		t.Errorf("expected 0 HTTP calls on idle tick, got %d", got)
	}
}

func TestFX_FetchTickerDataParallelAndOrder(t *testing.T) {
	entered := make(chan string, 2)
	release := make(chan struct{})

	forexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- "forex"
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":0,"responsetime":"2026-01-01T00:00:00Z","data":[{"symbol":"USD_JPY","ask":"150.100","bid":"150.000","status":"OPEN"}]}`))
	}))
	defer forexSrv.Close()

	cryptoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- "crypto"
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":0,"responsetime":"2026-01-01T00:00:01Z","data":[{"symbol":"BTC_JPY","ask":"10000000","bid":"9999000","status":"OPEN"}]}`))
	}))
	defer cryptoSrv.Close()

	origForexURL := fxForexTickerURL
	origCryptoURL := fxCryptoTickerURL
	origClient := fxTickerHTTPClient
	fxForexTickerURL = forexSrv.URL
	fxCryptoTickerURL = cryptoSrv.URL
	fxTickerHTTPClient = &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(func() {
		fxForexTickerURL = origForexURL
		fxCryptoTickerURL = origCryptoURL
		fxTickerHTTPClient = origClient
	})

	tickerCacheMu.Lock()
	tickerCache = nil
	lastFetchTime = time.Time{}
	tickerCacheMu.Unlock()

	done := make(chan struct{})
	var (
		gotResp *TickerResponse
		gotErr  error
	)
	go func() {
		defer close(done)
		gotResp, gotErr = fetchTickerData()
	}()

	// Both endpoints must be reached concurrently before either responds.
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("timed out waiting for forex and crypto ticker fetches to run concurrently")
		}
	}
	close(release)
	<-done

	if gotErr != nil {
		t.Fatalf("fetchTickerData failed: %v", gotErr)
	}
	if len(gotResp.Data) != 2 {
		t.Fatalf("expected 2 ticker items, got %d", len(gotResp.Data))
	}
	if gotResp.Data[0].Symbol != "USD_JPY" || gotResp.Data[1].Symbol != "BTC_JPY" {
		t.Errorf("expected [USD_JPY, BTC_JPY], got [%s, %s]", gotResp.Data[0].Symbol, gotResp.Data[1].Symbol)
	}
	if gotResp.ResponseTime != "2026-01-01T00:00:00Z" {
		t.Errorf("expected response time from forex ticker, got %q", gotResp.ResponseTime)
	}
}

func TestFX_AsyncDMDispatchNonBlockingAndMarginCallPersisted(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fx_async_dm.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})

	userID := snowflake.ID(11111)
	guildID := snowflake.ID(22222)
	_ = gdb.Create(&models.User{ID: userID, Name: "tester", DMEnabled: true})
	_ = gdb.Create(&models.Guild{ID: guildID, Name: "Test Guild"})
	_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

	// Leverage 25 -> MarginCallRatio 50%, LiquidationRatio 20%.
	// Entry 150.0, Bid 146.4 -> PnL = 100 * 25 * (146.4/150 - 1) = -60 -> Ratio = 40% (margin call, not liquidated).
	posID := uuid.New()
	if err := gdb.Create(&models.FXPosition{
		ID:            posID,
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        100,
		InitialMargin: 100,
		Leverage:      25,
	}).Error; err != nil {
		t.Fatalf("failed to create position: %v", err)
	}

	tickerCacheMu.Lock()
	tickerCache = &TickerResponse{
		Status: 0,
		Data:   []TickerData{{Symbol: "USD_JPY", Ask: "146.4", Bid: "146.4", Status: "OPEN"}},
	}
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	releaseDM := make(chan struct{})
	var dmChannels atomic.Int64
	var dmMessages atomic.Int64
	mockClient := newMockFXDiscordClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-releaseDM
		var body string
		if strings.HasSuffix(req.URL.Path, "/users/@me/channels") {
			dmChannels.Add(1)
			body = `{"id":"900001","type":1}`
		} else {
			dmMessages.Add(1)
			body = `{"id":"900002","channel_id":"900001"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(body)),
		}, nil
	}))

	testDispatcher := newFXDMDispatcher(16, 2)
	prevDispatcher := swapFXDMDispatcher(testDispatcher)
	t.Cleanup(func() {
		swapFXDMDispatcher(prevDispatcher)
	})

	// First tick must return without waiting for releaseDM and must persist MarginCallNotified immediately.
	tickDone := make(chan error, 1)
	go func() {
		tickDone <- CheckAllPositionsLiquidation(c, mockClient)
	}()
	select {
	case err := <-tickDone:
		if err != nil {
			t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseDM)
		t.Fatal("CheckAllPositionsLiquidation blocked on slow Discord DM REST call")
	}

	var updatedPos models.FXPosition
	if err := gdb.Where("id = ?", posID).First(&updatedPos).Error; err != nil {
		t.Fatalf("failed to query position: %v", err)
	}
	if !updatedPos.MarginCallNotified {
		t.Fatal("expected MarginCallNotified to be persisted synchronously immediately after tick")
	}

	// Second tick while DM is still in flight must NOT duplicate the margin call alert.
	if err := CheckAllPositionsLiquidation(c, mockClient); err != nil {
		t.Fatalf("second CheckAllPositionsLiquidation failed: %v", err)
	}

	close(releaseDM)
	swapFXDMDispatcher(prevDispatcher)
	testDispatcher.closeAndWait()

	if got := dmChannels.Load(); got != 1 {
		t.Errorf("expected 1 CreateDMChannel call, got %d", got)
	}
	if got := dmMessages.Load(); got != 1 {
		t.Errorf("expected 1 CreateMessage call, got %d", got)
	}
}

func TestFX_DMDispatcherQueueFullDropsAndWorkerRecoversPanic(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fx_dm_dispatcher.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	userID := snowflake.ID(33333)
	guildID := snowflake.ID(44444)
	_ = gdb.Create(&models.User{ID: userID, Name: "tester", DMEnabled: true})
	_ = gdb.Create(&models.Guild{ID: guildID, Name: "Test Guild"})

	var dmMessages atomic.Int64
	mockClient := newMockFXDiscordClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		if strings.HasSuffix(req.URL.Path, "/users/@me/channels") {
			body = `{"id":"900001","type":1}`
		} else {
			dmMessages.Add(1)
			body = `{"id":"900002","channel_id":"900001"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(body)),
		}, nil
	}))

	d := newFXDMDispatcher(1, 1)

	started := make(chan struct{})
	release := make(chan struct{})

	// Job 1 occupies the single worker.
	if ok := d.enqueue(fxDMJob{
		c: c, client: mockClient, userID: userID, guildID: guildID, defaultGuildName: "G",
		build: func(string) discord.MessageCreate {
			close(started)
			<-release
			return discord.MessageCreate{Content: "job1"}
		},
	}); !ok {
		t.Fatal("expected job 1 to be enqueued")
	}
	<-started

	// Job 2 fills the buffer of size 1 and panics when processed.
	if ok := d.enqueue(fxDMJob{
		c: c, client: mockClient, userID: userID, guildID: guildID, defaultGuildName: "G",
		build: func(string) discord.MessageCreate {
			panic("simulated DM build panic")
		},
	}); !ok {
		t.Fatal("expected job 2 to be enqueued into buffer")
	}

	// Job 3 must be dropped immediately because worker is busy and buffer is full.
	if ok := d.enqueue(fxDMJob{
		c: c, client: mockClient, userID: userID, guildID: guildID, defaultGuildName: "G",
		build: func(string) discord.MessageCreate {
			return discord.MessageCreate{Content: "dropped"}
		},
	}); ok {
		t.Fatal("expected job 3 to be dropped when queue is full")
	}

	close(release)

	// Wait briefly for worker to recover from job 2's panic, then verify worker still processes job 4.
	enqueuedJob4 := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if d.enqueue(fxDMJob{
			c: c, client: mockClient, userID: userID, guildID: guildID, defaultGuildName: "G",
			build: func(string) discord.MessageCreate {
				return discord.MessageCreate{Content: "job4"}
			},
		}) {
			enqueuedJob4 = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !enqueuedJob4 {
		t.Fatal("expected job 4 to be enqueued after queue drained")
	}

	d.closeAndWait()

	if got := dmMessages.Load(); got != 2 {
		t.Errorf("expected 2 DM messages delivered (job1 + job4 after panic recovery), got %d", got)
	}
}

func BenchmarkFX_IdleTick(b *testing.B) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		b.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			b.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	var httpCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":0,"responsetime":"2026-01-01T00:00:00Z","data":[]}`))
	}))
	defer srv.Close()

	origForexURL := fxForexTickerURL
	origCryptoURL := fxCryptoTickerURL
	origClient := fxTickerHTTPClient
	fxForexTickerURL = srv.URL
	fxCryptoTickerURL = srv.URL
	fxTickerHTTPClient = srv.Client()
	b.Cleanup(func() {
		fxForexTickerURL = origForexURL
		fxCryptoTickerURL = origCryptoURL
		fxTickerHTTPClient = origClient
	})

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})

	b.ResetTimer()
	for b.Loop() {
		tickerCacheMu.Lock()
		tickerCache = nil
		lastFetchTime = time.Time{}
		tickerCacheMu.Unlock()
		if err := CheckAllPositionsLiquidation(c, nil); err != nil {
			b.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(httpCalls.Load())/float64(b.N), "http_reqs/op")
}

func BenchmarkFX_FetchTickerDataParallel(b *testing.B) {
	const simulatedLatency = 20 * time.Millisecond

	forexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(simulatedLatency)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":0,"responsetime":"2026-01-01T00:00:00Z","data":[{"symbol":"USD_JPY","ask":"150.100","bid":"150.000","status":"OPEN"}]}`))
	}))
	defer forexSrv.Close()

	cryptoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(simulatedLatency)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":0,"responsetime":"2026-01-01T00:00:01Z","data":[{"symbol":"BTC_JPY","ask":"10000000","bid":"9999000","status":"OPEN"}]}`))
	}))
	defer cryptoSrv.Close()

	origForexURL := fxForexTickerURL
	origCryptoURL := fxCryptoTickerURL
	origClient := fxTickerHTTPClient
	fxForexTickerURL = forexSrv.URL
	fxCryptoTickerURL = cryptoSrv.URL
	fxTickerHTTPClient = &http.Client{Timeout: 5 * time.Second}
	b.Cleanup(func() {
		fxForexTickerURL = origForexURL
		fxCryptoTickerURL = origCryptoURL
		fxTickerHTTPClient = origClient
	})

	b.ResetTimer()
	for b.Loop() {
		tickerCacheMu.Lock()
		tickerCache = nil
		lastFetchTime = time.Time{}
		tickerCacheMu.Unlock()
		if _, err := fetchTickerData(); err != nil {
			b.Fatalf("fetchTickerData failed: %v", err)
		}
	}
}

func BenchmarkFX_CheckAllPositionsLiquidationWithNotifications(b *testing.B) {
	const numPositions = 10
	const restLatency = 20 * time.Millisecond

	dbPath := filepath.Join(b.TempDir(), "fx_bench_dm.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		b.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			b.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	guildID := snowflake.ID(55555)
	_ = gdb.Create(&models.Guild{ID: guildID, Name: "Bench Guild"})

	posIDs := make([]uuid.UUID, 0, numPositions)
	for i := range numPositions {
		uid := snowflake.ID(60000 + i)
		_ = gdb.Create(&models.User{ID: uid, Name: "bench", DMEnabled: true})
		_ = gdb.Create(&models.Currency{UserID: uid, GuildID: guildID, Points: 1000})
		pid := uuid.New()
		posIDs = append(posIDs, pid)
		if err := gdb.Create(&models.FXPosition{
			ID:            pid,
			UserID:        uid,
			GuildID:       guildID,
			Symbol:        "USD_JPY",
			Direction:     models.FXPositionDirectionBuy,
			EntryPrice:    150.0,
			Margin:        100,
			InitialMargin: 100,
			Leverage:      25,
		}).Error; err != nil {
			b.Fatalf("failed to create position: %v", err)
		}
	}

	mockClient := newMockFXDiscordClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		time.Sleep(restLatency)
		var body string
		if strings.HasSuffix(req.URL.Path, "/users/@me/channels") {
			body = `{"id":"900001","type":1}`
		} else {
			body = `{"id":"900002","channel_id":"900001"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(body)),
		}, nil
	}))

	benchDispatcher := newFXDMDispatcher(fxDMQueueSize, fxDMWorkerCount)
	prevDispatcher := swapFXDMDispatcher(benchDispatcher)
	b.Cleanup(func() {
		swapFXDMDispatcher(prevDispatcher)
		benchDispatcher.closeAndWait()
	})

	tickerCacheMu.Lock()
	tickerCache = &TickerResponse{
		Status: 0,
		Data:   []TickerData{{Symbol: "USD_JPY", Ask: "146.4", Bid: "146.4", Status: "OPEN"}},
	}
	lastFetchTime = time.Now().Add(time.Hour)
	tickerCacheMu.Unlock()

	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		if err := gdb.Model(&models.FXPosition{}).Where("id IN ?", posIDs).Update("margin_call_notified", false).Error; err != nil {
			b.Fatalf("failed to reset margin_call_notified: %v", err)
		}
		b.StartTimer()

		if err := CheckAllPositionsLiquidation(c, mockClient); err != nil {
			b.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
		}
	}
	b.StopTimer()
}

type mockDMRest struct {
	rest.Rest
	mu            sync.Mutex
	createDMCalls int
	sendMsgCalls  int
}

func (m *mockDMRest) CreateDMChannel(_ snowflake.ID, _ ...rest.RequestOpt) (*discord.DMChannel, error) {
	m.mu.Lock()
	m.createDMCalls++
	m.mu.Unlock()
	var ch discord.DMChannel
	_ = json.Unmarshal([]byte(`{"id":"999999","type":1}`), &ch)
	return &ch, nil
}

func (m *mockDMRest) CreateMessage(_ snowflake.ID, _ discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	m.mu.Lock()
	m.sendMsgCalls++
	m.mu.Unlock()
	return &discord.Message{}, nil
}

func TestFX_TPSLModalConditionalUpdates(t *testing.T) {
	setupDB := func(t *testing.T) (*gorm.DB, *components.Components, snowflake.ID, snowflake.ID) {
		t.Helper()
		gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}
		for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("failed to create table for %T: %v", model, err)
			}
		}
		userID := snowflake.ID(12345)
		guildID := snowflake.ID(67890)
		_ = gdb.Create(&models.User{ID: userID, DMEnabled: true})
		_ = gdb.Create(&models.Guild{ID: guildID, Name: "Test Guild"})
		_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})
		return gdb, components.New(context.Background(), components.Config{}, &database.DB{DB: gdb}), userID, guildID
	}

	assertNotFoundResponse := func(t *testing.T, respType discord.InteractionResponseType, respData discord.InteractionResponseData) {
		t.Helper()
		if respType != discord.InteractionResponseTypeCreateMessage {
			t.Fatalf("expected create message response, got %v", respType)
		}
		msgCreate, ok := respData.(discord.MessageCreate)
		if !ok {
			t.Fatalf("expected discord.MessageCreate response data, got %T", respData)
		}
		if !msgCreate.Flags.Has(discord.MessageFlagEphemeral) {
			t.Errorf("expected ephemeral flag on position-not-found response")
		}
		raw, err := json.Marshal(msgCreate)
		if err != nil {
			t.Fatalf("failed to marshal response: %v", err)
		}
		if !strings.Contains(string(raw), "components.play.fx.err_pos_not_found") {
			t.Errorf("expected response to contain err_pos_not_found key, got %s", string(raw))
		}
	}

	t.Run("Position deleted before modal submit returns position-not-found and does not resurrect", func(t *testing.T) {
		gdb, c, userID, guildID := setupDB(t)

		posID := uuid.New()
		sessionID := uuid.New()
		fx_sessions.Set(sessionID, &FXSession{
			ID:               sessionID,
			UserID:           userID,
			GuildID:          guildID,
			SelectedSymbol:   "USD_JPY",
			SelectedMargin:   100,
			SelectedLeverage: 0,
			ActivePositionID: &posID,
		})
		defer fx_sessions.Delete(sessionID)

		var gotType discord.InteractionResponseType
		var gotData discord.InteractionResponseData
		ev := makeFXModalEvent(t, guildID, userID, "play:fx_tpsl_modal:"+sessionID.String(), map[string]string{
			"take_profit": "160.0",
			"stop_loss":   "145.0",
		})
		ev.Respond = func(t discord.InteractionResponseType, d discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			gotType = t
			gotData = d
			return nil
		}

		if err := FXTPSLModalHandler(c, ev); err != nil {
			t.Fatalf("FXTPSLModalHandler returned unexpected error: %v", err)
		}
		assertNotFoundResponse(t, gotType, gotData)

		var count int64
		gdb.Model(&models.FXPosition{}).Count(&count)
		if count != 0 {
			t.Errorf("expected 0 rows in fx_positions, got %d", count)
		}
	})

	t.Run("Position deleted during ticker fetch returns position-not-found and does not resurrect", func(t *testing.T) {
		gdb, c, userID, guildID := setupDB(t)

		posID := uuid.New()
		if err := gdb.Create(&models.FXPosition{
			ID:            posID,
			UserID:        userID,
			GuildID:       guildID,
			Symbol:        "USD_JPY",
			Direction:     models.FXPositionDirectionBuy,
			EntryPrice:    150.0,
			Margin:        100,
			InitialMargin: 100,
			Leverage:      10,
		}).Error; err != nil {
			t.Fatalf("failed to create position: %v", err)
		}

		origFetch := fetchTickerData
		defer func() { fetchTickerData = origFetch }()
		fetchTickerData = func() (*TickerResponse, error) {
			if err := gdb.Where("id = ?", posID).Delete(&models.FXPosition{}).Error; err != nil {
				return nil, err
			}
			return &TickerResponse{
				Status: 0,
				Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.2", Bid: "150.0", Status: "OPEN"}},
			}, nil
		}

		sessionID := uuid.New()
		fx_sessions.Set(sessionID, &FXSession{
			ID:               sessionID,
			UserID:           userID,
			GuildID:          guildID,
			SelectedSymbol:   "USD_JPY",
			SelectedMargin:   100,
			SelectedLeverage: 0,
			ActivePositionID: &posID,
		})
		defer fx_sessions.Delete(sessionID)

		var gotType discord.InteractionResponseType
		var gotData discord.InteractionResponseData
		ev := makeFXModalEvent(t, guildID, userID, "play:fx_tpsl_modal:"+sessionID.String(), map[string]string{
			"take_profit": "160.0",
			"stop_loss":   "145.0",
		})
		ev.Respond = func(t discord.InteractionResponseType, d discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			gotType = t
			gotData = d
			return nil
		}

		if err := FXTPSLModalHandler(c, ev); err != nil {
			t.Fatalf("FXTPSLModalHandler returned unexpected error: %v", err)
		}
		assertNotFoundResponse(t, gotType, gotData)

		var count int64
		gdb.Model(&models.FXPosition{}).Count(&count)
		if count != 0 {
			t.Errorf("expected 0 rows in fx_positions (no resurrection), got %d", count)
		}
	})

	t.Run("Concurrent margin increment during ticker fetch is preserved when updating TP/SL", func(t *testing.T) {
		gdb, c, userID, guildID := setupDB(t)

		posID := uuid.New()
		if err := gdb.Create(&models.FXPosition{
			ID:            posID,
			UserID:        userID,
			GuildID:       guildID,
			Symbol:        "USD_JPY",
			Direction:     models.FXPositionDirectionBuy,
			EntryPrice:    150.0,
			Margin:        100,
			InitialMargin: 100,
			Leverage:      10,
		}).Error; err != nil {
			t.Fatalf("failed to create position: %v", err)
		}

		origFetch := fetchTickerData
		defer func() { fetchTickerData = origFetch }()
		fetchTickerData = func() (*TickerResponse, error) {
			if err := gdb.Model(&models.FXPosition{}).
				Where("id = ?", posID).
				Update("margin", gorm.Expr("margin + ?", 250)).Error; err != nil {
				return nil, err
			}
			return &TickerResponse{
				Status: 0,
				Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.2", Bid: "150.0", Status: "OPEN"}},
			}, nil
		}

		sessionID := uuid.New()
		fx_sessions.Set(sessionID, &FXSession{
			ID:               sessionID,
			UserID:           userID,
			GuildID:          guildID,
			SelectedSymbol:   "USD_JPY",
			SelectedMargin:   100,
			SelectedLeverage: 0,
			ActivePositionID: &posID,
		})
		defer fx_sessions.Delete(sessionID)

		ev := makeFXModalEvent(t, guildID, userID, "play:fx_tpsl_modal:"+sessionID.String(), map[string]string{
			"take_profit": "160.0",
			"stop_loss":   "145.0",
		})
		if err := FXTPSLModalHandler(c, ev); err != nil {
			t.Fatalf("FXTPSLModalHandler returned unexpected error: %v", err)
		}

		var updated models.FXPosition
		if err := gdb.Where("id = ?", posID).First(&updated).Error; err != nil {
			t.Fatalf("failed to query position: %v", err)
		}
		if updated.Margin != 350 {
			t.Errorf("expected concurrent margin increment to be preserved (350), got %d", updated.Margin)
		}
		if updated.TakeProfitPrice == nil || *updated.TakeProfitPrice != 160.0 {
			t.Errorf("expected TakeProfitPrice=160.0, got %v", updated.TakeProfitPrice)
		}
		if updated.StopLossPrice == nil || *updated.StopLossPrice != 145.0 {
			t.Errorf("expected StopLossPrice=145.0, got %v", updated.StopLossPrice)
		}
	})

	t.Run("Clearing TP and SL with empty modal inputs sets database columns to NULL", func(t *testing.T) {
		gdb, c, userID, guildID := setupDB(t)

		tpVal := 160.0
		slVal := 145.0
		posID := uuid.New()
		if err := gdb.Create(&models.FXPosition{
			ID:              posID,
			UserID:          userID,
			GuildID:         guildID,
			Symbol:          "USD_JPY",
			Direction:       models.FXPositionDirectionBuy,
			EntryPrice:      150.0,
			Margin:          200,
			InitialMargin:   100,
			Leverage:        10,
			TakeProfitPrice: &tpVal,
			StopLossPrice:   &slVal,
		}).Error; err != nil {
			t.Fatalf("failed to create position: %v", err)
		}

		origFetch := fetchTickerData
		defer func() { fetchTickerData = origFetch }()
		fetchTickerData = func() (*TickerResponse, error) {
			return &TickerResponse{
				Status: 0,
				Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.2", Bid: "150.0", Status: "OPEN"}},
			}, nil
		}

		sessionID := uuid.New()
		fx_sessions.Set(sessionID, &FXSession{
			ID:               sessionID,
			UserID:           userID,
			GuildID:          guildID,
			SelectedSymbol:   "USD_JPY",
			SelectedMargin:   200,
			SelectedLeverage: 0,
			ActivePositionID: &posID,
		})
		defer fx_sessions.Delete(sessionID)

		// Clear TP while updating SL
		ev1 := makeFXModalEvent(t, guildID, userID, "play:fx_tpsl_modal:"+sessionID.String(), map[string]string{
			"take_profit": "",
			"stop_loss":   "144.0",
		})
		if err := FXTPSLModalHandler(c, ev1); err != nil {
			t.Fatalf("FXTPSLModalHandler (clear TP) returned unexpected error: %v", err)
		}

		var afterClearTP models.FXPosition
		if err := gdb.Where("id = ?", posID).First(&afterClearTP).Error; err != nil {
			t.Fatalf("failed to query position: %v", err)
		}
		if afterClearTP.TakeProfitPrice != nil {
			t.Errorf("expected TakeProfitPrice to be nil, got %v", *afterClearTP.TakeProfitPrice)
		}
		if afterClearTP.StopLossPrice == nil || *afterClearTP.StopLossPrice != 144.0 {
			t.Errorf("expected StopLossPrice=144.0, got %v", afterClearTP.StopLossPrice)
		}
		var nullTPCount int64
		gdb.Model(&models.FXPosition{}).Where("id = ? AND take_profit_price IS NULL", posID).Count(&nullTPCount)
		if nullTPCount != 1 {
			t.Errorf("expected take_profit_price IS NULL in database, count=%d", nullTPCount)
		}

		// Clear both TP and SL
		ev2 := makeFXModalEvent(t, guildID, userID, "play:fx_tpsl_modal:"+sessionID.String(), map[string]string{
			"take_profit": "",
			"stop_loss":   "",
		})
		if err := FXTPSLModalHandler(c, ev2); err != nil {
			t.Fatalf("FXTPSLModalHandler (clear both) returned unexpected error: %v", err)
		}

		var afterClearBoth models.FXPosition
		if err := gdb.Where("id = ?", posID).First(&afterClearBoth).Error; err != nil {
			t.Fatalf("failed to query position: %v", err)
		}
		if afterClearBoth.TakeProfitPrice != nil || afterClearBoth.StopLossPrice != nil {
			t.Errorf("expected both TP and SL to be nil, got tp=%v, sl=%v", afterClearBoth.TakeProfitPrice, afterClearBoth.StopLossPrice)
		}
		if afterClearBoth.Margin != 200 {
			t.Errorf("expected Margin to remain 200, got %d", afterClearBoth.Margin)
		}
		var bothNullCount int64
		gdb.Model(&models.FXPosition{}).Where("id = ? AND take_profit_price IS NULL AND stop_loss_price IS NULL", posID).Count(&bothNullCount)
		if bothNullCount != 1 {
			t.Errorf("expected both take_profit_price and stop_loss_price IS NULL in database, count=%d", bothNullCount)
		}
	})

	t.Run("Unchanged TP/SL values with RowsAffected == 0 on existing position still updates message", func(t *testing.T) {
		gdb, c, userID, guildID := setupDB(t)

		tpVal := 160.0
		slVal := 145.0
		posID := uuid.New()
		if err := gdb.Create(&models.FXPosition{
			ID:              posID,
			UserID:          userID,
			GuildID:         guildID,
			Symbol:          "USD_JPY",
			Direction:       models.FXPositionDirectionBuy,
			EntryPrice:      150.0,
			Margin:          100,
			InitialMargin:   100,
			Leverage:        10,
			TakeProfitPrice: &tpVal,
			StopLossPrice:   &slVal,
		}).Error; err != nil {
			t.Fatalf("failed to create position: %v", err)
		}

		// Simulate MySQL's default behavior where UPDATE with unchanged values reports RowsAffected == 0.
		if err := gdb.Callback().Update().After("gorm:update").Register("test_mysql_unchanged_rows_affected", func(tx *gorm.DB) {
			tx.RowsAffected = 0
		}); err != nil {
			t.Fatalf("failed to register update callback: %v", err)
		}

		origFetch := fetchTickerData
		defer func() { fetchTickerData = origFetch }()
		fetchTickerData = func() (*TickerResponse, error) {
			return &TickerResponse{
				Status: 0,
				Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.2", Bid: "150.0", Status: "OPEN"}},
			}, nil
		}

		sessionID := uuid.New()
		fx_sessions.Set(sessionID, &FXSession{
			ID:               sessionID,
			UserID:           userID,
			GuildID:          guildID,
			SelectedSymbol:   "USD_JPY",
			SelectedMargin:   100,
			SelectedLeverage: 0,
			ActivePositionID: &posID,
		})
		defer fx_sessions.Delete(sessionID)

		var gotType discord.InteractionResponseType
		ev := makeFXModalEvent(t, guildID, userID, "play:fx_tpsl_modal:"+sessionID.String(), map[string]string{
			"take_profit": "160.0",
			"stop_loss":   "145.0",
		})
		ev.Respond = func(respType discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			gotType = respType
			return nil
		}

		if err := FXTPSLModalHandler(c, ev); err != nil {
			t.Fatalf("FXTPSLModalHandler returned unexpected error: %v", err)
		}
		if gotType != discord.InteractionResponseTypeUpdateMessage {
			t.Errorf("expected update message response when position still exists, got %v", gotType)
		}

		var updated models.FXPosition
		if err := gdb.Where("id = ?", posID).First(&updated).Error; err != nil {
			t.Fatalf("failed to query position: %v", err)
		}
		if updated.TakeProfitPrice == nil || *updated.TakeProfitPrice != 160.0 {
			t.Errorf("expected TakeProfitPrice=160.0, got %v", updated.TakeProfitPrice)
		}
		if updated.StopLossPrice == nil || *updated.StopLossPrice != 145.0 {
			t.Errorf("expected StopLossPrice=145.0, got %v", updated.StopLossPrice)
		}
	})
}

func TestFX_CheckAllPositionsLiquidationMarginCallConditionalUpdate(t *testing.T) {
	setupDB := func(t *testing.T) (*gorm.DB, *components.Components, snowflake.ID, snowflake.ID, uuid.UUID) {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "fx_mc_cond.db")
		gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}
		for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("failed to create table for %T: %v", model, err)
			}
		}
		userID := snowflake.ID(12345)
		guildID := snowflake.ID(67890)
		_ = gdb.Create(&models.User{ID: userID, DMEnabled: true})
		_ = gdb.Create(&models.Guild{ID: guildID, Name: "Test Guild"})
		_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

		// Entry=150, Margin=100, InitialMargin=100, Leverage=10 (MC < 50%, Liq <= 20%).
		// At bid=141.0: PnL = 100 * 10 * (141/150 - 1) = -60 -> ratio = 40% (margin call, not liquidated).
		posID := uuid.New()
		if err := gdb.Create(&models.FXPosition{
			ID:                 posID,
			UserID:             userID,
			GuildID:            guildID,
			Symbol:             "USD_JPY",
			Direction:          models.FXPositionDirectionBuy,
			EntryPrice:         150.0,
			Margin:             100,
			InitialMargin:      100,
			Leverage:           10,
			MarginCallNotified: false,
		}).Error; err != nil {
			t.Fatalf("failed to create position: %v", err)
		}

		return gdb, components.New(context.Background(), components.Config{}, &database.DB{DB: gdb}), userID, guildID, posID
	}

	t.Run("Position deleted during ticker fetch is not resurrected and skips DM", func(t *testing.T) {
		gdb, c, _, _, posID := setupDB(t)
		mockRest := &mockDMRest{}
		client := &bot.Client{Rest: mockRest}

		testDispatcher := newFXDMDispatcher(16, 2)
		prevDispatcher := swapFXDMDispatcher(testDispatcher)
		t.Cleanup(func() {
			swapFXDMDispatcher(prevDispatcher)
		})

		origFetch := fetchTickerData
		defer func() { fetchTickerData = origFetch }()
		fetchTickerData = func() (*TickerResponse, error) {
			if err := gdb.Where("id = ?", posID).Delete(&models.FXPosition{}).Error; err != nil {
				return nil, err
			}
			return &TickerResponse{
				Status: 0,
				Data:   []TickerData{{Symbol: "USD_JPY", Ask: "141.2", Bid: "141.0", Status: "OPEN"}},
			}, nil
		}

		if err := CheckAllPositionsLiquidation(c, client); err != nil {
			t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
		}
		swapFXDMDispatcher(prevDispatcher)
		testDispatcher.closeAndWait()

		var count int64
		gdb.Model(&models.FXPosition{}).Count(&count)
		if count != 0 {
			t.Errorf("expected deleted position not to be resurrected, got count=%d", count)
		}
		if mockRest.createDMCalls != 0 || mockRest.sendMsgCalls != 0 {
			t.Errorf("expected DM to be skipped when position deleted, got createDM=%d sendMsg=%d", mockRest.createDMCalls, mockRest.sendMsgCalls)
		}
	})

	t.Run("Concurrent margin addition during ticker fetch is not overwritten and skips DM", func(t *testing.T) {
		gdb, c, _, _, posID := setupDB(t)
		mockRest := &mockDMRest{}
		client := &bot.Client{Rest: mockRest}

		testDispatcher := newFXDMDispatcher(16, 2)
		prevDispatcher := swapFXDMDispatcher(testDispatcher)
		t.Cleanup(func() {
			swapFXDMDispatcher(prevDispatcher)
		})

		origFetch := fetchTickerData
		defer func() { fetchTickerData = origFetch }()
		fetchTickerData = func() (*TickerResponse, error) {
			if err := gdb.Model(&models.FXPosition{}).
				Where("id = ?", posID).
				Update("margin", gorm.Expr("margin + ?", 100)).Error; err != nil {
				return nil, err
			}
			return &TickerResponse{
				Status: 0,
				Data:   []TickerData{{Symbol: "USD_JPY", Ask: "141.2", Bid: "141.0", Status: "OPEN"}},
			}, nil
		}

		if err := CheckAllPositionsLiquidation(c, client); err != nil {
			t.Fatalf("CheckAllPositionsLiquidation failed: %v", err)
		}
		swapFXDMDispatcher(prevDispatcher)
		testDispatcher.closeAndWait()

		var updated models.FXPosition
		if err := gdb.Where("id = ?", posID).First(&updated).Error; err != nil {
			t.Fatalf("failed to query position: %v", err)
		}
		if updated.Margin != 200 {
			t.Errorf("expected concurrent margin addition (200) to be preserved, got %d", updated.Margin)
		}
		if updated.MarginCallNotified {
			t.Errorf("expected MarginCallNotified to remain false when margin changed concurrently")
		}
		if mockRest.createDMCalls != 0 || mockRest.sendMsgCalls != 0 {
			t.Errorf("expected DM to be skipped when margin changed concurrently, got createDM=%d sendMsg=%d", mockRest.createDMCalls, mockRest.sendMsgCalls)
		}
	})

	t.Run("Unmodified margin-call position updates flag and sends DM once", func(t *testing.T) {
		gdb, c, _, _, posID := setupDB(t)
		mockRest := &mockDMRest{}
		client := &bot.Client{Rest: mockRest}

		testDispatcher := newFXDMDispatcher(16, 2)
		prevDispatcher := swapFXDMDispatcher(testDispatcher)
		t.Cleanup(func() {
			swapFXDMDispatcher(prevDispatcher)
		})

		origFetch := fetchTickerData
		defer func() { fetchTickerData = origFetch }()
		fetchTickerData = func() (*TickerResponse, error) {
			return &TickerResponse{
				Status: 0,
				Data:   []TickerData{{Symbol: "USD_JPY", Ask: "141.2", Bid: "141.0", Status: "OPEN"}},
			}, nil
		}

		if err := CheckAllPositionsLiquidation(c, client); err != nil {
			t.Fatalf("first CheckAllPositionsLiquidation failed: %v", err)
		}
		if err := CheckAllPositionsLiquidation(c, client); err != nil {
			t.Fatalf("second CheckAllPositionsLiquidation failed: %v", err)
		}
		swapFXDMDispatcher(prevDispatcher)
		testDispatcher.closeAndWait()

		var updated models.FXPosition
		if err := gdb.Where("id = ?", posID).First(&updated).Error; err != nil {
			t.Fatalf("failed to query position: %v", err)
		}
		if updated.Margin != 100 {
			t.Errorf("expected Margin to remain 100, got %d", updated.Margin)
		}
		if !updated.MarginCallNotified {
			t.Errorf("expected MarginCallNotified to be true")
		}
		if mockRest.sendMsgCalls != 1 {
			t.Errorf("expected exactly 1 margin-call DM, got %d", mockRest.sendMsgCalls)
		}
	})
}

func TestFX_SchedulerGateIdleSkipsDBUntilReconcile(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	var queryCount atomic.Int64
	if err := gdb.Callback().Query().Before("gorm:query").Register("test:count_queries", func(db *gorm.DB) {
		queryCount.Add(1)
	}); err != nil {
		t.Fatalf("failed to register query callback: %v", err)
	}

	origFetch := fetchTickerData
	t.Cleanup(func() { fetchTickerData = origFetch })
	fetchTickerData = func() (*TickerResponse, error) {
		return &TickerResponse{
			Status: 0,
			Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.100", Bid: "150.000", Status: "OPEN"}},
		}, nil
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	gate := newFXWorkGate(defaultFXReconcileInterval)
	gate.now = func() time.Time { return now }

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})

	// Tick 1: gate starts active so pre-existing rows are scanned on startup.
	if err := runFXSchedulerTick(c, nil, gate); err != nil {
		t.Fatalf("initial tick failed: %v", err)
	}
	if got := queryCount.Load(); got != 2 {
		t.Fatalf("expected 2 DB queries on initial scan (positions + orders), got %d", got)
	}
	if gate.active.Load() {
		t.Fatalf("expected gate to transition to idle after empty scan")
	}

	// Ticks 2..60 (t=1s..59s): idle gate must skip all DB queries.
	for sec := 1; sec < 60; sec++ {
		now = now.Add(time.Second)
		if err := runFXSchedulerTick(c, nil, gate); err != nil {
			t.Fatalf("idle tick at %ds failed: %v", sec, err)
		}
	}
	if got := queryCount.Load(); got != 2 {
		t.Fatalf("expected 0 additional DB queries during 59 idle ticks, total got %d", got)
	}

	// Tick 61 (t=60s): periodic reconciliation scan must run.
	now = now.Add(time.Second)
	if err := runFXSchedulerTick(c, nil, gate); err != nil {
		t.Fatalf("reconcile tick at 60s failed: %v", err)
	}
	if got := queryCount.Load(); got != 4 {
		t.Fatalf("expected 2 DB queries on 60s reconciliation scan (total 4), got %d", got)
	}
	if gate.active.Load() {
		t.Fatalf("expected gate to remain idle after empty reconciliation scan")
	}

	// Tick 62 (t=61s): idle again, zero DB queries.
	now = now.Add(time.Second)
	if err := runFXSchedulerTick(c, nil, gate); err != nil {
		t.Fatalf("idle tick at 61s failed: %v", err)
	}
	if got := queryCount.Load(); got != 4 {
		t.Fatalf("expected 0 DB queries right after reconciliation, total got %d", got)
	}

	// Out-of-band DB insert while idle should be discovered on the next 60s reconciliation
	// and keep the gate active for subsequent 1s ticks.
	userID := snowflake.ID(101)
	guildID := snowflake.ID(202)
	_ = gdb.Create(&models.User{ID: userID})
	_ = gdb.Create(&models.Guild{ID: guildID})
	if err := gdb.Create(&models.FXPosition{
		ID:            uuid.New(),
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USD_JPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.0,
		Margin:        100,
		InitialMargin: 100,
		Leverage:      25,
	}).Error; err != nil {
		t.Fatalf("failed to insert out-of-band position: %v", err)
	}

	// Advance to t=120s (60s after last scan at t=60s).
	now = now.Add(59 * time.Second)
	beforeReconcile := queryCount.Load()
	if err := runFXSchedulerTick(c, nil, gate); err != nil {
		t.Fatalf("reconcile tick with out-of-band row failed: %v", err)
	}
	if queryCount.Load() == beforeReconcile {
		t.Fatalf("expected reconciliation tick to query DB")
	}
	if !gate.active.Load() {
		t.Fatalf("expected gate to become active after discovering out-of-band position")
	}

	// Next 1s tick must run immediately because gate is now active.
	now = now.Add(time.Second)
	beforeActiveTick := queryCount.Load()
	if err := runFXSchedulerTick(c, nil, gate); err != nil {
		t.Fatalf("active tick failed: %v", err)
	}
	if queryCount.Load() <= beforeActiveTick {
		t.Fatalf("expected active tick to query DB")
	}
}

func TestFX_SchedulerGateConcurrentNotifyNoLostWakeup(t *testing.T) {
	// Deterministic interleaving: notify arrives while an empty scan is in progress.
	gate := newFXWorkGate(defaultFXReconcileInterval)
	startGen, shouldRun := gate.beginTick()
	if !shouldRun {
		t.Fatal("expected initial beginTick to run")
	}

	// Simulate concurrent order insert notifying the gate mid-scan.
	gate.notify()

	// Empty scan finishes with the stale generation captured before notify().
	gate.finishScan(startGen, false)

	if !gate.active.Load() {
		t.Fatal("expected gate to stay active when notify occurred during empty scan")
	}
	if _, nextShouldRun := gate.beginTick(); !nextShouldRun {
		t.Fatal("expected next tick to run immediately after concurrent notify")
	}

	// Concurrent stress test under -race: notify racing with finishScan(startGen, false).
	for range 1000 {
		g := newFXWorkGate(defaultFXReconcileInterval)
		gen, ok := g.beginTick()
		if !ok {
			t.Fatal("expected initial tick to run")
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			g.notify()
		}()
		go func() {
			defer wg.Done()
			<-start
			g.finishScan(gen, false)
		}()
		close(start)
		wg.Wait()

		if !g.active.Load() {
			t.Fatal("lost wakeup: gate became idle despite concurrent notify")
		}
	}
}

func TestFX_OrderHandlersWakeIdleGate(t *testing.T) {
	setup := func(t *testing.T) (*gorm.DB, *components.Components, *atomic.Int64, *fxWorkGate, snowflake.ID, snowflake.ID) {
		t.Helper()
		gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}
		for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("failed to create table for %T: %v", model, err)
			}
		}

		var queryCount atomic.Int64
		if err := gdb.Callback().Query().Before("gorm:query").Register("test:count_queries", func(db *gorm.DB) {
			queryCount.Add(1)
		}); err != nil {
			t.Fatalf("failed to register query callback: %v", err)
		}

		userID := snowflake.ID(12345)
		guildID := snowflake.ID(67890)
		_ = gdb.Create(&models.User{ID: userID})
		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: 1000})

		tickerCacheMu.Lock()
		tickerCache = &TickerResponse{
			Status: 0,
			Data:   []TickerData{{Symbol: "USD_JPY", Ask: "150.100", Bid: "150.000", Status: "OPEN"}},
		}
		lastFetchTime = time.Now().Add(time.Hour)
		tickerCacheMu.Unlock()

		origGate := fxSchedulerGate
		gate := newFXWorkGate(defaultFXReconcileInterval)
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		gate.now = func() time.Time { return now }
		fxSchedulerGate = gate
		t.Cleanup(func() {
			fxSchedulerGate = origGate
		})

		c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})

		// Drive gate into idle state with an empty scan.
		if err := runFXSchedulerTick(c, nil, gate); err != nil {
			t.Fatalf("initial tick failed: %v", err)
		}
		if gate.active.Load() {
			t.Fatalf("expected gate to be idle after empty scan")
		}

		// Confirm subsequent idle tick executes zero queries.
		now = now.Add(time.Second)
		before := queryCount.Load()
		if err := runFXSchedulerTick(c, nil, gate); err != nil {
			t.Fatalf("idle tick failed: %v", err)
		}
		if queryCount.Load() != before {
			t.Fatalf("expected 0 DB queries while idle")
		}

		return gdb, c, &queryCount, gate, userID, guildID
	}

	t.Run("FXBuyHandler wakes idle gate", func(t *testing.T) {
		_, c, queryCount, gate, userID, guildID := setup(t)
		sessionID := uuid.New()
		fx_sessions.Set(sessionID, &FXSession{
			ID:               sessionID,
			UserID:           userID,
			GuildID:          guildID,
			SelectedSymbol:   "USD_JPY",
			SelectedMargin:   100,
			SelectedLeverage: 0,
		})
		t.Cleanup(func() { fx_sessions.Delete(sessionID) })

		ev := makeVerifyButtonEvent(t, guildID, userID, "play:fx_buy:"+sessionID.String())
		_ = FXBuyHandler(c, ev)

		if !gate.active.Load() {
			t.Fatal("expected FXBuyHandler to wake idle gate")
		}
		before := queryCount.Load()
		if err := runFXSchedulerTick(c, nil, gate); err != nil {
			t.Fatalf("tick after buy failed: %v", err)
		}
		if queryCount.Load() <= before {
			t.Fatal("expected scheduler tick to scan DB after FXBuyHandler woke gate")
		}
	})

	t.Run("FXSellHandler wakes idle gate", func(t *testing.T) {
		_, c, queryCount, gate, userID, guildID := setup(t)
		sessionID := uuid.New()
		fx_sessions.Set(sessionID, &FXSession{
			ID:               sessionID,
			UserID:           userID,
			GuildID:          guildID,
			SelectedSymbol:   "USD_JPY",
			SelectedMargin:   100,
			SelectedLeverage: 0,
		})
		t.Cleanup(func() { fx_sessions.Delete(sessionID) })

		ev := makeVerifyButtonEvent(t, guildID, userID, "play:fx_sell:"+sessionID.String())
		_ = FXSellHandler(c, ev)

		if !gate.active.Load() {
			t.Fatal("expected FXSellHandler to wake idle gate")
		}
		before := queryCount.Load()
		if err := runFXSchedulerTick(c, nil, gate); err != nil {
			t.Fatalf("tick after sell failed: %v", err)
		}
		if queryCount.Load() <= before {
			t.Fatal("expected scheduler tick to scan DB after FXSellHandler woke gate")
		}
	})

	t.Run("FXOrderModalHandler wakes idle gate", func(t *testing.T) {
		_, c, queryCount, gate, userID, guildID := setup(t)
		sessionID := uuid.New()
		fx_sessions.Set(sessionID, &FXSession{
			ID:               sessionID,
			UserID:           userID,
			GuildID:          guildID,
			SelectedSymbol:   "USD_JPY",
			SelectedMargin:   100,
			SelectedLeverage: 0,
		})
		t.Cleanup(func() { fx_sessions.Delete(sessionID) })

		ev := makeFXOrderModalEvent(t, guildID, userID, "play:fx_order_modal:"+sessionID.String(), "149.000", "BUY", "LIMIT")
		_ = FXOrderModalHandler(c, ev)

		if !gate.active.Load() {
			t.Fatal("expected FXOrderModalHandler to wake idle gate")
		}
		before := queryCount.Load()
		if err := runFXSchedulerTick(c, nil, gate); err != nil {
			t.Fatalf("tick after pending order failed: %v", err)
		}
		if queryCount.Load() <= before {
			t.Fatal("expected scheduler tick to scan DB after FXOrderModalHandler woke gate")
		}
	})

	t.Run("FXCloseHandler wakes idle gate", func(t *testing.T) {
		gdb, c, queryCount, gate, userID, guildID := setup(t)
		posID := uuid.New()
		if err := gdb.Create(&models.FXPosition{
			ID:            posID,
			UserID:        userID,
			GuildID:       guildID,
			Symbol:        "USD_JPY",
			Direction:     models.FXPositionDirectionBuy,
			EntryPrice:    150.0,
			Margin:        100,
			InitialMargin: 100,
			Leverage:      1,
		}).Error; err != nil {
			t.Fatalf("failed to create position: %v", err)
		}

		sessionID := uuid.New()
		fx_sessions.Set(sessionID, &FXSession{
			ID:               sessionID,
			UserID:           userID,
			GuildID:          guildID,
			SelectedSymbol:   "USD_JPY",
			SelectedMargin:   100,
			SelectedLeverage: 0,
			ActivePositionID: &posID,
		})
		t.Cleanup(func() { fx_sessions.Delete(sessionID) })

		ev := makeVerifyButtonEvent(t, guildID, userID, "play:fx_close:"+sessionID.String())
		_ = FXCloseHandler(c, ev)

		if !gate.active.Load() {
			t.Fatal("expected FXCloseHandler to wake idle gate")
		}
		before := queryCount.Load()
		if err := runFXSchedulerTick(c, nil, gate); err != nil {
			t.Fatalf("tick after close order failed: %v", err)
		}
		if queryCount.Load() <= before {
			t.Fatal("expected scheduler tick to scan DB after FXCloseHandler woke gate")
		}
	})
}

func TestFX_FetchTickerDataCacheReuseWithinTTL(t *testing.T) {
	if fxTickerCacheTTL != 3*time.Second {
		t.Fatalf("expected default fxTickerCacheTTL to be 3s, got %v", fxTickerCacheTTL)
	}

	var httpCalls atomic.Int64
	forexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":0,"responsetime":"2026-01-01T00:00:00Z","data":[{"symbol":"USD_JPY","ask":"150.100","bid":"150.000","status":"OPEN"}]}`))
	}))
	defer forexSrv.Close()

	cryptoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":0,"responsetime":"2026-01-01T00:00:01Z","data":[{"symbol":"BTC_JPY","ask":"10000000","bid":"9999000","status":"OPEN"}]}`))
	}))
	defer cryptoSrv.Close()

	origForexURL := fxForexTickerURL
	origCryptoURL := fxCryptoTickerURL
	origClient := fxTickerHTTPClient
	origTTL := fxTickerCacheTTL
	fxForexTickerURL = forexSrv.URL
	fxCryptoTickerURL = cryptoSrv.URL
	fxTickerHTTPClient = &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(func() {
		fxForexTickerURL = origForexURL
		fxCryptoTickerURL = origCryptoURL
		fxTickerHTTPClient = origClient
		fxTickerCacheTTL = origTTL
	})

	tickerCacheMu.Lock()
	tickerCache = nil
	lastFetchTime = time.Time{}
	tickerCacheMu.Unlock()

	// Three consecutive calls within the 3-second TTL should issue only the initial 2 HTTP requests (forex + crypto).
	first, err := fetchTickerData()
	if err != nil {
		t.Fatalf("first fetchTickerData failed: %v", err)
	}
	if got := httpCalls.Load(); got != 2 {
		t.Fatalf("expected 2 HTTP calls on cache miss, got %d", got)
	}

	for i := range 2 {
		cached, err := fetchTickerData()
		if err != nil {
			t.Fatalf("cached fetchTickerData call %d failed: %v", i+2, err)
		}
		if cached != first {
			t.Fatalf("expected cached pointer to match initial response on call %d", i+2)
		}
	}
	if got := httpCalls.Load(); got != 2 {
		t.Fatalf("expected 0 extra HTTP calls within 3s TTL (total 2), got %d", got)
	}

	// Once TTL elapses, the next call must refresh from the endpoints.
	fxTickerCacheTTL = 20 * time.Millisecond
	time.Sleep(30 * time.Millisecond)
	if _, err := fetchTickerData(); err != nil {
		t.Fatalf("post-TTL fetchTickerData failed: %v", err)
	}
	if got := httpCalls.Load(); got != 4 {
		t.Fatalf("expected 2 additional HTTP calls after TTL expiry (total 4), got %d", got)
	}
}

func BenchmarkFX_IdleTickGated(b *testing.B) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		b.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.FXPosition{}, &models.FXOrder{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			b.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	var dbQueries atomic.Int64
	if err := gdb.Callback().Query().Before("gorm:query").Register("bench:count_queries", func(db *gorm.DB) {
		dbQueries.Add(1)
	}); err != nil {
		b.Fatalf("failed to register query callback: %v", err)
	}

	var httpCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":0,"responsetime":"2026-01-01T00:00:00Z","data":[]}`))
	}))
	defer srv.Close()

	origForexURL := fxForexTickerURL
	origCryptoURL := fxCryptoTickerURL
	origClient := fxTickerHTTPClient
	fxForexTickerURL = srv.URL
	fxCryptoTickerURL = srv.URL
	fxTickerHTTPClient = srv.Client()
	b.Cleanup(func() {
		fxForexTickerURL = origForexURL
		fxCryptoTickerURL = origCryptoURL
		fxTickerHTTPClient = origClient
	})

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	gate := newFXWorkGate(defaultFXReconcileInterval)
	fixedNow := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	gate.now = func() time.Time { return fixedNow }

	// Warm initial startup scan so gate transitions to idle.
	if err := runFXSchedulerTick(c, nil, gate); err != nil {
		b.Fatalf("warmup tick failed: %v", err)
	}
	dbQueries.Store(0)
	httpCalls.Store(0)

	b.ResetTimer()
	for b.Loop() {
		if err := runFXSchedulerTick(c, nil, gate); err != nil {
			b.Fatalf("runFXSchedulerTick failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(dbQueries.Load())/float64(b.N), "db_queries/op")
	b.ReportMetric(float64(httpCalls.Load())/float64(b.N), "http_reqs/op")
}
