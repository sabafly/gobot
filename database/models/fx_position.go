package models

import (
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type FXPositionDirection string

const (
	FXPositionDirectionBuy  FXPositionDirection = "BUY"
	FXPositionDirectionSell FXPositionDirection = "SELL"
)

type FXPosition struct {
	ID                 uuid.UUID           `gorm:"type:char(36);primary_key;"`
	UserID             snowflake.ID        `gorm:"column:user_id;type:bigint(20) unsigned;not null;index"`
	User               User                `gorm:"foreignKey:UserID;constraint:OnDelete:CASCADE;"`
	GuildID            snowflake.ID        `gorm:"column:guild_id;type:bigint(20) unsigned;not null;index"`
	Guild              Guild               `gorm:"foreignKey:GuildID;constraint:OnDelete:CASCADE;"`
	Symbol             string              `gorm:"column:symbol;type:varchar(20);not null"`
	Direction          FXPositionDirection `gorm:"column:direction;type:varchar(10);not null"` // "BUY" or "SELL"
	EntryPrice         float64             `gorm:"column:entry_price;type:double;not null"`
	Margin             int64               `gorm:"column:margin;type:bigint(20) unsigned;not null"`
	InitialMargin      int64               `gorm:"column:initial_margin;type:bigint(20) unsigned;not null;default:0"`
	Leverage           int                 `gorm:"column:leverage;type:int;not null"`
	MarginCallNotified bool                `gorm:"column:margin_call_notified;not null;default:false"`
	TakeProfitPrice    *float64            `gorm:"column:take_profit_price;type:double;default:null"`
	StopLossPrice      *float64            `gorm:"column:stop_loss_price;type:double;default:null"`
	CreatedAt          time.Time           `gorm:"column:created_at;not null;default:CURRENT_TIMESTAMP"`
}

func (pos *FXPosition) BeforeCreate(tx *gorm.DB) error {
	if pos.ID == uuid.Nil {
		pos.ID = uuid.New()
	}
	return nil
}

func (pos *FXPosition) GetInitialMargin() int64 {
	if pos.InitialMargin == 0 {
		return pos.Margin
	}
	return pos.InitialMargin
}
