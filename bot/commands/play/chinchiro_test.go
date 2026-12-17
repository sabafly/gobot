package play

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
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

func TestChinchiro_EvaluateHand(t *testing.T) {
	tests := []struct {
		dices []int
		name  string
		score int
		mult  int
	}{
		{[]int{1, 1, 1}, "ピンゾロ", 30, 5},
		{[]int{6, 6, 6}, "ゾロ目 (6)", 26, 3},
		{[]int{2, 2, 2}, "ゾロ目 (2)", 22, 3},
		{[]int{4, 5, 6}, "シゴロ", 10, 2},
		{[]int{1, 2, 3}, "ヒフミ", -1, -2},
		{[]int{3, 3, 5}, "5の目", 5, 1},
		{[]int{2, 4, 4}, "2の目", 2, 1},
		{[]int{1, 4, 6}, "目なし", 0, 0},
	}

	for _, tt := range tests {
		name, score, mult := evaluateHand(tt.dices)
		if name != tt.name || score != tt.score || mult != tt.mult {
			t.Errorf("evaluateHand(%v) = (%s, %d, %d); want (%s, %d, %d)", tt.dices, name, score, mult, tt.name, tt.score, tt.mult)
		}
	}
}

func TestChinchiro_NormalResolution(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	ctx := context.Background()
	_ = components.New(ctx, components.Config{}, dbWrapper)

	hostID := snowflake.ID(1111)
	kid1ID := snowflake.ID(2222)
	kid2ID := snowflake.ID(3333)
	guildID := snowflake.ID(9999)

	_ = gdb.Create(&models.User{ID: hostID})
	_ = gdb.Create(&models.User{ID: kid1ID})
	_ = gdb.Create(&models.User{ID: kid2ID})
	_ = gdb.Create(&models.Guild{ID: guildID})

	// Initial balances
	_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 1000}) // Host starts with 1000
	_ = gdb.Create(&models.Currency{UserID: kid1ID, GuildID: guildID, Points: 100})  // Kid1 starts with 100
	_ = gdb.Create(&models.Currency{UserID: kid2ID, GuildID: guildID, Points: 100})  // Kid2 starts with 100

	bet := int64(10)
	maxLiability := bet * 5 * 2 // 2 kids, max liability 100

	session := &models.ChinchiroSession{
		ID:         uuid.New(),
		GuildID:    guildID,
		HostUserID: hostID,
		Bet:        bet,
		State:      models.ChinchiroStateHostRolling,
		HostPoint:  4, // Host rolled a point of 4
	}

	err = gdb.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(session).Error; err != nil {
			return err
		}
		// Host player
		if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: hostID, IsHost: true}).Error; err != nil {
			return err
		}
		// Kid 1 player
		if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: kid1ID, IsHost: false, Point: 5}).Error; err != nil { // Kid1 wins (5 > 4)
			return err
		}
		// Kid 2 player
		if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: kid2ID, IsHost: false, Point: 3}).Error; err != nil { // Kid2 loses (3 < 4)
			return err
		}

		// Deduct upfront
		if err := currency.DeductPointTx(tx, hostID, guildID, maxLiability); err != nil {
			return err
		}
		if err := currency.DeductPointTx(tx, kid1ID, guildID, bet); err != nil {
			return err
		}
		if err := currency.DeductPointTx(tx, kid2ID, guildID, bet); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("failed to setup session: %v", err)
	}

	// Resolve session
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var dbSession models.ChinchiroSession
		if err := tx.Preload("Players").Where("id = ?", session.ID).First(&dbSession).Error; err != nil {
			return err
		}
		if err := resolveChinchiroNormalResults(tx, &dbSession); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("failed to resolve results: %v", err)
	}

	// Verify points balances:
	// - Kid1 won (1x payout): gets bet back (10 pt) + 10 pt from host = 20 pt. Net point change: +10 pt. Total: 110 pt.
	// - Kid2 lost (1x loss): gets 0 back. Net point change: -10 pt. Total: 90 pt.
	// - Host locked 100 pt: Kid1 won (+10 change to Kid1, so -10 to Host), Kid2 lost (+10 change to Host). Net Host change: 0 pt.
	//   Host gets back maxLiability (100 pt) + netChange (0 pt) = 100 pt. Total: 1000 pt.

	var hostGP, kid1GP, kid2GP models.Currency
	_ = gdb.Where("user_id = ? AND guild_id = ?", hostID, guildID).First(&hostGP)
	_ = gdb.Where("user_id = ? AND guild_id = ?", kid1ID, guildID).First(&kid1GP)
	_ = gdb.Where("user_id = ? AND guild_id = ?", kid2ID, guildID).First(&kid2GP)

	if hostGP.Points != 1000 {
		t.Errorf("Host points = %d, want 1000", hostGP.Points)
	}
	if kid1GP.Points != 110 {
		t.Errorf("Kid1 points = %d, want 110", kid1GP.Points)
	}
	if kid2GP.Points != 90 {
		t.Errorf("Kid2 points = %d, want 90", kid2GP.Points)
	}
}

func TestChinchiro_ZoroResolution(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	hostID := snowflake.ID(1111)
	kid1ID := snowflake.ID(2222)
	guildID := snowflake.ID(9999)

	_ = gdb.Create(&models.User{ID: hostID})
	_ = gdb.Create(&models.User{ID: kid1ID})
	_ = gdb.Create(&models.Guild{ID: guildID})

	// Initial balances
	_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 1000})
	_ = gdb.Create(&models.Currency{UserID: kid1ID, GuildID: guildID, Points: 100})

	bet := int64(10)
	maxLiability := bet * 5 * 1 // 1 kid, max liability 50

	session := &models.ChinchiroSession{
		ID:         uuid.New(),
		GuildID:    guildID,
		HostUserID: hostID,
		Bet:        bet,
		State:      models.ChinchiroStateHostRolling,
		HostPoint:  4, // Host has point of 4
	}

	err = gdb.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(session).Error; err != nil {
			return err
		}
		// Host player
		if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: hostID, IsHost: true}).Error; err != nil {
			return err
		}
		// Kid 1 player: rolled Zoro (3-3-3) => score is 23 (greater than Host's 4)
		if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: kid1ID, IsHost: false, Point: 23}).Error; err != nil {
			return err
		}

		// Deduct upfront
		if err := currency.DeductPointTx(tx, hostID, guildID, maxLiability); err != nil {
			return err
		}
		if err := currency.DeductPointTx(tx, kid1ID, guildID, bet); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("failed to setup session: %v", err)
	}

	// Resolve session
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var dbSession models.ChinchiroSession
		if err := tx.Preload("Players").Where("id = ?", session.ID).First(&dbSession).Error; err != nil {
			return err
		}
		if err := resolveChinchiroNormalResults(tx, &dbSession); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("failed to resolve results: %v", err)
	}

	// Verify points balances:
	// - Kid1 won with Zoro (3x payout): gets bet back (10 pt) + 30 pt from host = 40 pt. Net point change: +30 pt. Total: 130 pt.
	// - Host locked 50 pt: Kid1 won 3x (net -30 to Host).
	//   Host gets back maxLiability (50 pt) + netChange (-30 pt) = 20 pt. Total: 970 pt.

	var hostGP, kid1GP models.Currency
	_ = gdb.Where("user_id = ? AND guild_id = ?", hostID, guildID).First(&hostGP)
	_ = gdb.Where("user_id = ? AND guild_id = ?", kid1ID, guildID).First(&kid1GP)

	if hostGP.Points != 970 {
		t.Errorf("Host points = %d, want 970", hostGP.Points)
	}
	if kid1GP.Points != 130 {
		t.Errorf("Kid1 points = %d, want 130", kid1GP.Points)
	}
}

func TestChinchiro_HostRotation(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	hostID := snowflake.ID(1111)
	kid1ID := snowflake.ID(2222)
	guildID := snowflake.ID(9999)

	_ = gdb.Create(&models.User{ID: hostID})
	_ = gdb.Create(&models.User{ID: kid1ID})
	_ = gdb.Create(&models.Guild{ID: guildID})

	// Initial balances (enough for both to be host once)
	_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 1000})
	_ = gdb.Create(&models.Currency{UserID: kid1ID, GuildID: guildID, Points: 1000})

	bet := int64(10)
	session := &models.ChinchiroSession{
		ID:               uuid.New(),
		GuildID:          guildID,
		HostUserID:       hostID,
		Bet:              bet,
		State:            models.ChinchiroStateHostRolling,
		CurrentHostIndex: 0,
	}

	_ = gdb.Create(session)
	p1 := &models.ChinchiroPlayer{SessionID: session.ID, UserID: hostID, IsHost: true}
	p2 := &models.ChinchiroPlayer{SessionID: session.ID, UserID: kid1ID, IsHost: false}
	_ = gdb.Create(p1)
	_ = gdb.Create(p2)

	// Test rotation
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var dbSession models.ChinchiroSession
		if err := tx.Preload("Players").Where("id = ?", session.ID).First(&dbSession).Error; err != nil {
			return err
		}
		if err := advanceToNextRoundOrFinish(nil, tx, &dbSession, nil); err != nil {
			return err
		}
		return tx.Save(&dbSession).Error
	})
	if err != nil {
		t.Fatalf("failed to advance host: %v", err)
	}

	var dbSession models.ChinchiroSession
	_ = gdb.Preload("Players").Where("id = ?", session.ID).First(&dbSession)

	if dbSession.CurrentHostIndex != 1 {
		t.Errorf("expected CurrentHostIndex to be 1, got %d", dbSession.CurrentHostIndex)
	}
	if dbSession.HostUserID != kid1ID {
		t.Errorf("expected new HostUserID to be %d, got %d", kid1ID, dbSession.HostUserID)
	}
	if dbSession.State != models.ChinchiroStateHostRolling {
		t.Errorf("expected state to be HostRolling, got %s", dbSession.State)
	}

	// Verify player flags were updated
	var players []models.ChinchiroPlayer
	_ = gdb.Where("session_id = ?", session.ID).Find(&players)
	for _, p := range players {
		if p.UserID == kid1ID && !p.IsHost {
			t.Errorf("expected kid1ID to be Host, got isHost: %t", p.IsHost)
		}
		if p.UserID == hostID && p.IsHost {
			t.Errorf("expected hostID to be child, got isHost: %t", p.IsHost)
		}
	}
}

func TestChinchiro_NextRoundEscrowInsufficientKidPoints(t *testing.T) {
	t.Run("2-player pinzoro wipeout commits payout and finishes cleanly", func(t *testing.T) {
		gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}

		for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("failed to create table for %T: %v", model, err)
			}
		}

		dbWrapper := &database.DB{DB: gdb}
		c := components.New(context.Background(), components.Config{}, dbWrapper)

		guildID := snowflake.ID(9999)
		hostID := snowflake.ID(1111)
		kidID := snowflake.ID(2222)
		bet := int64(100)
		maxLiability := bet * 5 * 1 // 500

		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.User{ID: hostID})
		_ = gdb.Create(&models.User{ID: kidID})
		_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 500})
		_ = gdb.Create(&models.Currency{UserID: kidID, GuildID: guildID, Points: 600})

		session := &models.ChinchiroSession{
			ID:               uuid.New(),
			GuildID:          guildID,
			HostUserID:       hostID,
			Bet:              bet,
			State:            models.ChinchiroStateKidsRolling,
			HostDices:        "2,2,4",
			HostPoint:        4,
			CurrentHostIndex: 0,
		}

		err = gdb.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(session).Error; err != nil {
				return err
			}
			if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: hostID, IsHost: true}).Error; err != nil {
				return err
			}
			// Kid rolled Pinzoro (1-1-1, score 30)
			if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: kidID, IsHost: false, Dices: "1,1,1", Point: 30}).Error; err != nil {
				return err
			}
			// Deduct round 1 escrow: host 500 -> 0, kid 600 -> 500
			if err := currency.DeductPointTx(tx, hostID, guildID, maxLiability); err != nil {
				return err
			}
			return currency.DeductPointTx(tx, kidID, guildID, bet)
		})
		if err != nil {
			t.Fatalf("failed to setup session: %v", err)
		}

		// Settle round 1 and advance to next round in a single transaction
		var messages []string
		var finished bool
		err = gdb.Transaction(func(tx *gorm.DB) error {
			var dbSession models.ChinchiroSession
			if err := tx.Preload("Players").Where("id = ?", session.ID).First(&dbSession).Error; err != nil {
				return err
			}
			if err := resolveChinchiroNormalResults(tx, &dbSession); err != nil {
				return err
			}
			msgs, fin, err := advanceToNextRoundOrFinishTx(c, tx, &dbSession, true)
			if err != nil {
				return err
			}
			messages = msgs
			finished = fin
			return tx.Save(&dbSession).Error
		})
		if err != nil {
			t.Fatalf("expected clean finish without rollback, got error: %v", err)
		}
		if !finished {
			t.Errorf("expected session to be finished, got finished=false")
		}
		if len(messages) < 2 {
			t.Errorf("expected round summary and insufficient-points finish notice, got %d messages", len(messages))
		}

		var dbSession models.ChinchiroSession
		if err := gdb.Where("id = ?", session.ID).First(&dbSession).Error; err != nil {
			t.Fatalf("failed to fetch session: %v", err)
		}
		if dbSession.State != models.ChinchiroStateFinished {
			t.Errorf("expected session state FINISHED, got %s", dbSession.State)
		}

		// Verify settled round 1 payouts stayed committed:
		// Host lost 500 (500 -> 0), Kid won 500 (600 -> 1100)
		var hostCur, kidCur models.Currency
		_ = gdb.Where("user_id = ? AND guild_id = ?", hostID, guildID).First(&hostCur)
		_ = gdb.Where("user_id = ? AND guild_id = ?", kidID, guildID).First(&kidCur)
		if hostCur.Points != 0 {
			t.Errorf("Host points = %d, want 0", hostCur.Points)
		}
		if kidCur.Points != 1100 {
			t.Errorf("Kid points = %d, want 1100", kidCur.Points)
		}
	})

	t.Run("3-player underfunded kid commits payout and finishes cleanly", func(t *testing.T) {
		gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}

		for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("failed to create table for %T: %v", model, err)
			}
		}

		dbWrapper := &database.DB{DB: gdb}
		c := components.New(context.Background(), components.Config{}, dbWrapper)

		guildID := snowflake.ID(9999)
		hostID := snowflake.ID(1111)
		kid1ID := snowflake.ID(2222)
		kid2ID := snowflake.ID(3333)
		bet := int64(100)
		maxLiability := bet * 5 * 2 // 1000

		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.User{ID: hostID})
		_ = gdb.Create(&models.User{ID: kid1ID})
		_ = gdb.Create(&models.User{ID: kid2ID})
		_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 2000})
		_ = gdb.Create(&models.Currency{UserID: kid1ID, GuildID: guildID, Points: 100})
		_ = gdb.Create(&models.Currency{UserID: kid2ID, GuildID: guildID, Points: 2000})

		session := &models.ChinchiroSession{
			ID:               uuid.New(),
			GuildID:          guildID,
			HostUserID:       hostID,
			Bet:              bet,
			State:            models.ChinchiroStateKidsRolling,
			HostDices:        "2,2,5",
			HostPoint:        5,
			CurrentHostIndex: 0,
		}

		err = gdb.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(session).Error; err != nil {
				return err
			}
			if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: hostID, IsHost: true}).Error; err != nil {
				return err
			}
			// Kid 1 loses (point 2 < 5), ending at 0pt
			if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: kid1ID, IsHost: false, Dices: "3,3,2", Point: 2}).Error; err != nil {
				return err
			}
			// Kid 2 wins (point 6 > 5), ending at 2100pt
			if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: kid2ID, IsHost: false, Dices: "3,3,6", Point: 6}).Error; err != nil {
				return err
			}
			// Deduct round 1 escrow: host 2000 -> 1000, kid1 100 -> 0, kid2 2000 -> 1900
			if err := currency.DeductPointTx(tx, hostID, guildID, maxLiability); err != nil {
				return err
			}
			if err := currency.DeductPointTx(tx, kid1ID, guildID, bet); err != nil {
				return err
			}
			return currency.DeductPointTx(tx, kid2ID, guildID, bet)
		})
		if err != nil {
			t.Fatalf("failed to setup session: %v", err)
		}

		var messages []string
		var finished bool
		err = gdb.Transaction(func(tx *gorm.DB) error {
			var dbSession models.ChinchiroSession
			if err := tx.Preload("Players").Where("id = ?", session.ID).First(&dbSession).Error; err != nil {
				return err
			}
			if err := resolveChinchiroNormalResults(tx, &dbSession); err != nil {
				return err
			}
			msgs, fin, err := advanceToNextRoundOrFinishTx(c, tx, &dbSession, true)
			if err != nil {
				return err
			}
			messages = msgs
			finished = fin
			return tx.Save(&dbSession).Error
		})
		if err != nil {
			t.Fatalf("expected clean finish without rollback, got error: %v", err)
		}
		if !finished {
			t.Errorf("expected session to be finished, got finished=false")
		}
		// Expect round summary + kid1 host skip + insufficient kid points finish notice
		if len(messages) < 3 {
			t.Errorf("expected at least 3 messages (summary, host skip, finish notice), got %d", len(messages))
		}

		var dbSession models.ChinchiroSession
		if err := gdb.Where("id = ?", session.ID).First(&dbSession).Error; err != nil {
			t.Fatalf("failed to fetch session: %v", err)
		}
		if dbSession.State != models.ChinchiroStateFinished {
			t.Errorf("expected session state FINISHED, got %s", dbSession.State)
		}

		// Verify settled round 1 payouts stayed committed:
		// Host net 0 (2000), Kid1 lost 100 (0), Kid2 won 100 (2100)
		var hostCur, kid1Cur, kid2Cur models.Currency
		_ = gdb.Where("user_id = ? AND guild_id = ?", hostID, guildID).First(&hostCur)
		_ = gdb.Where("user_id = ? AND guild_id = ?", kid1ID, guildID).First(&kid1Cur)
		_ = gdb.Where("user_id = ? AND guild_id = ?", kid2ID, guildID).First(&kid2Cur)
		if hostCur.Points != 2000 {
			t.Errorf("Host points = %d, want 2000", hostCur.Points)
		}
		if kid1Cur.Points != 0 {
			t.Errorf("Kid1 points = %d, want 0", kid1Cur.Points)
		}
		if kid2Cur.Points != 2100 {
			t.Errorf("Kid2 points = %d, want 2100", kid2Cur.Points)
		}
	})

	t.Run("savepoint rolls back partial next-round escrow without reverting settled round", func(t *testing.T) {
		gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}

		for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("failed to create table for %T: %v", model, err)
			}
		}

		dbWrapper := &database.DB{DB: gdb}
		c := components.New(context.Background(), components.Config{}, dbWrapper)

		guildID := snowflake.ID(9999)
		hostID := snowflake.ID(1111)
		kidID := snowflake.ID(2222)
		bet := int64(100)
		maxLiability := bet * 5 * 1 // 500

		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.User{ID: hostID})
		_ = gdb.Create(&models.User{ID: kidID})
		_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 1000})
		_ = gdb.Create(&models.Currency{UserID: kidID, GuildID: guildID, Points: 1000})

		session := &models.ChinchiroSession{
			ID:               uuid.New(),
			GuildID:          guildID,
			HostUserID:       hostID,
			Bet:              bet,
			State:            models.ChinchiroStateKidsRolling,
			HostDices:        "2,2,4",
			HostPoint:        4,
			CurrentHostIndex: 0,
		}

		err = gdb.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(session).Error; err != nil {
				return err
			}
			if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: hostID, IsHost: true}).Error; err != nil {
				return err
			}
			// Kid wins 1x (point 5 > 4): after round 1, host = 900, kid = 1100
			if err := tx.Create(&models.ChinchiroPlayer{SessionID: session.ID, UserID: kidID, IsHost: false, Dices: "2,2,5", Point: 5}).Error; err != nil {
				return err
			}
			if err := currency.DeductPointTx(tx, hostID, guildID, maxLiability); err != nil {
				return err
			}
			return currency.DeductPointTx(tx, kidID, guildID, bet)
		})
		if err != nil {
			t.Fatalf("failed to setup session: %v", err)
		}

		// Simulate a concurrent balance drop for hostID (the round-2 kid) right after
		// nextHost (kidID) is deducted inside the savepoint, bypassing the pre-check.
		var inNextRoundEscrow bool
		var simulatedDrop bool
		if err := gdb.Callback().Update().After("gorm:update").Register("test:simulate_concurrent_spend", func(db *gorm.DB) {
			if !inNextRoundEscrow || simulatedDrop || db.Statement.Table != "currencies" {
				return
			}
			simulatedDrop = true
			// Drain hostID's balance inside the savepoint so the subsequent kid deduction fails
			// with currency.ErrInsufficientPoints.
			_ = db.Session(&gorm.Session{NewDB: true}).Exec(
				"UPDATE currencies SET points = 0 WHERE user_id = ? AND guild_id = ?", hostID, guildID,
			).Error
		}); err != nil {
			t.Fatalf("failed to register callback: %v", err)
		}

		var finished bool
		err = gdb.Transaction(func(tx *gorm.DB) error {
			var dbSession models.ChinchiroSession
			if err := tx.Preload("Players").Where("id = ?", session.ID).First(&dbSession).Error; err != nil {
				return err
			}
			if err := resolveChinchiroNormalResults(tx, &dbSession); err != nil {
				return err
			}
			inNextRoundEscrow = true
			defer func() { inNextRoundEscrow = false }()
			_, fin, err := advanceToNextRoundOrFinishTx(c, tx, &dbSession, true)
			if err != nil {
				return err
			}
			finished = fin
			return tx.Save(&dbSession).Error
		})
		if err != nil {
			t.Fatalf("expected savepoint rollback and clean finish, got error: %v", err)
		}
		if !simulatedDrop {
			t.Fatalf("expected simulated concurrent drop callback to trigger")
		}
		if !finished {
			t.Errorf("expected session to be finished, got finished=false")
		}

		var dbSession models.ChinchiroSession
		if err := gdb.Where("id = ?", session.ID).First(&dbSession).Error; err != nil {
			t.Fatalf("failed to fetch session: %v", err)
		}
		if dbSession.State != models.ChinchiroStateFinished {
			t.Errorf("expected session state FINISHED, got %s", dbSession.State)
		}

		// Verify round 1 payouts stayed committed AND kidID's 500pt round-2 host deduction was rolled back:
		// Host = 900 (1000 - 100), Kid = 1100 (1000 + 100)
		var hostCur, kidCur models.Currency
		_ = gdb.Where("user_id = ? AND guild_id = ?", hostID, guildID).First(&hostCur)
		_ = gdb.Where("user_id = ? AND guild_id = ?", kidID, guildID).First(&kidCur)
		if hostCur.Points != 900 {
			t.Errorf("Host points = %d, want 900", hostCur.Points)
		}
		if kidCur.Points != 1100 {
			t.Errorf("Kid points = %d, want 1100 (round-2 host deduction must be rolled back)", kidCur.Points)
		}
	})
}

func makeVerifyButtonEvent(t *testing.T, guildID snowflake.ID, userID snowflake.ID, customID string) *events.ComponentInteractionCreate {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"type":           discord.InteractionTypeComponent,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "test-token",
		"guild_id":       guildID.String(),
		"locale":         "ja",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member":         map[string]any{"user": map[string]any{"id": userID.String(), "username": "tester"}},
		"message":        map[string]any{"id": "777001", "channel_id": "555001", "content": ""},
		"data": map[string]any{
			"component_type": discord.ComponentTypeButton,
			"custom_id":      customID,
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal button interaction: %v", err)
	}
	var ci discord.ComponentInteraction
	if err := json.Unmarshal(payload, &ci); err != nil {
		t.Fatalf("failed to unmarshal button interaction: %v", err)
	}
	return &events.ComponentInteractionCreate{
		GenericEvent:         events.NewGenericEvent(nil, 0, 0),
		ComponentInteraction: ci,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}
}

func TestChinchiro_ConcurrentCancelRefundsOnce(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "chinchiro_cancel.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	c := components.New(context.Background(), components.Config{}, dbWrapper)

	guildID := snowflake.ID(9999)
	hostID := snowflake.ID(1111)
	kidID := snowflake.ID(2222)
	bet := int64(500)

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: hostID})
	_ = gdb.Create(&models.User{ID: kidID})
	_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 5000})
	_ = gdb.Create(&models.Currency{UserID: kidID, GuildID: guildID, Points: 0})

	sessionID := uuid.New()
	if err := gdb.Create(&models.ChinchiroSession{
		ID:         sessionID,
		GuildID:    guildID,
		HostUserID: hostID,
		Bet:        bet,
		State:      models.ChinchiroStateLobby,
	}).Error; err != nil {
		t.Fatalf("failed to create session: %v", err)
	}
	_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: hostID, IsHost: true})
	_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: kidID, IsHost: false})

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(4)
	for i := 0; i < 4; i++ {
		ev := makeVerifyButtonEvent(t, guildID, hostID, "play:chinchiro_cancel:"+sessionID.String())
		go func(e *events.ComponentInteractionCreate) {
			defer wg.Done()
			<-start
			_ = ChinchiroCancelHandler(c, e)
		}(ev)
	}
	close(start)
	wg.Wait()

	var cur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", kidID, guildID).First(&cur).Error; err != nil {
		t.Fatalf("failed to fetch kid currency: %v", err)
	}
	if cur.Points != bet {
		t.Errorf("expected kid points to be %d (single refund), got %d", bet, cur.Points)
	}

	var count int64
	gdb.Model(&models.ChinchiroSession{}).Where("id = ?", sessionID).Count(&count)
	if count != 0 {
		t.Errorf("expected session to be deleted, count=%d", count)
	}
}

func TestChinchiro_ConcurrentStartDeductsOnce(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "chinchiro_start.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	c := components.New(context.Background(), components.Config{}, dbWrapper)

	guildID := snowflake.ID(9999)
	hostID := snowflake.ID(1111)
	kidID := snowflake.ID(2222)
	bet := int64(100) // maxLiability = 100 * 5 * 1 = 500

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: hostID})
	_ = gdb.Create(&models.User{ID: kidID})
	_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 1000})
	_ = gdb.Create(&models.Currency{UserID: kidID, GuildID: guildID, Points: 0})

	sessionID := uuid.New()
	_ = gdb.Create(&models.ChinchiroSession{
		ID:         sessionID,
		GuildID:    guildID,
		HostUserID: hostID,
		Bet:        bet,
		State:      models.ChinchiroStateLobby,
	})
	_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: hostID, IsHost: true})
	_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: kidID, IsHost: false})

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(4)
	for i := 0; i < 4; i++ {
		ev := makeVerifyButtonEvent(t, guildID, hostID, "play:chinchiro_start:"+sessionID.String())
		go func(e *events.ComponentInteractionCreate) {
			defer wg.Done()
			<-start
			_ = ChinchiroStartHandler(c, e)
		}(ev)
	}
	close(start)
	wg.Wait()

	var hostCur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", hostID, guildID).First(&hostCur).Error; err != nil {
		t.Fatalf("failed to fetch host currency: %v", err)
	}
	if hostCur.Points != 500 {
		t.Errorf("expected host points to be 500 (single liability debit of 500), got %d", hostCur.Points)
	}
}

func TestChinchiro_ConcurrentKidsRollSettlesOnce(t *testing.T) {
	origRoll := rollChinchiroDices
	rollChinchiroDices = func() []int { return []int{3, 3, 5} } // 5の目 (score=5, mult=1)
	t.Cleanup(func() { rollChinchiroDices = origRoll })

	dbPath := filepath.Join(t.TempDir(), "chinchiro_kids_roll.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	dbWrapper := &database.DB{DB: gdb}
	c := components.New(context.Background(), components.Config{}, dbWrapper)

	guildID := snowflake.ID(9999)
	hostID := snowflake.ID(1111)
	kidID := snowflake.ID(2222)
	bet := int64(100) // maxLiability = 500, total escrowed = 600

	_ = gdb.Create(&models.Guild{ID: guildID})
	_ = gdb.Create(&models.User{ID: hostID})
	_ = gdb.Create(&models.User{ID: kidID})
	_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 0})
	_ = gdb.Create(&models.Currency{UserID: kidID, GuildID: guildID, Points: 0})

	sessionID := uuid.New()
	if err := gdb.Create(&models.ChinchiroSession{
		ID:                 sessionID,
		GuildID:            guildID,
		HostUserID:         hostID,
		Bet:                bet,
		State:              models.ChinchiroStateKidsRolling,
		HostDices:          "2,2,4",
		HostRollCount:      1,
		HostPoint:          4, // Host has 4, Kid rolls 5 => Kid wins 1x (gets 200), Host gets 400
		CurrentHostIndex:   1, // Final round with 2 players
		CurrentPlayerIndex: 0,
	}).Error; err != nil {
		t.Fatalf("failed to create session: %v", err)
	}
	_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: hostID, IsHost: true})
	_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: kidID, IsHost: false})

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(4)
	for i := 0; i < 4; i++ {
		ev := makeVerifyButtonEvent(t, guildID, kidID, "play:chinchiro_roll:"+sessionID.String())
		go func(e *events.ComponentInteractionCreate) {
			defer wg.Done()
			<-start
			_ = ChinchiroRollHandler(c, e)
		}(ev)
	}
	close(start)
	wg.Wait()

	var hostCur, kidCur models.Currency
	if err := gdb.Where("user_id = ? AND guild_id = ?", hostID, guildID).First(&hostCur).Error; err != nil {
		t.Fatalf("failed to fetch host currency: %v", err)
	}
	if err := gdb.Where("user_id = ? AND guild_id = ?", kidID, guildID).First(&kidCur).Error; err != nil {
		t.Fatalf("failed to fetch kid currency: %v", err)
	}
	if hostCur.Points+kidCur.Points != 600 {
		t.Errorf("expected total points to be 600 (single payout of maxLiability + bet), got host=%d kid=%d total=%d",
			hostCur.Points, kidCur.Points, hostCur.Points+kidCur.Points)
	}
	if hostCur.Points != 400 || kidCur.Points != 200 {
		t.Errorf("expected host=400 and kid=200, got host=%d kid=%d", hostCur.Points, kidCur.Points)
	}

	var dbSession models.ChinchiroSession
	if err := gdb.Where("id = ?", sessionID).First(&dbSession).Error; err != nil {
		t.Fatalf("failed to fetch session: %v", err)
	}
	if dbSession.State != models.ChinchiroStateFinished {
		t.Errorf("expected session state to be FINISHED, got %s", dbSession.State)
	}
}

func TestChinchiro_ConcurrentHostInstantRollSettlesOnce(t *testing.T) {
	tests := []struct {
		name         string
		dices        []int
		wantHostPts  int64
		wantKidPts   int64
		wantTotalPts int64
	}{
		{
			name:         "instant win Pinzoro",
			dices:        []int{1, 1, 1},
			wantHostPts:  600, // maxLiability (500) + kid bet (100)
			wantKidPts:   0,
			wantTotalPts: 600,
		},
		{
			name:         "instant loss Hifumi",
			dices:        []int{1, 2, 3},
			wantHostPts:  300, // maxLiability (500) - 2*bet (200)
			wantKidPts:   300, // bet (100) + 2*bet (200)
			wantTotalPts: 600,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origRoll := rollChinchiroDices
			rollChinchiroDices = func() []int {
				out := make([]int, len(tt.dices))
				copy(out, tt.dices)
				return out
			}
			t.Cleanup(func() { rollChinchiroDices = origRoll })

			dbPath := filepath.Join(t.TempDir(), "chinchiro_host_instant.db")
			gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
			if err != nil {
				t.Fatalf("failed to open sqlite DB: %v", err)
			}

			for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
				if err := createSQLiteTable(gdb, model); err != nil {
					t.Fatalf("failed to create table for %T: %v", model, err)
				}
			}

			dbWrapper := &database.DB{DB: gdb}
			c := components.New(context.Background(), components.Config{}, dbWrapper)

			guildID := snowflake.ID(9999)
			hostID := snowflake.ID(1111)
			kidID := snowflake.ID(2222)
			bet := int64(100) // maxLiability = 500, total escrowed = 600

			_ = gdb.Create(&models.Guild{ID: guildID})
			_ = gdb.Create(&models.User{ID: hostID})
			_ = gdb.Create(&models.User{ID: kidID})
			_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 0})
			_ = gdb.Create(&models.Currency{UserID: kidID, GuildID: guildID, Points: 0})

			sessionID := uuid.New()
			if err := gdb.Create(&models.ChinchiroSession{
				ID:               sessionID,
				GuildID:          guildID,
				HostUserID:       hostID,
				Bet:              bet,
				State:            models.ChinchiroStateHostRolling,
				CurrentHostIndex: 1, // Final round with 2 players
			}).Error; err != nil {
				t.Fatalf("failed to create session: %v", err)
			}
			_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: hostID, IsHost: true})
			_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: kidID, IsHost: false})

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(4)
			for i := 0; i < 4; i++ {
				ev := makeVerifyButtonEvent(t, guildID, hostID, "play:chinchiro_roll:"+sessionID.String())
				go func(e *events.ComponentInteractionCreate) {
					defer wg.Done()
					<-start
					_ = ChinchiroRollHandler(c, e)
				}(ev)
			}
			close(start)
			wg.Wait()

			var hostCur, kidCur models.Currency
			if err := gdb.Where("user_id = ? AND guild_id = ?", hostID, guildID).First(&hostCur).Error; err != nil {
				t.Fatalf("failed to fetch host currency: %v", err)
			}
			if err := gdb.Where("user_id = ? AND guild_id = ?", kidID, guildID).First(&kidCur).Error; err != nil {
				t.Fatalf("failed to fetch kid currency: %v", err)
			}
			if hostCur.Points+kidCur.Points != tt.wantTotalPts {
				t.Errorf("expected total points to be %d, got host=%d kid=%d total=%d",
					tt.wantTotalPts, hostCur.Points, kidCur.Points, hostCur.Points+kidCur.Points)
			}
			if hostCur.Points != tt.wantHostPts || kidCur.Points != tt.wantKidPts {
				t.Errorf("expected host=%d and kid=%d, got host=%d kid=%d",
					tt.wantHostPts, tt.wantKidPts, hostCur.Points, kidCur.Points)
			}

			var dbSession models.ChinchiroSession
			if err := gdb.Where("id = ?", sessionID).First(&dbSession).Error; err != nil {
				t.Fatalf("failed to fetch session: %v", err)
			}
			if dbSession.State != models.ChinchiroStateFinished {
				t.Errorf("expected session state to be FINISHED, got %s", dbSession.State)
			}
		})
	}
}

func TestChinchiro_ConcurrentMenashiRollGuarded(t *testing.T) {
	origRoll := rollChinchiroDices
	rollChinchiroDices = func() []int { return []int{1, 4, 6} } // 目なし (score=0, mult=0)
	t.Cleanup(func() { rollChinchiroDices = origRoll })

	t.Run("host menashi roll count bounded", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "chinchiro_host_menashi.db")
		gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}

		for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("failed to create table for %T: %v", model, err)
			}
		}

		dbWrapper := &database.DB{DB: gdb}
		c := components.New(context.Background(), components.Config{}, dbWrapper)

		guildID := snowflake.ID(9999)
		hostID := snowflake.ID(1111)
		kidID := snowflake.ID(2222)

		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.User{ID: hostID})
		_ = gdb.Create(&models.User{ID: kidID})

		sessionID := uuid.New()
		_ = gdb.Create(&models.ChinchiroSession{
			ID:               sessionID,
			GuildID:          guildID,
			HostUserID:       hostID,
			Bet:              100,
			State:            models.ChinchiroStateHostRolling,
			HostRollCount:    2, // Next roll is the 3rd roll -> transitions to KidsRolling
			CurrentHostIndex: 0,
		})
		_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: hostID, IsHost: true})
		_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: kidID, IsHost: false})

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(4)
		for i := 0; i < 4; i++ {
			ev := makeVerifyButtonEvent(t, guildID, hostID, "play:chinchiro_roll:"+sessionID.String())
			go func(e *events.ComponentInteractionCreate) {
				defer wg.Done()
				<-start
				_ = ChinchiroRollHandler(c, e)
			}(ev)
		}
		close(start)
		wg.Wait()

		var dbSession models.ChinchiroSession
		if err := gdb.Where("id = ?", sessionID).First(&dbSession).Error; err != nil {
			t.Fatalf("failed to fetch session: %v", err)
		}
		if dbSession.HostRollCount != 3 {
			t.Errorf("expected HostRollCount to be 3, got %d", dbSession.HostRollCount)
		}
		if dbSession.State != models.ChinchiroStateKidsRolling {
			t.Errorf("expected state to be KIDS_ROLLING, got %s", dbSession.State)
		}
	})

	t.Run("kid third menashi roll settles once", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "chinchiro_kid_menashi.db")
		gdb, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{})
		if err != nil {
			t.Fatalf("failed to open sqlite DB: %v", err)
		}

		for _, model := range []any{&models.User{}, &models.Guild{}, &models.Currency{}, &models.CurrencyConfig{}, &models.ChinchiroSession{}, &models.ChinchiroPlayer{}, &models.CurrencySeason{}, &models.CurrencySeasonUser{}} {
			if err := createSQLiteTable(gdb, model); err != nil {
				t.Fatalf("failed to create table for %T: %v", model, err)
			}
		}

		dbWrapper := &database.DB{DB: gdb}
		c := components.New(context.Background(), components.Config{}, dbWrapper)

		guildID := snowflake.ID(9999)
		hostID := snowflake.ID(1111)
		kidID := snowflake.ID(2222)

		_ = gdb.Create(&models.Guild{ID: guildID})
		_ = gdb.Create(&models.User{ID: hostID})
		_ = gdb.Create(&models.User{ID: kidID})
		_ = gdb.Create(&models.Currency{UserID: hostID, GuildID: guildID, Points: 0})
		_ = gdb.Create(&models.Currency{UserID: kidID, GuildID: guildID, Points: 0})

		sessionID := uuid.New()
		_ = gdb.Create(&models.ChinchiroSession{
			ID:                 sessionID,
			GuildID:            guildID,
			HostUserID:         hostID,
			Bet:                100,
			State:              models.ChinchiroStateKidsRolling,
			HostPoint:          4,
			HostRollCount:      1,
			CurrentHostIndex:   1,
			CurrentPlayerIndex: 0,
		})
		_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: hostID, IsHost: true})
		_ = gdb.Create(&models.ChinchiroPlayer{SessionID: sessionID, UserID: kidID, IsHost: false, RollCount: 2})

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(4)
		for i := 0; i < 4; i++ {
			ev := makeVerifyButtonEvent(t, guildID, kidID, "play:chinchiro_roll:"+sessionID.String())
			go func(e *events.ComponentInteractionCreate) {
				defer wg.Done()
				<-start
				_ = ChinchiroRollHandler(c, e)
			}(ev)
		}
		close(start)
		wg.Wait()

		var hostCur, kidCur models.Currency
		_ = gdb.Where("user_id = ? AND guild_id = ?", hostID, guildID).First(&hostCur)
		_ = gdb.Where("user_id = ? AND guild_id = ?", kidID, guildID).First(&kidCur)
		if hostCur.Points+kidCur.Points != 600 {
			t.Errorf("expected total points to be 600, got host=%d kid=%d total=%d",
				hostCur.Points, kidCur.Points, hostCur.Points+kidCur.Points)
		}
		if hostCur.Points != 600 || kidCur.Points != 0 {
			t.Errorf("expected host=600 and kid=0 (kid Menashi loses to host 4), got host=%d kid=%d",
				hostCur.Points, kidCur.Points)
		}

		var dbSession models.ChinchiroSession
		if err := gdb.Where("id = ?", sessionID).First(&dbSession).Error; err != nil {
			t.Fatalf("failed to fetch session: %v", err)
		}
		if dbSession.State != models.ChinchiroStateFinished {
			t.Errorf("expected session state to be FINISHED, got %s", dbSession.State)
		}
	})
}
