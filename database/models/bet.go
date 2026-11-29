package models

import (
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// MinBetOptions is the minimum number of options or entrants required for a bet session.
	MinBetOptions = 2
	// MaxBetOptions is the maximum number of options or entrants allowed (matches Discord SelectMenu limit).
	MaxBetOptions = 25
	// MaxBetTitleLength is the maximum character length of a bet session title.
	MaxBetTitleLength = 100
	// MaxBetOptionLabelLength is the maximum character length of an option label.
	MaxBetOptionLabelLength = 80
)

// BetMode represents the gameplay mode of a bet session.
type BetMode string

const (
	BetModePoll BetMode = "poll"
	BetModeRace BetMode = "race"
)

// IsValid reports whether m is a supported bet mode.
func (m BetMode) IsValid() bool {
	return m == BetModePoll || m == BetModeRace
}

// BetStatus represents the lifecycle state of a bet session.
type BetStatus string

const (
	BetStatusEntry     BetStatus = "entry"     // Accepting race entrants
	BetStatusVoting    BetStatus = "voting"    // Accepting wagers
	BetStatusClosed    BetStatus = "closed"    // Betting closed, awaiting winner decision
	BetStatusFinished  BetStatus = "finished"  // Settled with winners
	BetStatusCancelled BetStatus = "cancelled" // Cancelled and fully refunded
)

// IsTerminal reports whether s is a terminal status that cannot transition further.
func (s BetStatus) IsTerminal() bool {
	return s == BetStatusFinished || s == BetStatusCancelled
}

// BetSession represents a single betting session within a Discord guild.
type BetSession struct {
	ID              uuid.UUID    `gorm:"type:uuid;primaryKey;"`
	GuildID         snowflake.ID `gorm:"type:bigint(20);not null;index:idx_bet_session_guild_status"`
	ChannelID       snowflake.ID `gorm:"type:bigint(20);not null;"`
	MessageID       snowflake.ID `gorm:"type:bigint(20);not null;default:0;"`
	OwnerID         snowflake.ID `gorm:"type:bigint(20);not null;"`
	Title           string       `gorm:"type:varchar(100);not null;"`
	Mode            BetMode      `gorm:"type:varchar(16);not null;"`
	Status          BetStatus    `gorm:"type:varchar(16);not null;index:idx_bet_session_guild_status;index:idx_bet_session_status_entry;index:idx_bet_session_status_vote"`
	AllowVoteChange bool         `gorm:"not null;default:false;"`
	EntryFee        int64        `gorm:"not null;default:0;"`
	PrizePool       int64        `gorm:"not null;default:0;"`
	EntryDeadline   *time.Time   `gorm:"index:idx_bet_session_status_entry"`
	VoteDeadline    *time.Time   `gorm:"index:idx_bet_session_status_vote"`
	PanelNeedsSync  bool         `gorm:"not null;default:false;index:idx_bet_session_panel_sync"`
	Locale          string       `gorm:"type:varchar(10);not null;default:'ja';"`
	CreatedAt       time.Time
	UpdatedAt       time.Time
	SettledAt       *time.Time
}

func (BetSession) TableName() string {
	return "bet_sessions"
}

func (s *BetSession) BeforeCreate(_ *gorm.DB) error {
	if s.ID == uuid.Nil {
		s.ID = uuid.New()
	}
	return nil
}

// IsOwner reports whether userID is the organizer of the session.
func (s *BetSession) IsOwner(userID snowflake.ID) bool {
	return s.OwnerID == userID
}

// IsTerminal reports whether the session has finished or been cancelled.
func (s *BetSession) IsTerminal() bool {
	return s.Status.IsTerminal()
}

// BetSessionOption represents a selectable option (poll) or competitor (race) in a bet session.
type BetSessionOption struct {
	ID            uuid.UUID     `gorm:"type:uuid;primaryKey;"`
	SessionID     uuid.UUID     `gorm:"type:uuid;not null;uniqueIndex:idx_bet_opt_session_pos;uniqueIndex:idx_bet_opt_session_entrant"`
	Session       BetSession    `gorm:"foreignKey:SessionID;constraint:OnDelete:CASCADE;"`
	Position      int           `gorm:"not null;uniqueIndex:idx_bet_opt_session_pos"`
	Label         string        `gorm:"type:varchar(100);not null;"`
	EntrantUserID *snowflake.ID `gorm:"type:bigint(20);uniqueIndex:idx_bet_opt_session_entrant"`
	IsWinner      bool          `gorm:"not null;default:false;"`
}

func (BetSessionOption) TableName() string {
	return "bet_session_options"
}

func (o *BetSessionOption) BeforeCreate(_ *gorm.DB) error {
	if o.ID == uuid.Nil {
		o.ID = uuid.New()
	}
	return nil
}

// BetWager represents a single user's wager on an option in a bet session.
type BetWager struct {
	ID        uuid.UUID        `gorm:"type:uuid;primaryKey;"`
	SessionID uuid.UUID        `gorm:"type:uuid;not null;uniqueIndex:idx_bet_wager_session_user"`
	Session   BetSession       `gorm:"foreignKey:SessionID;constraint:OnDelete:CASCADE;"`
	UserID    snowflake.ID     `gorm:"type:bigint(20);not null;uniqueIndex:idx_bet_wager_session_user"`
	OptionID  uuid.UUID        `gorm:"type:uuid;not null;index:idx_bet_wager_option"`
	Option    BetSessionOption `gorm:"foreignKey:OptionID;constraint:OnDelete:CASCADE;"`
	Amount    int64            `gorm:"not null;"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (BetWager) TableName() string {
	return "bet_wagers"
}

func (w *BetWager) BeforeCreate(_ *gorm.DB) error {
	if w.ID == uuid.Nil {
		w.ID = uuid.New()
	}
	return nil
}
