package bet

import (
	stderrors "errors"
	"math"
	"testing"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/database/models"
)

func TestCalculateSettlement_PollProportionalLargestRemainder(t *testing.T) {
	optA := uuid.New()
	optB := uuid.New()
	owner := snowflake.ID(100)
	u1 := snowflake.ID(1)
	u2 := snowflake.ID(2)
	u3 := snowflake.ID(3)
	uLoser := snowflake.ID(4)

	res, err := CalculateSettlement(SettlementInput{
		Mode:      models.BetModePoll,
		OwnerID:   owner,
		PrizePool: 0,
		Options: []models.BetSessionOption{
			{ID: optA, Label: "A", Position: 0},
			{ID: optB, Label: "B", Position: 1},
		},
		Wagers: []models.BetWager{
			{UserID: u3, OptionID: optA, Amount: 10},
			{UserID: u1, OptionID: optA, Amount: 10},
			{UserID: u2, OptionID: optA, Amount: 10},
			{UserID: uLoser, OptionID: optB, Amount: 1},
		},
		WinnerOptionIDs: []uuid.UUID{optA},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.TotalBetPool != 31 {
		t.Fatalf("expected TotalBetPool=31, got %d", res.TotalBetPool)
	}
	if res.TotalCreditOut != 31 {
		t.Fatalf("expected TotalCreditOut=31 (no lost remainder), got %d", res.TotalCreditOut)
	}
	if res.BurnedBetPool != 0 {
		t.Fatalf("expected BurnedBetPool=0, got %d", res.BurnedBetPool)
	}
	if res.UserSummaries[u1].WagerPayout != 11 {
		t.Errorf("expected u1 payout=11, got %d", res.UserSummaries[u1].WagerPayout)
	}
	if res.UserSummaries[u2].WagerPayout != 10 {
		t.Errorf("expected u2 payout=10, got %d", res.UserSummaries[u2].WagerPayout)
	}
	if res.UserSummaries[u3].WagerPayout != 10 {
		t.Errorf("expected u3 payout=10, got %d", res.UserSummaries[u3].WagerPayout)
	}
	if res.UserSummaries[uLoser].WagerPayout != 0 {
		t.Errorf("expected loser payout=0, got %d", res.UserSummaries[uLoser].WagerPayout)
	}
}

func TestCalculateSettlement_ZeroWinnersBurnAndRefundPrizePool(t *testing.T) {
	optA := uuid.New()
	optB := uuid.New()
	owner := snowflake.ID(999)
	bettor := snowflake.ID(10)

	res, err := CalculateSettlement(SettlementInput{
		Mode:      models.BetModePoll,
		OwnerID:   owner,
		PrizePool: 1000,
		Options: []models.BetSessionOption{
			{ID: optA, Label: "A", Position: 0},
			{ID: optB, Label: "B", Position: 1},
		},
		Wagers: []models.BetWager{
			{UserID: bettor, OptionID: optB, Amount: 500},
		},
		WinnerOptionIDs: []uuid.UUID{optA},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.BurnedBetPool != 500 {
		t.Errorf("expected BurnedBetPool=500, got %d", res.BurnedBetPool)
	}
	if res.UserSummaries[bettor].TotalCredit() != 0 {
		t.Errorf("expected bettor credit=0, got %d", res.UserSummaries[bettor].TotalCredit())
	}
	if res.UserSummaries[owner].RefundedPrizePool != 1000 || res.UserSummaries[owner].TotalCredit() != 1000 {
		t.Errorf("expected owner prizePool refund=1000, got %+v", res.UserSummaries[owner])
	}
	if res.TotalCreditOut != 1000 {
		t.Errorf("expected TotalCreditOut=1000, got %d", res.TotalCreditOut)
	}
}

func TestCalculateSettlement_RaceMultipleWinnersAndEntryPool(t *testing.T) {
	opt1 := uuid.New()
	opt2 := uuid.New()
	opt3 := uuid.New()
	e1 := snowflake.ID(10)
	e2 := snowflake.ID(20)
	e3 := snowflake.ID(30)
	owner := snowflake.ID(100)
	bettor := snowflake.ID(200)

	res, err := CalculateSettlement(SettlementInput{
		Mode:      models.BetModeRace,
		OwnerID:   owner,
		PrizePool: 200,
		EntryFee:  101,
		Options: []models.BetSessionOption{
			{ID: opt1, Label: "E1", Position: 0, EntrantUserID: &e1},
			{ID: opt2, Label: "E2", Position: 1, EntrantUserID: &e2},
			{ID: opt3, Label: "E3", Position: 2, EntrantUserID: &e3},
		},
		Wagers: []models.BetWager{
			{UserID: bettor, OptionID: opt1, Amount: 400},
		},
		WinnerOptionIDs: []uuid.UUID{opt1, opt2},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.EntryFeePool != 303 {
		t.Errorf("expected EntryFeePool=303, got %d", res.EntryFeePool)
	}
	if res.UserSummaries[e1].EntryPayout != 152 {
		t.Errorf("expected e1 EntryPayout=152, got %d", res.UserSummaries[e1].EntryPayout)
	}
	if res.UserSummaries[e2].EntryPayout != 151 {
		t.Errorf("expected e2 EntryPayout=151, got %d", res.UserSummaries[e2].EntryPayout)
	}
	if res.UserSummaries[e3].EntryPayout != 0 {
		t.Errorf("expected e3 EntryPayout=0, got %d", res.UserSummaries[e3].EntryPayout)
	}
	if res.UserSummaries[bettor].WagerPayout != 600 {
		t.Errorf("expected bettor WagerPayout=600, got %d", res.UserSummaries[bettor].WagerPayout)
	}
	if res.TotalCreditOut != 903 {
		t.Errorf("expected TotalCreditOut=903, got %d", res.TotalCreditOut)
	}
}

func TestCalculateCancellation_FullRefunds(t *testing.T) {
	opt1 := uuid.New()
	opt2 := uuid.New()
	e1 := snowflake.ID(10)
	e2 := snowflake.ID(20)
	owner := snowflake.ID(100)
	bettor := snowflake.ID(200)

	res, err := CalculateCancellation(SettlementInput{
		Mode:      models.BetModeRace,
		OwnerID:   owner,
		PrizePool: 500,
		EntryFee:  100,
		Options: []models.BetSessionOption{
			{ID: opt1, Label: "E1", Position: 0, EntrantUserID: &e1},
			{ID: opt2, Label: "E2", Position: 1, EntrantUserID: &e2},
		},
		Wagers: []models.BetWager{
			{UserID: bettor, OptionID: opt1, Amount: 300},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !res.Cancelled {
		t.Fatal("expected Cancelled=true")
	}
	if res.UserSummaries[owner].TotalCredit() != 500 {
		t.Errorf("expected owner refund=500, got %d", res.UserSummaries[owner].TotalCredit())
	}
	if res.UserSummaries[e1].TotalCredit() != 100 || res.UserSummaries[e2].TotalCredit() != 100 {
		t.Errorf("expected entrant refunds=100 each")
	}
	if res.UserSummaries[bettor].TotalCredit() != 300 {
		t.Errorf("expected bettor refund=300, got %d", res.UserSummaries[bettor].TotalCredit())
	}
	if res.TotalCreditOut != 1000 {
		t.Errorf("expected TotalCreditOut=1000, got %d", res.TotalCreditOut)
	}
}

func TestCalculateSettlement_OverflowRejectedExplicitly(t *testing.T) {
	opt1 := uuid.New()
	opt2 := uuid.New()
	e1 := snowflake.ID(1)
	e2 := snowflake.ID(2)
	huge := int64(1) << 62

	// 2 entrants * 2^62 = 2^63 > MaxInt64 -> must return ErrPoolOverflow, never negative wraparound
	_, err := CalculateSettlement(SettlementInput{
		Mode:     models.BetModeRace,
		OwnerID:  snowflake.ID(99),
		EntryFee: huge,
		Options: []models.BetSessionOption{
			{ID: opt1, Label: "E1", Position: 0, EntrantUserID: &e1},
			{ID: opt2, Label: "E2", Position: 1, EntrantUserID: &e2},
		},
		WinnerOptionIDs: []uuid.UUID{opt1, opt2},
	})
	if !stderrors.Is(err, ErrPoolOverflow) {
		t.Fatalf("expected ErrPoolOverflow for entry fee pool overflow, got %v", err)
	}

	// Same user pays 2^62 entry fee + 2^62 wager -> cancellation TotalCredit overflows MaxInt64
	_, err = CalculateCancellation(SettlementInput{
		Mode:     models.BetModeRace,
		OwnerID:  snowflake.ID(99),
		EntryFee: huge,
		Options: []models.BetSessionOption{
			{ID: opt1, Label: "E1", Position: 0, EntrantUserID: &e1},
		},
		Wagers: []models.BetWager{
			{UserID: e1, OptionID: opt1, Amount: huge},
		},
	})
	if !stderrors.Is(err, ErrPoolOverflow) {
		t.Fatalf("expected ErrPoolOverflow for cancellation user credit overflow, got %v", err)
	}

	// TotalBetPool overflow
	_, err = CalculateSettlement(SettlementInput{
		Mode:    models.BetModePoll,
		OwnerID: snowflake.ID(99),
		Options: []models.BetSessionOption{{ID: opt1, Label: "A"}},
		Wagers: []models.BetWager{
			{UserID: e1, OptionID: opt1, Amount: math.MaxInt64 - 10},
			{UserID: e2, OptionID: opt1, Amount: 100},
		},
		WinnerOptionIDs: []uuid.UUID{opt1},
	})
	if !stderrors.Is(err, ErrPoolOverflow) {
		t.Fatalf("expected ErrPoolOverflow for TotalBetPool overflow, got %v", err)
	}
}

func TestCalculateSettlement_InvalidWinnerRejected(t *testing.T) {
	optA := uuid.New()
	_, err := CalculateSettlement(SettlementInput{
		Mode:            models.BetModePoll,
		OwnerID:         snowflake.ID(1),
		Options:         []models.BetSessionOption{{ID: optA, Label: "A"}},
		WinnerOptionIDs: []uuid.UUID{uuid.New()},
	})
	if err == nil {
		t.Fatal("expected error for unknown winner option ID")
	}
}
