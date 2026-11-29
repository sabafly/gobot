package bet

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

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
		dbType := strings.ToLower(field.TagSettings["TYPE"])
		switch {
		case field.DataType == "time" || dbType == "datetime" || dbType == "timestamp":
			colType = "DATETIME"
		case field.DataType == "int" || field.DataType == "uint" || strings.Contains(dbType, "int"):
			colType = "INTEGER"
		case field.DataType == "bool":
			colType = "INTEGER"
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

func setupTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	for _, m := range []any{
		&models.User{},
		&models.Currency{},
		&models.CurrencySeason{},
		&models.CurrencySeasonUser{},
	} {
		if err := createSQLiteTable(db, m); err != nil {
			t.Fatalf("failed to create sqlite table for %T: %v", m, err)
		}
	}
	if err := db.AutoMigrate(
		&models.BetSession{},
		&models.BetSessionOption{},
		&models.BetWager{},
	); err != nil {
		t.Fatalf("failed to migrate bet models: %v", err)
	}
	return db
}

func seedBalance(t *testing.T, db *gorm.DB, guildID, userID snowflake.ID, points int64) {
	t.Helper()
	if err := db.FirstOrCreate(&models.User{ID: userID}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := db.Create(&models.Currency{UserID: userID, GuildID: guildID, Points: points}).Error; err != nil {
		t.Fatalf("seed currency: %v", err)
	}
}

func getBalance(t *testing.T, db *gorm.DB, guildID, userID snowflake.ID) int64 {
	t.Helper()
	var c models.Currency
	if err := db.Where("user_id = ? AND guild_id = ?", userID, guildID).First(&c).Error; err != nil {
		if stderrors.Is(err, gorm.ErrRecordNotFound) {
			return 0
		}
		t.Fatalf("get balance: %v", err)
	}
	return c.Points
}

func getSeasonEarned(t *testing.T, db *gorm.DB, seasonID uuid.UUID, userID snowflake.ID) int64 {
	t.Helper()
	var su models.CurrencySeasonUser
	if err := db.Where("season_id = ? AND user_id = ?", seasonID, userID).First(&su).Error; err != nil {
		if stderrors.Is(err, gorm.ErrRecordNotFound) {
			return 0
		}
		t.Fatalf("get season earned: %v", err)
	}
	return su.PointsEarned
}

// countLayoutComponentsAndText recursively counts every component (including children) and sums TextDisplay runes.
func countLayoutComponentsAndText(comps []discord.LayoutComponent) (totalComponents int, totalTextRunes int) {
	for _, c := range comps {
		totalComponents++
		switch v := c.(type) {
		case discord.ContainerComponent:
			for _, sub := range v.Components {
				totalComponents++
				if td, ok := sub.(discord.TextDisplayComponent); ok {
					totalTextRunes += utf8.RuneCountInString(td.Content)
				}
			}
		case discord.ActionRowComponent:
			totalComponents += len(v.Components)
		case discord.TextDisplayComponent:
			totalTextRunes += utf8.RuneCountInString(v.Content)
		}
	}
	return totalComponents, totalTextRunes
}

func TestService_PollFullLifecycleAndDoubleSettleGuard(t *testing.T) {
	db := setupTestDB(t)
	svc := NewService(db)
	guildID := snowflake.ID(1000)
	channelID := snowflake.ID(2000)
	owner := snowflake.ID(1)
	u1 := snowflake.ID(2)
	u2 := snowflake.ID(3)

	seedBalance(t, db, guildID, owner, 500)
	seedBalance(t, db, guildID, u1, 1000)
	seedBalance(t, db, guildID, u2, 1000)

	season := models.CurrencySeason{ID: uuid.New(), GuildID: guildID, Name: "S1", IsActive: true}
	if err := db.Create(&season).Error; err != nil {
		t.Fatalf("create season: %v", err)
	}

	view, err := svc.CreatePoll(CreatePollInput{
		GuildID:         guildID,
		ChannelID:       channelID,
		OwnerID:         owner,
		Title:           "Who wins?",
		Options:         []string{"Alpha", "Beta"},
		AllowVoteChange: true,
		PrizePool:       200,
		Locale:          "ja",
	})
	if err != nil {
		t.Fatalf("CreatePoll failed: %v", err)
	}
	if getBalance(t, db, guildID, owner) != 300 {
		t.Fatalf("expected owner balance=300 after 200 prize pool, got %d", getBalance(t, db, guildID, owner))
	}

	optA := view.Options[0].Option.ID
	optB := view.Options[1].Option.ID

	if _, err := svc.PlaceWager(view.Session.ID, u1, optA, 100); err != nil {
		t.Fatalf("u1 initial wager: %v", err)
	}
	if _, err := svc.PlaceWager(view.Session.ID, u1, optA, 50); !stderrors.Is(err, ErrCannotDecreaseWager) {
		t.Fatalf("expected ErrCannotDecreaseWager, got %v", err)
	}
	res, err := svc.PlaceWager(view.Session.ID, u1, optB, 300)
	if err != nil || !res.Updated {
		t.Fatalf("u1 update wager failed: %v", err)
	}
	if getBalance(t, db, guildID, u1) != 700 {
		t.Fatalf("expected u1 balance=700, got %d", getBalance(t, db, guildID, u1))
	}

	if _, err := svc.PlaceWager(view.Session.ID, u2, optA, 200); err != nil {
		t.Fatalf("u2 wager: %v", err)
	}

	if _, err := svc.CloseVoting(view.Session.ID); err != nil {
		t.Fatalf("CloseVoting failed: %v", err)
	}
	if _, err := svc.PlaceWager(view.Session.ID, u2, optA, 500); !stderrors.Is(err, ErrVotingClosed) {
		t.Fatalf("expected ErrVotingClosed after close, got %v", err)
	}

	settledView, settlement, err := svc.SettleSession(view.Session.ID, []uuid.UUID{optB})
	if err != nil {
		t.Fatalf("SettleSession failed: %v", err)
	}
	if settledView.Session.Status != models.BetStatusFinished {
		t.Fatalf("expected finished status, got %s", settledView.Session.Status)
	}
	if !settledView.Options[1].Option.IsWinner {
		t.Fatal("expected optB IsWinner=true")
	}
	if settlement.TotalCreditOut != 700 {
		t.Fatalf("expected TotalCreditOut=700, got %d", settlement.TotalCreditOut)
	}
	if getBalance(t, db, guildID, u1) != 1400 {
		t.Fatalf("expected u1 final balance=1400, got %d", getBalance(t, db, guildID, u1))
	}
	if got := getSeasonEarned(t, db, season.ID, u1); got != 400 {
		t.Errorf("expected u1 season net=+400, got %d", got)
	}
	if got := getSeasonEarned(t, db, season.ID, u2); got != -200 {
		t.Errorf("expected u2 season net=-200, got %d", got)
	}

	if _, _, err := svc.SettleSession(view.Session.ID, []uuid.UUID{optB}); !stderrors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition on double settle, got %v", err)
	}
	if _, _, err := svc.CancelSession(view.Session.ID); !stderrors.Is(err, ErrSessionTerminal) {
		t.Fatalf("expected ErrSessionTerminal on cancel after finish, got %v", err)
	}
}

func TestService_DeadlinesEnforcedBeforeSchedulerRuns(t *testing.T) {
	db := setupTestDB(t)
	svc := NewService(db)
	guildID := snowflake.ID(1000)
	owner := snowflake.ID(1)
	u1 := snowflake.ID(2)
	seedBalance(t, db, guildID, u1, 1000)

	past := time.Now().Add(-1 * time.Minute)
	raceView, err := svc.CreateRace(CreateRaceInput{
		GuildID:       guildID,
		ChannelID:     snowflake.ID(2000),
		OwnerID:       owner,
		Title:         "Expired Entry Race",
		EntryDeadline: &past,
	})
	if err != nil {
		t.Fatalf("CreateRace: %v", err)
	}
	if _, err := svc.EnterRace(raceView.Session.ID, u1, "LateRunner"); !stderrors.Is(err, ErrEntryClosed) {
		t.Fatalf("expected ErrEntryClosed when entry_deadline passed, got %v", err)
	}

	pollView, err := svc.CreatePoll(CreatePollInput{
		GuildID:      guildID,
		ChannelID:    snowflake.ID(2000),
		OwnerID:      owner,
		Title:        "Expired Vote Poll",
		Options:      []string{"A", "B"},
		VoteDeadline: &past,
	})
	if err != nil {
		t.Fatalf("CreatePoll: %v", err)
	}
	if _, err := svc.PlaceWager(pollView.Session.ID, u1, pollView.Options[0].Option.ID, 100); !stderrors.Is(err, ErrVotingClosed) {
		t.Fatalf("expected ErrVotingClosed when vote_deadline passed, got %v", err)
	}
}

func TestService_PanelNeedsSyncFlagLifecycle(t *testing.T) {
	db := setupTestDB(t)
	svc := NewService(db)
	guildID := snowflake.ID(1000)

	view, err := svc.CreatePoll(CreatePollInput{
		GuildID:   guildID,
		ChannelID: snowflake.ID(2000),
		OwnerID:   snowflake.ID(1),
		Title:     "Resync Test",
		Options:   []string{"A", "B"},
	})
	if err != nil {
		t.Fatalf("CreatePoll: %v", err)
	}
	if err := svc.SetMessageID(view.Session.ID, snowflake.ID(99999)); err != nil {
		t.Fatalf("SetMessageID: %v", err)
	}
	if _, err := svc.CloseVoting(view.Session.ID); err != nil {
		t.Fatalf("CloseVoting: %v", err)
	}

	ids, err := svc.FindSessionsNeedingPanelSync()
	if err != nil {
		t.Fatalf("FindSessionsNeedingPanelSync: %v", err)
	}
	if len(ids) != 1 || ids[0] != view.Session.ID {
		t.Fatalf("expected session %s to need panel sync, got %v", view.Session.ID, ids)
	}

	if err := svc.MarkPanelSynced(view.Session.ID); err != nil {
		t.Fatalf("MarkPanelSynced: %v", err)
	}
	ids, err = svc.FindSessionsNeedingPanelSync()
	if err != nil {
		t.Fatalf("FindSessionsNeedingPanelSync after mark: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("expected 0 sessions needing sync after MarkPanelSynced, got %d", len(ids))
	}
}

func TestService_AllowVoteChangeFalseRejectsSwitch(t *testing.T) {
	db := setupTestDB(t)
	svc := NewService(db)
	guildID := snowflake.ID(1000)
	u1 := snowflake.ID(2)
	seedBalance(t, db, guildID, u1, 1000)

	view, err := svc.CreatePoll(CreatePollInput{
		GuildID:         guildID,
		ChannelID:       snowflake.ID(2000),
		OwnerID:         snowflake.ID(1),
		Title:           "No switch",
		Options:         []string{"A", "B"},
		AllowVoteChange: false,
	})
	if err != nil {
		t.Fatalf("CreatePoll: %v", err)
	}
	if _, err := svc.PlaceWager(view.Session.ID, u1, view.Options[0].Option.ID, 100); err != nil {
		t.Fatalf("initial wager: %v", err)
	}
	if _, err := svc.PlaceWager(view.Session.ID, u1, view.Options[1].Option.ID, 200); !stderrors.Is(err, ErrCannotChangeOption) {
		t.Fatalf("expected ErrCannotChangeOption, got %v", err)
	}
	if _, err := svc.PlaceWager(view.Session.ID, u1, view.Options[0].Option.ID, 250); err != nil {
		t.Fatalf("increase on same option failed: %v", err)
	}
	if getBalance(t, db, guildID, u1) != 750 {
		t.Fatalf("expected balance=750, got %d", getBalance(t, db, guildID, u1))
	}
}

func TestService_RaceEntryDeadlineCancelRefundsPrizePoolEvenWithoutEntryFee(t *testing.T) {
	db := setupTestDB(t)
	svc := NewService(db)
	guildID := snowflake.ID(1000)
	channelID := snowflake.ID(2000)
	owner := snowflake.ID(1)
	entrant := snowflake.ID(2)

	seedBalance(t, db, guildID, owner, 1000)
	seedBalance(t, db, guildID, entrant, 500)

	season := models.CurrencySeason{ID: uuid.New(), GuildID: guildID, Name: "S1", IsActive: true}
	if err := db.Create(&season).Error; err != nil {
		t.Fatalf("create season: %v", err)
	}

	future := time.Now().Add(5 * time.Minute)
	view, err := svc.CreateRace(CreateRaceInput{
		GuildID:       guildID,
		ChannelID:     channelID,
		OwnerID:       owner,
		Title:         "Zero-fee Race",
		EntryFee:      0,
		PrizePool:     400,
		EntryDeadline: &future,
	})
	if err != nil {
		t.Fatalf("CreateRace failed: %v", err)
	}
	if getBalance(t, db, guildID, owner) != 600 {
		t.Fatalf("expected owner balance=600, got %d", getBalance(t, db, guildID, owner))
	}

	if _, err := svc.EnterRace(view.Session.ID, entrant, "Runner1"); err != nil {
		t.Fatalf("EnterRace failed: %v", err)
	}

	// Simulate deadline elapsed by passing future + 1 minute
	updatedView, settlement, transitioned, err := svc.ProcessExpiredEntry(view.Session.ID, future.Add(time.Minute))
	if err != nil {
		t.Fatalf("ProcessExpiredEntry failed: %v", err)
	}
	if !transitioned || updatedView == nil {
		t.Fatalf("expected transitioned=true and non-nil updatedView, got transitioned=%v updatedView=%v", transitioned, updatedView)
	}
	if updatedView.Session.Status != models.BetStatusCancelled {
		t.Fatalf("expected cancelled status, got %v", updatedView.Session.Status)
	}
	if settlement == nil || settlement.TotalCreditOut != 400 {
		t.Fatalf("expected 400 refund, got %+v", settlement)
	}
	if getBalance(t, db, guildID, owner) != 1000 {
		t.Fatalf("expected owner balance restored to 1000, got %d", getBalance(t, db, guildID, owner))
	}
	if got := getSeasonEarned(t, db, season.ID, owner); got != 0 {
		t.Errorf("expected owner season net=0 after cancel, got %d", got)
	}
}

func TestService_InsufficientBalanceDoesNotCreateSession(t *testing.T) {
	db := setupTestDB(t)
	svc := NewService(db)
	guildID := snowflake.ID(1000)
	owner := snowflake.ID(1)
	seedBalance(t, db, guildID, owner, 50)

	_, err := svc.CreatePoll(CreatePollInput{
		GuildID:   guildID,
		ChannelID: snowflake.ID(2000),
		OwnerID:   owner,
		Title:     "Too rich",
		Options:   []string{"A", "B"},
		PrizePool: 100,
	})
	var balErr *InsufficientBalanceError
	if !stderrors.As(err, &balErr) {
		t.Fatalf("expected InsufficientBalanceError, got %v", err)
	}
	if balErr.Required != 100 || balErr.Available != 50 {
		t.Fatalf("unexpected balance error details: %+v", balErr)
	}

	var count int64
	if err := db.Model(&models.BetSession{}).Count(&count).Error; err != nil {
		t.Fatalf("failed to count sessions: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 sessions created on insufficient balance, got %d", count)
	}
}

func TestDiscordAPILimits_MaxLoadPanelListAndResult(t *testing.T) {
	// 1. 25 options each with 80-char label + 100-char title
	longLabel := strings.Repeat("あ", models.MaxBetOptionLabelLength)
	longTitle := strings.Repeat("題", models.MaxBetTitleLength)
	opts := make([]OptionSummary, models.MaxBetOptions)
	winnerLabels := make([]string, models.MaxBetOptions)
	for i := range opts {
		opts[i] = OptionSummary{
			Option: models.BetSessionOption{
				ID:       uuid.New(),
				Position: i,
				Label:    longLabel,
				IsWinner: true,
			},
			WagerCount:  999,
			TotalAmount: 9999999,
		}
		winnerLabels[i] = longLabel
	}
	view := &SessionView{
		Session: models.BetSession{
			ID:              uuid.New(),
			OwnerID:         snowflake.ID(1),
			Title:           longTitle,
			Mode:            models.BetModePoll,
			Status:          models.BetStatusVoting,
			AllowVoteChange: true,
			PrizePool:       9999999,
		},
		Options:      opts,
		TotalWagers:  24975,
		TotalBetPool: 249999975,
	}

	layout := buildSessionLayout(view, "通貨名", discord.LocaleJapanese)
	if len(layout) != 3 {
		t.Fatalf("expected 3 top-level layout components, got %d", len(layout))
	}
	totalComps, totalText := countLayoutComponentsAndText(layout)
	if totalComps > discordMaxComponentsTotal {
		t.Errorf("panel total components %d exceeds Discord limit %d", totalComps, discordMaxComponentsTotal)
	}
	if totalText > discordMaxTextDisplayTotal {
		t.Errorf("panel total TextDisplay runes %d exceeds Discord limit %d", totalText, discordMaxTextDisplayTotal)
	}

	// 2. 25 winners x 80-char labels -> settlement announcement must stay <= 2,000 chars
	announcement := buildSettlementAnnouncement(&SettlementResult{
		WinnerLabels: winnerLabels,
		TotalBetPool: 249999975,
		PrizePool:    9999999,
		EntryFeePool: 100000,
	}, "通貨名", discord.LocaleJapanese)
	if n := utf8.RuneCountInString(announcement); n > discordMaxMessageContentChars {
		t.Errorf("settlement announcement length %d exceeds Discord 2,000-char Content limit", n)
	}

	// 3. /bet list with 25 sessions each with 100-char title + jump links -> every page <= 4,000 chars & <= 40 components
	sessions := make([]models.BetSession, 25)
	for i := range sessions {
		sessions[i] = models.BetSession{
			ID:        uuid.New(),
			GuildID:   snowflake.ID(123456789012345678),
			ChannelID: snowflake.ID(234567890123456789),
			MessageID: snowflake.ID(345678901234567890),
			Title:     longTitle,
			Mode:      models.BetModeRace,
			Status:    models.BetStatusVoting,
		}
	}
	pages := buildListPages(sessions, discord.LocaleJapanese)
	if len(pages) < 2 {
		t.Fatalf("expected 25 max-length sessions to be split across >= 2 pages, got %d", len(pages))
	}
	for idx := range pages {
		pageLayout := buildListPageLayout(pages, idx, discord.LocaleJapanese)
		pComps, pText := countLayoutComponentsAndText(pageLayout)
		if pComps > discordMaxComponentsTotal {
			t.Errorf("list page %d components %d exceeds Discord limit %d", idx, pComps, discordMaxComponentsTotal)
		}
		if pText > discordMaxTextDisplayTotal {
			t.Errorf("list page %d TextDisplay runes %d exceeds Discord limit %d", idx, pText, discordMaxTextDisplayTotal)
		}
	}
}

func TestService_ReusingComponentsGormDBDoesNotLeakTableAcrossQueries(t *testing.T) {
	db := setupTestDB(t)
	// Simulate c.GormDB(), which returns a chainable DB (clone=2) with WithContext + Preload(clause.Associations).
	componentsStyleDB := db.WithContext(context.Background()).Preload(clause.Associations)
	svc := NewService(componentsStyleDB)

	guildID := snowflake.ID(1000)
	owner := snowflake.ID(1)
	view, err := svc.CreatePoll(CreatePollInput{
		GuildID:   guildID,
		ChannelID: snowflake.ID(2000),
		OwnerID:   owner,
		Title:     "GormDB Reuse Test",
		Options:   []string{"Opt1", "Opt2"},
	})
	if err != nil {
		t.Fatalf("CreatePoll failed: %v", err)
	}

	// Exact sequence executed by handleCloseVoteButton: GetSession followed by CloseVoting on the same Service.
	if _, err := svc.GetSession(view.Session.ID); err != nil {
		t.Fatalf("GetSession failed: %v", err)
	}
	closedView, err := svc.CloseVoting(view.Session.ID)
	if err != nil {
		t.Fatalf("CloseVoting failed after GetSession (table leak regression): %v", err)
	}
	if closedView.Session.Status != models.BetStatusClosed {
		t.Fatalf("expected closed status, got %s", closedView.Session.Status)
	}
	if len(closedView.Options) != 2 {
		t.Fatalf("expected 2 options in closedView, got %d", len(closedView.Options))
	}
}
