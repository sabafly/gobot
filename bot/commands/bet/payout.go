package bet

import (
	"fmt"
	"math/big"
	"slices"
	"sort"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/database/models"
)

// SettlementInput captures all immutable inputs required to compute a settlement or cancellation.
type SettlementInput struct {
	Mode            models.BetMode
	OwnerID         snowflake.ID
	PrizePool       int64
	EntryFee        int64
	Options         []models.BetSessionOption
	Wagers          []models.BetWager
	WinnerOptionIDs []uuid.UUID
}

// UserSettlementSummary captures the financial outcome for a single user (for DB crediting and DM notification).
type UserSettlementSummary struct {
	UserID            snowflake.ID
	WagerOptionLabel  string
	WagerAmount       int64
	WagerPayout       int64
	IsWagerWinner     bool
	IsEntrant         bool
	EntryFeePaid      int64
	EntryPayout       int64
	IsEntryWinner     bool
	RefundedPrizePool int64
}

// TotalCredit returns the total currency amount to credit back to the user.
func (u *UserSettlementSummary) TotalCredit() int64 {
	return u.WagerPayout + u.EntryPayout + u.RefundedPrizePool
}

// SettlementResult is the deterministic output of CalculateSettlement or CalculateCancellation.
type SettlementResult struct {
	Cancelled      bool
	TotalBetPool   int64
	EntryFeePool   int64
	PrizePool      int64
	BurnedBetPool  int64
	TotalCreditOut int64
	WinnerLabels   []string
	UserSummaries  map[snowflake.ID]*UserSettlementSummary
	OrderedUserIDs []snowflake.ID
}

// CalculateSettlement computes deterministic payouts for a finished session according to docs/specs/bet.md §5.3.
//
// Rules:
//   - If at least one wager matches a winning option:
//     (totalBetPool + prizePool) is distributed proportionally across winning wagers using the Largest Remainder Method.
//   - If no wager matches any winning option (zero winners):
//     totalBetPool is burned (not refunded), and prizePool is refunded to OwnerID.
//   - For race mode with entryFee > 0:
//     entryFeePool (= entryFee * entrantCount) is split equally across winning entrants, with remainder distributed by UserID ascending.
func CalculateSettlement(in SettlementInput) (*SettlementResult, error) {
	if len(in.WinnerOptionIDs) == 0 {
		return nil, fmt.Errorf("winner option IDs must not be empty")
	}

	optionByID := make(map[uuid.UUID]models.BetSessionOption, len(in.Options))
	for _, opt := range in.Options {
		optionByID[opt.ID] = opt
	}

	// Deduplicate and validate winner IDs, preserving option order for display labels.
	winnerSet := make(map[uuid.UUID]struct{}, len(in.WinnerOptionIDs))
	for _, wid := range in.WinnerOptionIDs {
		if _, ok := optionByID[wid]; !ok {
			return nil, fmt.Errorf("winner option %s does not belong to session", wid)
		}
		winnerSet[wid] = struct{}{}
	}

	winnerLabels := make([]string, 0, len(winnerSet))
	winningEntrants := make([]snowflake.ID, 0)
	entrantCount := int64(0)

	summaries := make(map[snowflake.ID]*UserSettlementSummary)
	getSummary := func(uid snowflake.ID) *UserSettlementSummary {
		if s, ok := summaries[uid]; ok {
			return s
		}
		s := &UserSettlementSummary{UserID: uid}
		summaries[uid] = s
		return s
	}

	for _, opt := range in.Options {
		_, isWin := winnerSet[opt.ID]
		if isWin {
			winnerLabels = append(winnerLabels, opt.Label)
		}
		if opt.EntrantUserID != nil {
			entrantCount++
			uid := *opt.EntrantUserID
			s := getSummary(uid)
			s.IsEntrant = true
			s.EntryFeePaid = in.EntryFee
			if isWin {
				s.IsEntryWinner = true
				winningEntrants = append(winningEntrants, uid)
			}
		}
	}

	var totalBetPool int64
	var winnersBetTotal int64
	winningWagers := make([]models.BetWager, 0)

	for _, w := range in.Wagers {
		totalBetPool += w.Amount
		s := getSummary(w.UserID)
		s.WagerAmount = w.Amount
		if opt, ok := optionByID[w.OptionID]; ok {
			s.WagerOptionLabel = opt.Label
		}
		if _, isWin := winnerSet[w.OptionID]; isWin {
			s.IsWagerWinner = true
			winnersBetTotal += w.Amount
			winningWagers = append(winningWagers, w)
		}
	}

	res := &SettlementResult{
		Cancelled:     false,
		TotalBetPool:  totalBetPool,
		PrizePool:     in.PrizePool,
		WinnerLabels:  winnerLabels,
		UserSummaries: summaries,
	}

	// 1. Wager pool + prize pool distribution
	if winnersBetTotal > 0 {
		distributable := totalBetPool + in.PrizePool
		shares := distributeProportionalLargestRemainder(distributable, winningWagers)
		for uid, share := range shares {
			getSummary(uid).WagerPayout += share
		}
	} else {
		// Zero winning wagers: burn totalBetPool, refund prizePool to organizer.
		res.BurnedBetPool = totalBetPool
		if in.PrizePool > 0 {
			getSummary(in.OwnerID).RefundedPrizePool += in.PrizePool
		}
	}

	// 2. Race entry fee pool distribution
	if in.Mode == models.BetModeRace && in.EntryFee > 0 && entrantCount > 0 {
		res.EntryFeePool = in.EntryFee * entrantCount
		if len(winningEntrants) > 0 {
			slices.Sort(winningEntrants)
			base := res.EntryFeePool / int64(len(winningEntrants))
			rem := res.EntryFeePool % int64(len(winningEntrants))
			for i, uid := range winningEntrants {
				payout := base
				if int64(i) < rem {
					payout++
				}
				getSummary(uid).EntryPayout += payout
			}
		}
	}

	res.OrderedUserIDs = sortedUserIDs(summaries)
	for _, uid := range res.OrderedUserIDs {
		res.TotalCreditOut += summaries[uid].TotalCredit()
	}

	return res, nil
}

// CalculateCancellation computes full refunds for all wagers, entry fees, and organizer prize pool.
func CalculateCancellation(in SettlementInput) *SettlementResult {
	optionByID := make(map[uuid.UUID]models.BetSessionOption, len(in.Options))
	for _, opt := range in.Options {
		optionByID[opt.ID] = opt
	}

	summaries := make(map[snowflake.ID]*UserSettlementSummary)
	getSummary := func(uid snowflake.ID) *UserSettlementSummary {
		if s, ok := summaries[uid]; ok {
			return s
		}
		s := &UserSettlementSummary{UserID: uid}
		summaries[uid] = s
		return s
	}

	var totalBetPool int64
	for _, w := range in.Wagers {
		totalBetPool += w.Amount
		s := getSummary(w.UserID)
		s.WagerAmount = w.Amount
		s.WagerPayout += w.Amount
		if opt, ok := optionByID[w.OptionID]; ok {
			s.WagerOptionLabel = opt.Label
		}
	}

	var entryFeePool int64
	for _, opt := range in.Options {
		if opt.EntrantUserID != nil {
			uid := *opt.EntrantUserID
			s := getSummary(uid)
			s.IsEntrant = true
			if in.EntryFee > 0 {
				s.EntryFeePaid = in.EntryFee
				s.EntryPayout += in.EntryFee
				entryFeePool += in.EntryFee
			}
		}
	}

	if in.PrizePool > 0 {
		getSummary(in.OwnerID).RefundedPrizePool += in.PrizePool
	}

	res := &SettlementResult{
		Cancelled:     true,
		TotalBetPool:  totalBetPool,
		EntryFeePool:  entryFeePool,
		PrizePool:     in.PrizePool,
		UserSummaries: summaries,
	}
	res.OrderedUserIDs = sortedUserIDs(summaries)
	for _, uid := range res.OrderedUserIDs {
		res.TotalCreditOut += summaries[uid].TotalCredit()
	}
	return res
}

// distributeProportionalLargestRemainder distributes totalPool proportionally to wagers[i].Amount
// using exact big.Int arithmetic (preventing int64 overflow) and the Largest Remainder Method.
// Ties in remainder are broken deterministically by ascending UserID.
func distributeProportionalLargestRemainder(totalPool int64, wagers []models.BetWager) map[snowflake.ID]int64 {
	type item struct {
		userID    snowflake.ID
		floor     int64
		remainder *big.Int
	}

	totalBet := big.NewInt(0)
	for _, w := range wagers {
		totalBet.Add(totalBet, big.NewInt(w.Amount))
	}

	poolBig := big.NewInt(totalPool)
	items := make([]item, len(wagers))
	var sumFloor int64

	for i, w := range wagers {
		num := new(big.Int).Mul(big.NewInt(w.Amount), poolBig)
		q, r := new(big.Int).QuoRem(num, totalBet, new(big.Int))
		floorVal := q.Int64()
		sumFloor += floorVal
		items[i] = item{
			userID:    w.UserID,
			floor:     floorVal,
			remainder: r,
		}
	}

	leftover := totalPool - sumFloor
	sort.Slice(items, func(i, j int) bool {
		cmp := items[i].remainder.Cmp(items[j].remainder)
		if cmp != 0 {
			return cmp > 0 // Larger remainder first
		}
		return items[i].userID < items[j].userID // Deterministic tie-break
	})

	result := make(map[snowflake.ID]int64, len(items))
	for i, it := range items {
		share := it.floor
		if int64(i) < leftover {
			share++
		}
		result[it.userID] += share
	}
	return result
}

func sortedUserIDs(summaries map[snowflake.ID]*UserSettlementSummary) []snowflake.ID {
	ids := make([]snowflake.ID, 0, len(summaries))
	for uid := range summaries {
		ids = append(ids, uid)
	}
	slices.Sort(ids)
	return ids
}
