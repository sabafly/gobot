package models

import (
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/internal/uuidv7"
)

type WordSuffix struct {
	ID      uuid.UUID `gorm:"type:uuid;primary_key;"`
	Suffix  string    `gorm:"not null"`
	Expired *time.Time

	GuildID *snowflake.ID `gorm:"type:bigint(20);index;index:idx_word_suffixes_owner_guild,priority:2"`
	Guild   *Guild        `gorm:"foreignKey:GuildID"`

	OwnerID snowflake.ID `gorm:"type:bigint(20);not null;index:idx_word_suffixes_owner_guild,priority:1"`
	Owner   User         `gorm:"foreignKey:OwnerID"`

	Rule string `gorm:"default:'webhook'"` // webhook, warn, delete
}

func (w *WordSuffix) BeforeCreate(tx *gorm.DB) error {
	if w.ID == uuid.Nil {
		w.ID = uuidv7.New()
	}
	return nil
}
