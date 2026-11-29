package bet

import (
	stderrors "errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/database/models"
)

// ErrPoolOverflow is returned when a pool total or individual credit would exceed math.MaxInt64.
var ErrPoolOverflow = stderrors.New("bet pool or payout exceeds int64 limit")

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

// TotalCreditChecked computes the sum of all credits for this user using big.Int and rejects int64 overflow.
func (u *UserSettlementSummary) TotalCreditChecked() (int64, error) {
	sum := new(big.Int).SetInt64(u.WagerPayout)
	sum.Add(sum, big.NewInt(u.EntryPayout))
	sum.Add(sum, big.NewInt(u.RefundedPrizePool))
	return bigToInt64(sum)
}

// TotalCredit returns the total currency amount to credit back to the user (validated during settlement/cancellation).
func (u *UserSettlementSummary) TotalCredit() int64 {
	v, err := u.TotalCreditChecked()
	if err != nil {
		return math.MaxInt64
	}
	return v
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
// All sums and multiplications use math/big and fail explicitly if any pool or credit overflows int64.
func CalculateSettlement(in SettlementInput) (*SettlementResult, error) {
	if len(in.WinnerOptionIDs) == 0 {
		return nil, fmt.Errorf("winner option IDs must not be empty")
	}

	optionByID := make(map[uuid.UUID]models.BetSessionOption, len(in.Options))
	for _, opt := range in.Options {
		optionByID[opt.ID] = opt
	}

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

	totalBetPoolBig := big.NewInt(0)
	winnersBetTotalBig := big.NewInt(0)
	winningWagers := make([]models.BetWager, 0)

	for _, w := range in.Wagers {
		totalBetPoolBig.Add(totalBetPoolBig, big.NewInt(w.Amount))
		s := getSummary(w.UserID)
		s.WagerAmount = w.Amount
		if opt, ok := optionByID[w.OptionID]; ok {
			s.WagerOptionLabel = opt.Label
		}
		if _, isWin := winnerSet[w.OptionID]; isWin {
			s.IsWagerWinner = true
			winnersBetTotalBig.Add(winnersBetTotalBig, big.NewInt(w.Amount))
			winningWagers = append(winningWagers, w)
		}
	}

	totalBetPool, err := bigToInt64(totalBetPoolBig)
	if err != nil {
		return nil, err
	}

	res := &SettlementResult{
		Cancelled:     false,
		TotalBetPool:  totalBetPool,
		PrizePool:     in.PrizePool,
		WinnerLabels:  winnerLabels,
		UserSummaries: summaries,
	}

	// 1. Wager pool + prize pool distribution
	if winnersBetTotalBig.Sign() > 0 {
		distributableBig := new(big.Int).Add(totalBetPoolBig, big.NewInt(in.PrizePool))
		shares, err := distributeProportionalLargestRemainderBig(distributableBig, winnersBetTotalBig, winningWagers)
		if err != nil {
			return nil, err
		}
		for uid, share := range shares {
			next, err := safeAddInt64(getSummary(uid).WagerPayout, share)
			if err != nil {
				return nil, err
			}
			getSummary(uid).WagerPayout = next
		}
	} else {
		res.BurnedBetPool = totalBetPool
		if in.PrizePool > 0 {
			next, err := safeAddInt64(getSummary(in.OwnerID).RefundedPrizePool, in.PrizePool)
			if err != nil {
				return nil, err
			}
			getSummary(in.OwnerID).RefundedPrizePool = next
		}
	}

	// 2. Race entry fee pool distribution using big.Int
	if in.Mode == models.BetModeRace && in.EntryFee > 0 && entrantCount > 0 {
		entryFeePoolBig := new(big.Int).Mul(big.NewInt(in.EntryFee), big.NewInt(entrantCount))
		entryFeePool, err := bigToInt64(entryFeePoolBig)
		if err != nil {
			return nil, err
		}
		res.EntryFeePool = entryFeePool

		if len(winningEntrants) > 0 {
			slices.Sort(winningEntrants)
			countBig := big.NewInt(int64(len(winningEntrants)))
			baseBig, remBig := new(big.Int).QuoRem(entryFeePoolBig, countBig, new(big.Int))
			rem := remBig.Int64()
			for i, uid := range winningEntrants {
				payoutBig := new(big.Int).Set(baseBig)
				if int64(i) < rem {
					payoutBig.Add(payoutBig, big.NewInt(1))
				}
				payout, err := bigToInt64(payoutBig)
				if err != nil {
					return nil, err
				}
				next, err := safeAddInt64(getSummary(uid).EntryPayout, payout)
				if err != nil {
					return nil, err
				}
				getSummary(uid).EntryPayout = next
			}
		}
	}

	res.OrderedUserIDs = sortedUserIDs(summaries)
	totalCreditBig := big.NewInt(0)
	for _, uid := range res.OrderedUserIDs {
		credit, err := summaries[uid].TotalCreditChecked()
		if err != nil {
			return nil, err
		}
		totalCreditBig.Add(totalCreditBig, big.NewInt(credit))
	}
	res.TotalCreditOut, err = bigToInt64(totalCreditBig)
	if err != nil {
		return nil, err
	}

	return res, nil
}

// CalculateCancellation computes full refunds for all wagers, entry fees, and organizer prize pool,
// rejecting any int64 overflow rather than silently wrapping.
func CalculateCancellation(in SettlementInput) (*SettlementResult, error) {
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

	totalBetPoolBig := big.NewInt(0)
	for _, w := range in.Wagers {
		totalBetPoolBig.Add(totalBetPoolBig, big.NewInt(w.Amount))
		s := getSummary(w.UserID)
		s.WagerAmount = w.Amount
		next, err := safeAddInt64(s.WagerPayout, w.Amount)
		if err != nil {
			return nil, err
		}
		s.WagerPayout = next
		if opt, ok := optionByID[w.OptionID]; ok {
			s.WagerOptionLabel = opt.Label
		}
	}

	entryFeePoolBig := big.NewInt(0)
	for _, opt := range in.Options {
		if opt.EntrantUserID != nil {
			uid := *opt.EntrantUserID
			s := getSummary(uid)
			s.IsEntrant = true
			if in.EntryFee > 0 {
				s.EntryFeePaid = in.EntryFee
				next, err := safeAddInt64(s.EntryPayout, in.EntryFee)
				if err != nil {
					return nil, err
				}
				s.EntryPayout = next
				entryFeePoolBig.Add(entryFeePoolBig, big.NewInt(in.EntryFee))
			}
		}
	}

	if in.PrizePool > 0 {
		next, err := safeAddInt64(getSummary(in.OwnerID).RefundedPrizePool, in.PrizePool)
		if err != nil {
			return nil, err
		}
		getSummary(in.OwnerID).RefundedPrizePool = next
	}

	totalBetPool, err := bigToInt64(totalBetPoolBig)
	if err != nil {
		return nil, err
	}
	entryFeePool, err := bigToInt64(entryFeePoolBig)
	if err != nil {
		return nil, err
	}

	res := &SettlementResult{
		Cancelled:     true,
		TotalBetPool:  totalBetPool,
		EntryFeePool:  entryFeePool,
		PrizePool:     in.PrizePool,
		UserSummaries: summaries,
	}
	res.OrderedUserIDs = sortedUserIDs(summaries)
	totalCreditBig := big.NewInt(0)
	for _, uid := range res.OrderedUserIDs {
		credit, err := summaries[uid].TotalCreditChecked()
		if err != nil {
			return nil, err
		}
		totalCreditBig.Add(totalCreditBig, big.NewInt(credit))
	}
	res.TotalCreditOut, err = bigToInt64(totalCreditBig)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// distributeProportionalLargestRemainderBig distributes totalPool proportionally to wagers[i].Amount
// using exact big.Int arithmetic and the Largest Remainder Method.
// Ties in remainder are broken deterministically by ascending UserID.
func distributeProportionalLargestRemainderBig(totalPool, totalBet *big.Int, wagers []models.BetWager) (map[snowflake.ID]int64, error) {
	type item struct {
		userID    snowflake.ID
		floor     *big.Int
		remainder *big.Int
	}

	items := make([]item, len(wagers))
	sumFloor := big.NewInt(0)

	for i, w := range wagers {
		num := new(big.Int).Mul(big.NewInt(w.Amount), totalPool)
		q, r := new(big.Int).QuoRem(num, totalBet, new(big.Int))
		sumFloor.Add(sumFloor, q)
		items[i] = item{
			userID:    w.UserID,
			floor:     q,
			remainder: r,
		}
	}

	leftoverBig := new(big.Int).Sub(totalPool, sumFloor)
	leftover, err := bigToInt64(leftoverBig)
	if err != nil {
		return nil, err
	}

	sort.Slice(items, func(i, j int) bool {
		cmp := items[i].remainder.Cmp(items[j].remainder)
		if cmp != 0 {
			return cmp > 0 // Larger remainder first
		}
		return items[i].userID < items[j].userID // Deterministic tie-break
	})

	result := make(map[snowflake.ID]int64, len(items))
	for i, it := range items {
		shareBig := new(big.Int).Set(it.floor)
		if int64(i) < leftover {
			shareBig.Add(shareBig, big.NewInt(1))
		}
		share, err := bigToInt64(shareBig)
		if err != nil {
			return nil, err
		}
		next, err := safeAddInt64(result[it.userID], share)
		if err != nil {
			return nil, err
		}
		result[it.userID] = next
	}
	return result, nil
}

func bigToInt64(v *big.Int) (int64, error) {
	if v.Sign() < 0 || !v.IsInt64() {
		return 0, ErrPoolOverflow
	}
	return v.Int64(), nil
}

func safeAddInt64(a, b int64) (int64, error) {
	if b > 0 && a > math.MaxInt64-b {
		return 0, ErrPoolOverflow
	}
	if b < 0 && a < math.MinInt64-b {
		return 0, ErrPoolOverflow
	}
	return a + b, nil
}

func sortedUserIDs(summaries map[snowflake.ID]*UserSettlementSummary) []snowflake.ID {
	ids := make([]snowflake.ID, 0, len(summaries))
	for uid := range summaries {
		ids = append(ids, uid)
	}
	slices.Sort(ids)
	return ids
}
