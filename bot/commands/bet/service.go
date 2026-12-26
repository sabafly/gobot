package bet

import (
	stderrors "errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	currencyCmd "github.com/sabafly/gobot/bot/commands/currency"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
)

// Domain sentinel errors for clean mapping to localized user messages.
var (
	ErrSessionNotFound     = stderrors.New("bet session not found")
	ErrOptionNotFound      = stderrors.New("bet option not found")
	ErrInvalidTitle        = stderrors.New("invalid bet title")
	ErrInvalidOptionCount  = stderrors.New("invalid option count")
	ErrOptionTooLong       = stderrors.New("option label too long")
	ErrDuplicateOption     = stderrors.New("duplicate option label")
	ErrInvalidAmount       = stderrors.New("invalid amount")
	ErrInvalidPrizePool    = stderrors.New("invalid prize pool")
	ErrInvalidEntryFee     = stderrors.New("invalid entry fee")
	ErrInvalidDeadline     = stderrors.New("invalid deadline")
	ErrDeadlineOrder       = stderrors.New("vote deadline must be after entry deadline")
	ErrInvalidTransition   = stderrors.New("invalid status transition")
	ErrEntryClosed         = stderrors.New("entry phase is closed")
	ErrAlreadyEntered      = stderrors.New("user already entered")
	ErrMaxEntrantsReached  = stderrors.New("maximum entrants reached")
	ErrMinEntrantsRequired = stderrors.New("at least 2 entrants required")
	ErrVotingClosed        = stderrors.New("voting phase is closed")
	ErrNoChange            = stderrors.New("no change in wager")
	ErrCannotDecreaseWager = stderrors.New("cannot decrease wager amount")
	ErrCannotChangeOption  = stderrors.New("changing wager option is not allowed")
	ErrNoWinnersSelected   = stderrors.New("at least one winner must be selected")
	ErrInvalidWinner       = stderrors.New("invalid winner option")
	ErrSessionTerminal     = stderrors.New("session is already finished or cancelled")
)

// InsufficientBalanceError carries required and available balance details for user-friendly messages.
type InsufficientBalanceError struct {
	Required  int64
	Available int64
}

func (e *InsufficientBalanceError) Error() string {
	return fmt.Sprintf("insufficient balance: required %d, available %d", e.Required, e.Available)
}

// OptionSummary aggregates option metadata with wager statistics (eliminating N+1 queries).
type OptionSummary struct {
	Option      models.BetSessionOption
	WagerCount  int64
	TotalAmount int64
}

// SessionView is a read-optimized snapshot of a session and its options/wager aggregates.
type SessionView struct {
	Session      models.BetSession
	Options      []OptionSummary
	TotalWagers  int64
	TotalBetPool int64
	EntrantCount int64
	EntryFeePool int64
}

// Service encapsulates all database transactions and domain rules for the bet feature.
type Service struct {
	db *gorm.DB
}

// NewService constructs a Service backed by a clean GORM session (NewDB: true),
// preventing Statement/Table/Preload state leakage when called with c.GormDB().
func NewService(db *gorm.DB) *Service {
	if db != nil {
		sess := &gorm.Session{NewDB: true}
		if db.Statement != nil {
			sess.Context = db.Statement.Context
		}
		db = db.Session(sess)
	}
	return &Service{db: db}
}

// CreatePollInput holds validated parameters for creating a poll session.
type CreatePollInput struct {
	GuildID         snowflake.ID
	ChannelID       snowflake.ID
	OwnerID         snowflake.ID
	Title           string
	Options         []string
	AllowVoteChange bool
	PrizePool       int64
	VoteDeadline    *time.Time
	Locale          string
}

// CreatePoll creates a new poll session in voting status, atomically deducting PrizePool if > 0,
// and builds the returned SessionView inside the same transaction.
func (s *Service) CreatePoll(in CreatePollInput) (*SessionView, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" || utf8.RuneCountInString(title) > models.MaxBetTitleLength {
		return nil, ErrInvalidTitle
	}
	if in.PrizePool < 0 {
		return nil, ErrInvalidPrizePool
	}
	cleanOpts, err := validateAndNormalizeOptions(in.Options)
	if err != nil {
		return nil, err
	}

	session := &models.BetSession{
		ID:              uuid.New(),
		GuildID:         in.GuildID,
		ChannelID:       in.ChannelID,
		OwnerID:         in.OwnerID,
		Title:           title,
		Mode:            models.BetModePoll,
		Status:          models.BetStatusVoting,
		AllowVoteChange: in.AllowVoteChange,
		PrizePool:       in.PrizePool,
		VoteDeadline:    in.VoteDeadline,
		Locale:          defaultLocale(in.Locale),
	}

	var view *SessionView
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if in.PrizePool > 0 {
			if err := deductCurrencyTx(tx, in.OwnerID, in.GuildID, in.PrizePool); err != nil {
				return err
			}
		}
		if err := tx.Create(session).Error; err != nil {
			return err
		}
		for i, label := range cleanOpts {
			opt := &models.BetSessionOption{
				ID:        uuid.New(),
				SessionID: session.ID,
				Position:  i,
				Label:     label,
			}
			if err := tx.Create(opt).Error; err != nil {
				return err
			}
		}
		var err error
		view, err = getSessionViewTx(tx, session.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return view, nil
}

// CreateRaceInput holds parameters for creating a race session.
type CreateRaceInput struct {
	GuildID         snowflake.ID
	ChannelID       snowflake.ID
	OwnerID         snowflake.ID
	Title           string
	AllowVoteChange bool
	EntryFee        int64
	PrizePool       int64
	EntryDeadline   *time.Time
	VoteDeadline    *time.Time
	Locale          string
}

// CreateRace creates a new race session in entry status, atomically deducting PrizePool if > 0,
// and builds the returned SessionView inside the same transaction.
func (s *Service) CreateRace(in CreateRaceInput) (*SessionView, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" || utf8.RuneCountInString(title) > models.MaxBetTitleLength {
		return nil, ErrInvalidTitle
	}
	if in.EntryFee < 0 {
		return nil, ErrInvalidEntryFee
	}
	if in.PrizePool < 0 {
		return nil, ErrInvalidPrizePool
	}
	if in.EntryDeadline != nil && in.VoteDeadline != nil && !in.VoteDeadline.After(*in.EntryDeadline) {
		return nil, ErrDeadlineOrder
	}

	session := &models.BetSession{
		ID:              uuid.New(),
		GuildID:         in.GuildID,
		ChannelID:       in.ChannelID,
		OwnerID:         in.OwnerID,
		Title:           title,
		Mode:            models.BetModeRace,
		Status:          models.BetStatusEntry,
		AllowVoteChange: in.AllowVoteChange,
		EntryFee:        in.EntryFee,
		PrizePool:       in.PrizePool,
		EntryDeadline:   in.EntryDeadline,
		VoteDeadline:    in.VoteDeadline,
		Locale:          defaultLocale(in.Locale),
	}

	var view *SessionView
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if in.PrizePool > 0 {
			if err := deductCurrencyTx(tx, in.OwnerID, in.GuildID, in.PrizePool); err != nil {
				return err
			}
		}
		if err := tx.Create(session).Error; err != nil {
			return err
		}
		var err error
		view, err = getSessionViewTx(tx, session.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return view, nil
}

// SetMessageID records the Discord message ID for a newly posted session panel.
func (s *Service) SetMessageID(sessionID uuid.UUID, messageID snowflake.ID) error {
	return s.db.Model(&models.BetSession{}).
		Where("id = ?", sessionID).
		Updates(map[string]any{
			"message_id":       messageID,
			"panel_needs_sync": false,
		}).Error
}

// MarkPanelSynced clears PanelNeedsSync once the Discord panel message has been updated.
func (s *Service) MarkPanelSynced(sessionID uuid.UUID) error {
	return s.db.Model(&models.BetSession{}).
		Where("id = ?", sessionID).
		Update("panel_needs_sync", false).Error
}

// FindSessionsNeedingPanelSync returns IDs of sessions whose panel update needs retrying.
func (s *Service) FindSessionsNeedingPanelSync() ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.db.Model(&models.BetSession{}).
		Where("panel_needs_sync = ? AND message_id != 0", true).
		Pluck("id", &ids).Error
	return ids, err
}

// EnterRace registers a user as a competitor in an open race session.
func (s *Service) EnterRace(sessionID uuid.UUID, userID snowflake.ID, displayName string) (*SessionView, error) {
	label := strings.TrimSpace(displayName)
	if label == "" {
		label = fmt.Sprintf("User %d", userID)
	}
	label = truncateRunes(label, models.MaxBetOptionLabelLength)
	now := time.Now()

	var view *SessionView
	err := s.db.Transaction(func(tx *gorm.DB) error {
		session, err := lockSessionTx(tx, sessionID)
		if err != nil {
			return err
		}
		if session.Mode != models.BetModeRace || session.Status != models.BetStatusEntry {
			return ErrEntryClosed
		}
		if session.EntryDeadline != nil && !now.Before(*session.EntryDeadline) {
			return ErrEntryClosed
		}

		// Check duplicate entry
		var existingCount int64
		if err := tx.Model(&models.BetSessionOption{}).
			Where("session_id = ? AND entrant_user_id = ?", sessionID, userID).
			Count(&existingCount).Error; err != nil {
			return err
		}
		if existingCount > 0 {
			return ErrAlreadyEntered
		}

		// Check max entrants limit
		var totalOptions int64
		if err := tx.Model(&models.BetSessionOption{}).
			Where("session_id = ?", sessionID).
			Count(&totalOptions).Error; err != nil {
			return err
		}
		if totalOptions >= models.MaxBetOptions {
			return ErrMaxEntrantsReached
		}

		// Verify total pool will not overflow int64 before deducting entry fee
		if session.EntryFee > 0 {
			if err := checkSessionPoolCapTx(tx, session, 0, totalOptions+1); err != nil {
				return err
			}
			if err := deductCurrencyTx(tx, userID, session.GuildID, session.EntryFee); err != nil {
				return err
			}
		}

		var maxPos int
		if err := tx.Model(&models.BetSessionOption{}).
			Where("session_id = ?", sessionID).
			Select("COALESCE(MAX(position), -1)").
			Scan(&maxPos).Error; err != nil {
			return err
		}

		uid := userID
		opt := &models.BetSessionOption{
			ID:            uuid.New(),
			SessionID:     sessionID,
			Position:      maxPos + 1,
			Label:         label,
			EntrantUserID: &uid,
		}
		if err := tx.Create(opt).Error; err != nil {
			return err
		}

		if err := tx.Model(&models.BetSession{}).
			Where("id = ?", sessionID).
			Update("panel_needs_sync", true).Error; err != nil {
			return err
		}

		view, err = getSessionViewTx(tx, sessionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return view, nil
}

// StartVoting transitions a race session from entry -> voting if at least 2 entrants joined.
func (s *Service) StartVoting(sessionID uuid.UUID) (*SessionView, error) {
	var view *SessionView
	err := s.db.Transaction(func(tx *gorm.DB) error {
		session, err := lockSessionTx(tx, sessionID)
		if err != nil {
			return err
		}
		if session.Mode != models.BetModeRace || session.Status != models.BetStatusEntry {
			return ErrInvalidTransition
		}

		var count int64
		if err := tx.Model(&models.BetSessionOption{}).
			Where("session_id = ?", sessionID).
			Count(&count).Error; err != nil {
			return err
		}
		if count < models.MinBetOptions {
			return ErrMinEntrantsRequired
		}

		res := tx.Model(&models.BetSession{}).
			Where("id = ? AND status = ?", sessionID, models.BetStatusEntry).
			Updates(map[string]any{
				"status":           models.BetStatusVoting,
				"panel_needs_sync": true,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrInvalidTransition
		}
		view, err = getSessionViewTx(tx, sessionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return view, nil
}

// PlaceWagerResult reports whether a wager was newly created or updated.
type PlaceWagerResult struct {
	View    *SessionView
	Updated bool
	Amount  int64
}

// PlaceWager places a new wager or updates an existing wager during the voting phase.
func (s *Service) PlaceWager(sessionID uuid.UUID, userID snowflake.ID, optionID uuid.UUID, amount int64) (*PlaceWagerResult, error) {
	if amount <= 0 {
		return nil, ErrInvalidAmount
	}
	now := time.Now()

	var view *SessionView
	updated := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		session, err := lockSessionTx(tx, sessionID)
		if err != nil {
			return err
		}
		if session.Status != models.BetStatusVoting {
			return ErrVotingClosed
		}
		if session.VoteDeadline != nil && !now.Before(*session.VoteDeadline) {
			return ErrVotingClosed
		}

		// Ensure target option belongs to this session.
		var optCount int64
		if err := tx.Model(&models.BetSessionOption{}).
			Where("id = ? AND session_id = ?", optionID, sessionID).
			Count(&optCount).Error; err != nil {
			return err
		}
		if optCount == 0 {
			return ErrOptionNotFound
		}

		var entrantCount int64
		if session.Mode == models.BetModeRace && session.EntryFee > 0 {
			if err := tx.Model(&models.BetSessionOption{}).
				Where("session_id = ? AND entrant_user_id IS NOT NULL", sessionID).
				Count(&entrantCount).Error; err != nil {
				return err
			}
		}

		var existing models.BetWager
		res := tx.Where("session_id = ? AND user_id = ?", sessionID, userID).First(&existing)
		if res.Error != nil && !stderrors.Is(res.Error, gorm.ErrRecordNotFound) {
			return res.Error
		}

		if res.Error == nil {
			if existing.Amount == amount && existing.OptionID == optionID {
				return ErrNoChange
			}
			if amount < existing.Amount {
				return ErrCannotDecreaseWager
			}
			if existing.OptionID != optionID && !session.AllowVoteChange {
				return ErrCannotChangeOption
			}

			diff := amount - existing.Amount
			if diff > 0 {
				if err := checkSessionPoolCapTx(tx, session, diff, entrantCount); err != nil {
					return err
				}
				if err := deductCurrencyTx(tx, userID, session.GuildID, diff); err != nil {
					return err
				}
			}

			existing.Amount = amount
			existing.OptionID = optionID
			if err := tx.Save(&existing).Error; err != nil {
				return err
			}
			updated = true
		} else {
			if err := checkSessionPoolCapTx(tx, session, amount, entrantCount); err != nil {
				return err
			}
			if err := deductCurrencyTx(tx, userID, session.GuildID, amount); err != nil {
				return err
			}

			wager := &models.BetWager{
				ID:        uuid.New(),
				SessionID: sessionID,
				UserID:    userID,
				OptionID:  optionID,
				Amount:    amount,
			}
			if err := tx.Create(wager).Error; err != nil {
				return err
			}
		}

		if err := tx.Model(&models.BetSession{}).
			Where("id = ?", sessionID).
			Update("panel_needs_sync", true).Error; err != nil {
			return err
		}

		view, err = getSessionViewTx(tx, sessionID)
		return err
	})
	if err != nil {
		return nil, err
	}

	return &PlaceWagerResult{
		View:    view,
		Updated: updated,
		Amount:  amount,
	}, nil
}

// CloseVoting transitions a session from voting -> closed.
func (s *Service) CloseVoting(sessionID uuid.UUID) (*SessionView, error) {
	var view *SessionView
	err := s.db.Transaction(func(tx *gorm.DB) error {
		session, err := lockSessionTx(tx, sessionID)
		if err != nil {
			return err
		}
		if session.Status != models.BetStatusVoting {
			return ErrInvalidTransition
		}
		res := tx.Model(&models.BetSession{}).
			Where("id = ? AND status = ?", sessionID, models.BetStatusVoting).
			Updates(map[string]any{
				"status":           models.BetStatusClosed,
				"panel_needs_sync": true,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrInvalidTransition
		}
		view, err = getSessionViewTx(tx, sessionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return view, nil
}

// SettleSession transitions a closed session to finished, marks winners, credits all payouts atomically,
// and builds the final SessionView inside the same transaction so post-commit failures cannot lose notifications.
func (s *Service) SettleSession(sessionID uuid.UUID, winnerOptionIDs []uuid.UUID) (*SessionView, *SettlementResult, error) {
	if len(winnerOptionIDs) == 0 {
		return nil, nil, ErrNoWinnersSelected
	}

	var view *SessionView
	var settlement *SettlementResult
	err := s.db.Transaction(func(tx *gorm.DB) error {
		session, err := lockSessionTx(tx, sessionID)
		if err != nil {
			return err
		}
		if session.Status != models.BetStatusClosed {
			return ErrInvalidTransition
		}

		var options []models.BetSessionOption
		if err := tx.Where("session_id = ?", sessionID).Order("position ASC").Find(&options).Error; err != nil {
			return err
		}
		var wagers []models.BetWager
		if err := tx.Where("session_id = ?", sessionID).Find(&wagers).Error; err != nil {
			return err
		}

		calc, err := CalculateSettlement(SettlementInput{
			Mode:            session.Mode,
			OwnerID:         session.OwnerID,
			PrizePool:       session.PrizePool,
			EntryFee:        session.EntryFee,
			Options:         options,
			Wagers:          wagers,
			WinnerOptionIDs: winnerOptionIDs,
		})
		if err != nil {
			if stderrors.Is(err, ErrPoolOverflow) {
				return ErrPoolOverflow
			}
			return ErrInvalidWinner
		}

		now := time.Now()
		res := tx.Model(&models.BetSession{}).
			Where("id = ? AND status = ?", sessionID, models.BetStatusClosed).
			Updates(map[string]any{
				"status":           models.BetStatusFinished,
				"settled_at":       &now,
				"panel_needs_sync": true,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrInvalidTransition
		}

		if err := tx.Model(&models.BetSessionOption{}).
			Where("session_id = ? AND id IN ?", sessionID, winnerOptionIDs).
			Update("is_winner", true).Error; err != nil {
			return err
		}

		if err := creditSettlementTx(tx, session.GuildID, calc); err != nil {
			return err
		}

		view, err = getSessionViewTx(tx, sessionID)
		if err != nil {
			return err
		}
		settlement = calc
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return view, settlement, nil
}

// CancelSession transitions any non-terminal session (entry/voting/closed) to cancelled, refunds all funds atomically,
// and builds the final SessionView inside the same transaction.
func (s *Service) CancelSession(sessionID uuid.UUID) (*SessionView, *SettlementResult, error) {
	var view *SessionView
	var settlement *SettlementResult
	err := s.db.Transaction(func(tx *gorm.DB) error {
		session, err := lockSessionTx(tx, sessionID)
		if err != nil {
			return err
		}
		if session.IsTerminal() {
			return ErrSessionTerminal
		}

		var options []models.BetSessionOption
		if err := tx.Where("session_id = ?", sessionID).Order("position ASC").Find(&options).Error; err != nil {
			return err
		}
		var wagers []models.BetWager
		if err := tx.Where("session_id = ?", sessionID).Find(&wagers).Error; err != nil {
			return err
		}

		calc, err := CalculateCancellation(SettlementInput{
			Mode:      session.Mode,
			OwnerID:   session.OwnerID,
			PrizePool: session.PrizePool,
			EntryFee:  session.EntryFee,
			Options:   options,
			Wagers:    wagers,
		})
		if err != nil {
			return err
		}

		now := time.Now()
		res := tx.Model(&models.BetSession{}).
			Where("id = ? AND status = ?", sessionID, session.Status).
			Updates(map[string]any{
				"status":           models.BetStatusCancelled,
				"settled_at":       &now,
				"panel_needs_sync": true,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrSessionTerminal
		}

		if err := creditSettlementTx(tx, session.GuildID, calc); err != nil {
			return err
		}

		view, err = getSessionViewTx(tx, sessionID)
		if err != nil {
			return err
		}
		settlement = calc
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return view, settlement, nil
}

// ProcessExpiredEntry handles a single race session whose entry_deadline has passed.
// Moves to voting if >= 2 entrants; otherwise cancels and refunds. View is built inside the transaction.
func (s *Service) ProcessExpiredEntry(sessionID uuid.UUID, now time.Time) (*SessionView, *SettlementResult, bool, error) {
	var view *SessionView
	var settlement *SettlementResult
	var transitioned bool

	err := s.db.Transaction(func(tx *gorm.DB) error {
		session, err := lockSessionTx(tx, sessionID)
		if err != nil {
			return err
		}
		if session.Mode != models.BetModeRace || session.Status != models.BetStatusEntry {
			return nil
		}
		if session.EntryDeadline == nil || session.EntryDeadline.After(now) {
			return nil
		}

		var options []models.BetSessionOption
		if err := tx.Where("session_id = ?", sessionID).Order("position ASC").Find(&options).Error; err != nil {
			return err
		}

		if len(options) >= models.MinBetOptions {
			res := tx.Model(&models.BetSession{}).
				Where("id = ? AND status = ?", sessionID, models.BetStatusEntry).
				Updates(map[string]any{
					"status":           models.BetStatusVoting,
					"panel_needs_sync": true,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return nil
			}
			view, err = getSessionViewTx(tx, sessionID)
			if err != nil {
				return err
			}
			transitioned = true
			return nil
		}

		calc, err := CalculateCancellation(SettlementInput{
			Mode:      session.Mode,
			OwnerID:   session.OwnerID,
			PrizePool: session.PrizePool,
			EntryFee:  session.EntryFee,
			Options:   options,
		})
		if err != nil {
			return err
		}

		settledAt := now
		res := tx.Model(&models.BetSession{}).
			Where("id = ? AND status = ?", sessionID, models.BetStatusEntry).
			Updates(map[string]any{
				"status":           models.BetStatusCancelled,
				"settled_at":       &settledAt,
				"panel_needs_sync": true,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}

		if err := creditSettlementTx(tx, session.GuildID, calc); err != nil {
			return err
		}

		view, err = getSessionViewTx(tx, sessionID)
		if err != nil {
			return err
		}
		settlement = calc
		transitioned = true
		return nil
	})
	if err != nil {
		return nil, nil, false, err
	}
	if !transitioned {
		return nil, nil, false, nil
	}
	return view, settlement, true, nil
}

// creditSettlementTx validates all settlement credits via TotalCreditChecked and applies positive credits in bulk.
func creditSettlementTx(tx *gorm.DB, guildID snowflake.ID, calc *SettlementResult) error {
	credits := make([]currencyCmd.CurrencyCredit, 0, len(calc.OrderedUserIDs))
	for _, uid := range calc.OrderedUserIDs {
		credit, err := calc.UserSummaries[uid].TotalCreditChecked()
		if err != nil {
			return err
		}
		if credit > 0 {
			credits = append(credits, currencyCmd.CurrencyCredit{
				UserID: uid,
				Amount: credit,
			})
		}
	}
	if len(credits) == 0 {
		return nil
	}
	return currencyCmd.AddCurrencyBatchTx(tx, guildID, credits)
}

// ProcessExpiredVoting handles a single session whose vote_deadline has passed (voting -> closed).
// View is built inside the transaction so post-commit failures cannot lose panel sync.
func (s *Service) ProcessExpiredVoting(sessionID uuid.UUID, now time.Time) (*SessionView, bool, error) {
	var view *SessionView
	var transitioned bool
	err := s.db.Transaction(func(tx *gorm.DB) error {
		session, err := lockSessionTx(tx, sessionID)
		if err != nil {
			return err
		}
		if session.Status != models.BetStatusVoting {
			return nil
		}
		if session.VoteDeadline == nil || session.VoteDeadline.After(now) {
			return nil
		}
		res := tx.Model(&models.BetSession{}).
			Where("id = ? AND status = ?", sessionID, models.BetStatusVoting).
			Updates(map[string]any{
				"status":           models.BetStatusClosed,
				"panel_needs_sync": true,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		view, err = getSessionViewTx(tx, sessionID)
		if err != nil {
			return err
		}
		transitioned = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if !transitioned {
		return nil, false, nil
	}
	return view, true, nil
}

// FindExpiredEntrySessionIDs returns IDs of race sessions whose entry deadline has elapsed.
func (s *Service) FindExpiredEntrySessionIDs(now time.Time) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.db.Model(&models.BetSession{}).
		Where("mode = ? AND status = ? AND entry_deadline IS NOT NULL AND entry_deadline <= ?",
			models.BetModeRace, models.BetStatusEntry, now).
		Pluck("id", &ids).Error
	return ids, err
}

// FindExpiredVotingSessionIDs returns IDs of sessions whose vote deadline has elapsed.
func (s *Service) FindExpiredVotingSessionIDs(now time.Time) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.db.Model(&models.BetSession{}).
		Where("status = ? AND vote_deadline IS NOT NULL AND vote_deadline <= ?",
			models.BetStatusVoting, now).
		Pluck("id", &ids).Error
	return ids, err
}

// GetSession returns a single BetSession by ID.
func (s *Service) GetSession(sessionID uuid.UUID) (*models.BetSession, error) {
	var session models.BetSession
	if err := s.db.First(&session, "id = ?", sessionID).Error; err != nil {
		if stderrors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrSessionNotFound
		}
		return nil, err
	}
	return &session, nil
}

// GetUserWager returns the user's current wager and option label in a session, or nil if none.
func (s *Service) GetUserWager(sessionID uuid.UUID, userID snowflake.ID) (*models.BetWager, error) {
	var wager models.BetWager
	err := s.db.Preload("Option").
		Where("session_id = ? AND user_id = ?", sessionID, userID).
		First(&wager).Error
	if err != nil {
		if stderrors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &wager, nil
}

// ListActiveSessions lists all non-terminal sessions in a guild ordered by newest first.
func (s *Service) ListActiveSessions(guildID snowflake.ID, limit int) ([]models.BetSession, error) {
	if limit <= 0 {
		limit = 25
	}
	var sessions []models.BetSession
	err := s.db.Where("guild_id = ? AND status IN ?", guildID, []models.BetStatus{
		models.BetStatusEntry,
		models.BetStatusVoting,
		models.BetStatusClosed,
	}).Order("created_at DESC").Limit(limit).Find(&sessions).Error
	return sessions, err
}

// ListRecentSessions lists recent sessions (active and completed) in a guild for /bet info autocomplete.
func (s *Service) ListRecentSessions(guildID snowflake.ID, limit int) ([]models.BetSession, error) {
	if limit <= 0 {
		limit = 25
	}
	var sessions []models.BetSession
	err := s.db.Where("guild_id = ?", guildID).
		Order("created_at DESC").
		Limit(limit).
		Find(&sessions).Error
	return sessions, err
}

// GetSessionView loads a consistent snapshot of a session, its ordered options, and aggregated wager stats
// inside a single transaction (3 constant queries, no N+1, no cross-state skew).
func (s *Service) GetSessionView(sessionID uuid.UUID) (*SessionView, error) {
	var view *SessionView
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		view, err = getSessionViewTx(tx, sessionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return view, nil
}

func getSessionViewTx(tx *gorm.DB, sessionID uuid.UUID) (*SessionView, error) {
	var session models.BetSession
	if err := tx.First(&session, "id = ?", sessionID).Error; err != nil {
		if stderrors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrSessionNotFound
		}
		return nil, err
	}

	var options []models.BetSessionOption
	if err := tx.Where("session_id = ?", sessionID).Order("position ASC").Find(&options).Error; err != nil {
		return nil, err
	}

	type wagerAgg struct {
		OptionID    uuid.UUID
		WagerCount  int64
		TotalAmount int64
	}
	var aggs []wagerAgg
	if err := tx.Model(&models.BetWager{}).
		Select("option_id, COUNT(*) as wager_count, COALESCE(SUM(amount), 0) as total_amount").
		Where("session_id = ?", sessionID).
		Group("option_id").
		Scan(&aggs).Error; err != nil {
		return nil, err
	}

	aggMap := make(map[uuid.UUID]wagerAgg, len(aggs))
	for _, a := range aggs {
		aggMap[a.OptionID] = a
	}

	view := &SessionView{
		Session: session,
		Options: make([]OptionSummary, len(options)),
	}
	totalBetPoolBig := big.NewInt(0)
	for i, opt := range options {
		a := aggMap[opt.ID]
		view.Options[i] = OptionSummary{
			Option:      opt,
			WagerCount:  a.WagerCount,
			TotalAmount: a.TotalAmount,
		}
		view.TotalWagers += a.WagerCount
		totalBetPoolBig.Add(totalBetPoolBig, big.NewInt(a.TotalAmount))
		if opt.EntrantUserID != nil {
			view.EntrantCount++
		}
	}
	var err error
	view.TotalBetPool, err = bigToInt64(totalBetPoolBig)
	if err != nil {
		return nil, err
	}
	if session.Mode == models.BetModeRace && session.EntryFee > 0 {
		entryPoolBig := new(big.Int).Mul(big.NewInt(session.EntryFee), big.NewInt(view.EntrantCount))
		view.EntryFeePool, err = bigToInt64(entryPoolBig)
		if err != nil {
			return nil, err
		}
	}
	return view, nil
}

// checkSessionPoolCapTx ensures that adding additionalWager / entrants will keep the combined
// bet pool + prize pool + entry fee pool strictly within int64 bounds before any deduction occurs.
func checkSessionPoolCapTx(tx *gorm.DB, session *models.BetSession, additionalWager int64, nextEntrantCount int64) error {
	var wagers []models.BetWager
	if err := tx.Select("amount").Where("session_id = ?", session.ID).Find(&wagers).Error; err != nil {
		return err
	}

	totalBig := big.NewInt(session.PrizePool)
	for _, w := range wagers {
		totalBig.Add(totalBig, big.NewInt(w.Amount))
	}
	totalBig.Add(totalBig, big.NewInt(additionalWager))
	if session.Mode == models.BetModeRace && session.EntryFee > 0 && nextEntrantCount > 0 {
		entryPoolBig := new(big.Int).Mul(big.NewInt(session.EntryFee), big.NewInt(nextEntrantCount))
		totalBig.Add(totalBig, entryPoolBig)
	}
	_, err := bigToInt64(totalBig)
	return err
}

// lockSessionTx loads a BetSession with row-level locking on dialects that support FOR UPDATE.
func lockSessionTx(tx *gorm.DB, sessionID uuid.UUID) (*models.BetSession, error) {
	var session models.BetSession
	q := tx
	if tx.Name() != "sqlite" {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := q.First(&session, "id = ?", sessionID).Error; err != nil {
		if stderrors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrSessionNotFound
		}
		return nil, err
	}
	return &session, nil
}

// deductCurrencyTx atomically checks and deducts amount from user's guild currency and active season points.
func deductCurrencyTx(tx *gorm.DB, userID, guildID snowflake.ID, amount int64) error {
	if amount <= 0 {
		return nil
	}
	user, err := database.GetOrCreateUser(tx, userID)
	if err != nil {
		return err
	}

	res := tx.Model(&models.Currency{}).
		Where("user_id = ? AND guild_id = ? AND points >= ?", user.ID, guildID, amount).
		Update("points", gorm.Expr("points - ?", amount))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		var cur models.Currency
		if err := tx.Where("user_id = ? AND guild_id = ?", user.ID, guildID).First(&cur).Error; err != nil {
			if stderrors.Is(err, gorm.ErrRecordNotFound) {
				return &InsufficientBalanceError{Required: amount, Available: 0}
			}
			return err
		}
		return &InsufficientBalanceError{Required: amount, Available: cur.Points}
	}

	// Keep active season points_earned consistent with currencyCmd.AddCurrencyTx.
	var activeSeason models.CurrencySeason
	err = tx.Where("guild_id = ? AND is_active = ?", guildID, true).First(&activeSeason).Error
	if err != nil && !stderrors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err == nil {
		sRes := tx.Model(&models.CurrencySeasonUser{}).
			Where("season_id = ? AND user_id = ?", activeSeason.ID, user.ID).
			Update("points_earned", gorm.Expr("points_earned - ?", amount))
		if sRes.Error != nil {
			return sRes.Error
		}
		if sRes.RowsAffected == 0 {
			seasonUser := models.CurrencySeasonUser{
				SeasonID:     activeSeason.ID,
				UserID:       user.ID,
				GuildID:      guildID,
				PointsEarned: -amount,
			}
			if err := tx.Create(&seasonUser).Error; err != nil {
				return err
			}
		}
	}

	return nil
}

func validateAndNormalizeOptions(raw []string) ([]string, error) {
	cleaned := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, r := range raw {
		opt := strings.TrimSpace(r)
		if opt == "" {
			continue
		}
		if utf8.RuneCountInString(opt) > models.MaxBetOptionLabelLength {
			return nil, ErrOptionTooLong
		}
		key := strings.ToLower(opt)
		if _, exists := seen[key]; exists {
			return nil, ErrDuplicateOption
		}
		seen[key] = struct{}{}
		cleaned = append(cleaned, opt)
	}
	if len(cleaned) < models.MinBetOptions || len(cleaned) > models.MaxBetOptions {
		return nil, ErrInvalidOptionCount
	}
	return cleaned, nil
}

func defaultLocale(locale string) string {
	if strings.TrimSpace(locale) == "" {
		return "ja"
	}
	return locale
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	if max == 1 {
		return "…"
	}
	return string(runes[:max-1]) + "…"
}

// ParseWinnerIDs parses and deduplicates winner option UUID strings.
func ParseWinnerIDs(values []string) ([]uuid.UUID, error) {
	ids := make([]uuid.UUID, 0, len(values))
	for _, v := range values {
		id, err := uuid.Parse(strings.TrimSpace(v))
		if err != nil {
			return nil, ErrInvalidWinner
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, ErrNoWinnersSelected
	}
	return ids, nil
}
