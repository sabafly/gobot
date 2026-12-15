package models

import (
	"github.com/disgoorg/snowflake/v2"
)

// primary key: user_id, guild_id
// references: user_id -> user.id, guild_id -> guild.id

type Currency struct {
	UserID  snowflake.ID `gorm:"primary_key;column:user_id;type:bigint(20) unsigned;not null"`
	User    User         `gorm:"foreignKey:UserID;constraint:OnDelete:CASCADE;"`
	GuildID snowflake.ID `gorm:"primary_key;column:guild_id;type:bigint(20) unsigned;not null;index:idx_currencies_guild_points,priority:1"`
	Guild   Guild        `gorm:"foreignKey:GuildID;constraint:OnDelete:CASCADE;"`
	Points  int64        `gorm:"column:points;type:bigint(20) unsigned;not null;default:0;index:idx_currencies_guild_points,priority:2,sort:desc"`
}

type CurrencyConfig struct {
	GuildID snowflake.ID `gorm:"primary_key;column:guild_id;type:bigint(20) unsigned;not null"`
	Guild   Guild        `gorm:"foreignKey:GuildID;constraint:OnDelete:CASCADE;"`
	Name    string       `gorm:"column:name;type:varchar(255);not null;default:''"`
}
