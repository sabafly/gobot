package setting

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/permissions"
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
		if field.DataType == "time" || dbType == "datetime" || dbType == "timestamp" {
			colType = "DATETIME"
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
	if err := db.Exec(query).Error; err != nil {
		return err
	}

	for _, idx := range stmt.Schema.ParseIndexes() {
		var idxCols []string
		for _, f := range idx.Fields {
			idxCols = append(idxCols, fmt.Sprintf("`%s`", f.DBName))
		}
		uniqueStr := ""
		if idx.Class == "UNIQUE" {
			uniqueStr = "UNIQUE "
		}
		idxQuery := fmt.Sprintf("CREATE %sINDEX IF NOT EXISTS `%s` ON `%s` (%s)", uniqueStr, idx.Name, tableName, strings.Join(idxCols, ", "))
		if err := db.Exec(idxQuery).Error; err != nil {
			return err
		}
	}
	return nil
}

func setupTestComponent(t testing.TB) (*components.Components, *gorm.DB) {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Member{}, &models.BumpSchedule{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	conf := components.Config{
		BumpUserID: snowflake.ID(302050872383242240),
		BumpImage:  regexp.MustCompile(`https://disboard.org/images/bot-command-image-bump-.+\.png`),
		UpUserID:   snowflake.ID(761562078095867916),
		UpColor:    7506394,
	}

	c := components.New(context.Background(), conf, &database.DB{DB: gdb})
	return c, gdb
}

func TestBumpHandler_NormalCreatedAt(t *testing.T) {
	c, gdb := setupTestComponent(t)

	guildID := snowflake.ID(1001)
	channelID := snowflake.ID(2001)
	messageID := snowflake.New(time.Now())

	g := &models.Guild{
		ID:          guildID,
		BumpEnabled: true,
	}
	_ = gdb.Create(g)

	createdAt := time.Now().UTC().Truncate(time.Second)
	event := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			Message: discord.Message{
				ID:        messageID,
				CreatedAt: createdAt,
				//nolint:staticcheck // SA1019: Interaction is deprecated
				Interaction: &discord.MessageInteraction{
					Name: "bump",
				},
				Embeds: []discord.Embed{
					{
						Image: &discord.EmbedResource{
							URL: "https://disboard.org/images/bot-command-image-bump-ja.png",
						},
					},
				},
			},
		},
	}

	if err := bumpHandler(c, g, event); err != nil {
		t.Fatalf("bumpHandler returned error: %v", err)
	}

	var schedule models.BumpSchedule
	if err := gdb.Where("guild_id = ? AND type = ?", guildID, models.BumpTypeBump).First(&schedule).Error; err != nil {
		t.Fatalf("schedule not found in DB: %v", err)
	}

	expectedRemindAt := createdAt.Add(2 * time.Hour)
	if !schedule.RemindAt.Equal(expectedRemindAt) {
		t.Errorf("expected RemindAt %v, got %v", expectedRemindAt, schedule.RemindAt)
	}
	if schedule.MessageID != messageID {
		t.Errorf("expected MessageID %v, got %v", messageID, schedule.MessageID)
	}
}

func TestBumpHandler_ZeroCreatedAt_UsesSnowflakeTime(t *testing.T) {
	c, gdb := setupTestComponent(t)

	guildID := snowflake.ID(1002)
	channelID := snowflake.ID(2002)
	now := time.Now().UTC()
	messageID := snowflake.New(now)

	g := &models.Guild{
		ID:          guildID,
		BumpEnabled: true,
	}
	_ = gdb.Create(g)

	// Simulating GuildMessageUpdate where CreatedAt is zero
	event := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			Message: discord.Message{
				ID:        messageID,
				CreatedAt: time.Time{}, // ZERO time
				//nolint:staticcheck // SA1019: Interaction is deprecated
				Interaction: &discord.MessageInteraction{
					Name: "bump",
				},
				Embeds: []discord.Embed{
					{
						Image: &discord.EmbedResource{
							URL: "https://disboard.org/images/bot-command-image-bump-ja.png",
						},
					},
				},
			},
		},
	}

	if err := bumpHandler(c, g, event); err != nil {
		t.Fatalf("bumpHandler returned error: %v", err)
	}

	var schedule models.BumpSchedule
	if err := gdb.Where("guild_id = ? AND type = ?", guildID, models.BumpTypeBump).First(&schedule).Error; err != nil {
		t.Fatalf("schedule not found in DB: %v", err)
	}

	// RemindAt must NOT be in year 0001!
	if schedule.RemindAt.Year() <= 2000 {
		t.Fatalf("RemindAt year is invalid (%v), expected >= 2026", schedule.RemindAt.Year())
	}

	expectedRemindAt := messageID.Time().Add(2 * time.Hour)
	if schedule.RemindAt.Sub(expectedRemindAt).Abs() > time.Second {
		t.Errorf("expected RemindAt ~ %v, got %v", expectedRemindAt, schedule.RemindAt)
	}
}

func TestBumpHandler_Deduplication(t *testing.T) {
	c, gdb := setupTestComponent(t)

	guildID := snowflake.ID(1003)
	channelID := snowflake.ID(2003)
	now := time.Now().UTC()
	messageID := snowflake.New(now)

	g := &models.Guild{
		ID:          guildID,
		BumpEnabled: true,
	}
	_ = gdb.Create(g)

	event := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			Message: discord.Message{
				ID:        messageID,
				CreatedAt: now,
				//nolint:staticcheck // SA1019: Interaction is deprecated
				Interaction: &discord.MessageInteraction{
					Name: "bump",
				},
				Embeds: []discord.Embed{
					{
						Image: &discord.EmbedResource{
							URL: "https://disboard.org/images/bot-command-image-bump-ja.png",
						},
					},
				},
			},
		},
	}

	// First execution (GuildMessageCreate)
	if err := bumpHandler(c, g, event); err != nil {
		t.Fatalf("first bumpHandler call failed: %v", err)
	}

	// Second execution with same message ID (GuildMessageUpdate)
	if err := bumpHandler(c, g, event); err != nil {
		t.Fatalf("second bumpHandler call failed: %v", err)
	}

	var count int64
	gdb.Model(&models.BumpSchedule{}).Where("guild_id = ? AND type = ?", guildID, models.BumpTypeBump).Count(&count)
	if count != 1 {
		t.Errorf("expected exactly 1 schedule, got %d", count)
	}
}

func TestUpHandler_NormalAndZeroCreatedAt(t *testing.T) {
	c, gdb := setupTestComponent(t)

	guildID := snowflake.ID(1004)
	channelID := snowflake.ID(2004)
	now := time.Now().UTC()
	messageID := snowflake.New(now)

	g := &models.Guild{
		ID:        guildID,
		UpEnabled: true,
	}
	_ = gdb.Create(g)

	event := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			Message: discord.Message{
				ID:        messageID,
				CreatedAt: time.Time{}, // Zero CreatedAt
				//nolint:staticcheck // SA1019: Interaction is deprecated
				Interaction: &discord.MessageInteraction{
					Name: "up",
				},
				Embeds: []discord.Embed{
					{
						Color: 7506394,
					},
				},
			},
		},
	}

	if err := upHandler(c, g, event); err != nil {
		t.Fatalf("upHandler returned error: %v", err)
	}

	var schedule models.BumpSchedule
	if err := gdb.Where("guild_id = ? AND type = ?", guildID, models.BumpTypeUp).First(&schedule).Error; err != nil {
		t.Fatalf("UP schedule not found: %v", err)
	}

	expectedRemindAt := messageID.Time().Add(2 * time.Hour)
	if schedule.RemindAt.Sub(expectedRemindAt).Abs() > time.Second {
		t.Errorf("expected RemindAt ~ %v, got %v", expectedRemindAt, schedule.RemindAt)
	}
}

func TestScheduler_ProcessesDueSchedules(t *testing.T) {
	c, gdb := setupTestComponent(t)

	guildID := snowflake.ID(1005)
	channelID := snowflake.ID(2005)
	pastTime := time.Now().Add(-10 * time.Minute)

	g := &models.Guild{
		ID:          guildID,
		BumpEnabled: true,
		UpEnabled:   true,
	}
	_ = gdb.Create(g)

	// Due schedule (in the past)
	dueSchedule := models.BumpSchedule{
		GuildID:   guildID,
		ChannelID: channelID,
		Type:      models.BumpTypeBump,
		RemindAt:  pastTime,
		MessageID: snowflake.New(pastTime),
	}
	_ = gdb.Create(&dueSchedule)

	// Future schedule (not due yet)
	futureSchedule := models.BumpSchedule{
		GuildID:   guildID,
		ChannelID: channelID,
		Type:      models.BumpTypeUp,
		RemindAt:  time.Now().Add(45 * time.Minute),
		MessageID: snowflake.New(time.Now()),
	}
	_ = gdb.Create(&futureSchedule)

	cmd := Command(c)
	schedulers := cmd.Scheduler()
	if len(schedulers) == 0 {
		t.Fatalf("no schedulers registered")
	}

	worker := schedulers[0].Worker
	// Run worker with nil client (notice creation will log error but schedule will be deleted)
	if err := worker(c, nil); err != nil {
		t.Fatalf("worker returned error: %v", err)
	}

	// Due schedule should be deleted
	var remainingDue models.BumpSchedule
	err := gdb.Where("id = ?", dueSchedule.ID).First(&remainingDue).Error
	if err == nil {
		t.Errorf("expected due schedule to be deleted from DB, but still exists")
	}

	// Future schedule should still exist in DB
	var remainingFuture models.BumpSchedule
	err = gdb.Where("id = ?", futureSchedule.ID).First(&remainingFuture).Error
	if err != nil {
		t.Errorf("expected future schedule to remain in DB, but got error: %v", err)
	}
}

func TestEventHandler_GuildMessageUpdate(t *testing.T) {
	c, gdb := setupTestComponent(t)

	guildID := snowflake.ID(1006)
	channelID := snowflake.ID(2006)
	bumpUserID := snowflake.ID(302050872383242240)
	now := time.Now().UTC()
	messageID := snowflake.New(now)

	g := &models.Guild{
		ID:          guildID,
		BumpEnabled: true,
	}
	_ = gdb.Create(g)

	cmd := Command(c)
	eventHandler := cmd.OnEvent()
	if eventHandler == nil {
		t.Fatalf("OnEvent handler is nil")
	}

	appID := snowflake.ID(947088344167366698)

	// Step 1: Initial message (e.g. without embed yet)
	createEvent := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			MessageID: messageID,
			Message: discord.Message{
				ID:            messageID,
				ChannelID:     channelID,
				GuildID:       &guildID,
				ApplicationID: &appID,
				Author: discord.User{
					ID:  bumpUserID,
					Bot: true,
				},
				CreatedAt: now,
				//nolint:staticcheck // SA1019: Interaction is deprecated
				Interaction: &discord.MessageInteraction{
					Name: "bump",
				},
				Embeds: nil, // no embed yet
			},
		},
	}
	_ = eventHandler(createEvent)

	// Schedule should not exist yet since embed wasn't present
	var count int64
	gdb.Model(&models.BumpSchedule{}).Where("guild_id = ?", guildID).Count(&count)
	if count != 0 {
		t.Fatalf("expected 0 schedules before embed, got %d", count)
	}

	// Step 2: Update event arrives with embed, but partial message (CreatedAt zero, author omitted)
	updateEvent := &events.GuildMessageUpdate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			MessageID: messageID,
			Message: discord.Message{
				ID:        messageID,
				ChannelID: channelID,
				GuildID:   &guildID,
				// Author and ApplicationID omitted by Discord in partial update
				CreatedAt: time.Time{}, // Zero CreatedAt
				Embeds: []discord.Embed{
					{
						Image: &discord.EmbedResource{
							URL: "https://disboard.org/images/bot-command-image-bump-ja.png",
						},
					},
				},
			},
		},
		OldMessage: discord.Message{
			ID:            messageID,
			ApplicationID: &appID,
			Author: discord.User{
				ID:  bumpUserID,
				Bot: true,
			},
			//nolint:staticcheck // SA1019: Interaction is deprecated
			Interaction: &discord.MessageInteraction{
				Name: "bump",
			},
			CreatedAt: now,
		},
	}

	if err := eventHandler(updateEvent); err != nil {
		t.Fatalf("eventHandler returned error on update: %v", err)
	}

	// Now the schedule should be created properly using snowflake/old message time!
	var schedule models.BumpSchedule
	if err := gdb.Where("guild_id = ? AND type = ?", guildID, models.BumpTypeBump).First(&schedule).Error; err != nil {
		t.Fatalf("schedule not found after update event: %v", err)
	}

	if schedule.RemindAt.Year() <= 2000 {
		t.Fatalf("RemindAt year is invalid (%v), expected >= 2026", schedule.RemindAt.Year())
	}

	expectedRemindAt := now.Add(2 * time.Hour)
	if schedule.RemindAt.Sub(expectedRemindAt).Abs() > time.Second {
		t.Errorf("expected RemindAt ~ %v, got %v", expectedRemindAt, schedule.RemindAt)
	}
}

func TestBumpHandler_ReplacesExistingScheduleDifferentMessageID(t *testing.T) {
	c, gdb := setupTestComponent(t)

	guildID := snowflake.ID(1007)
	channelID := snowflake.ID(2007)
	oldTime := time.Now().UTC().Add(-1 * time.Hour)
	oldMessageID := snowflake.New(oldTime)
	newTime := time.Now().UTC()
	newMessageID := snowflake.New(newTime)

	g := &models.Guild{
		ID:          guildID,
		BumpEnabled: true,
	}
	_ = gdb.Create(g)

	// Pre-existing schedule with oldMessageID
	oldSchedule := models.BumpSchedule{
		GuildID:   guildID,
		ChannelID: channelID,
		Type:      models.BumpTypeBump,
		RemindAt:  oldTime.Add(2 * time.Hour),
		MessageID: oldMessageID,
	}
	if err := gdb.Create(&oldSchedule).Error; err != nil {
		t.Fatalf("failed to create old schedule: %v", err)
	}

	// New bump event with different message ID
	event := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			Message: discord.Message{
				ID:        newMessageID,
				CreatedAt: newTime,
				//nolint:staticcheck // SA1019: Interaction is deprecated
				Interaction: &discord.MessageInteraction{
					Name: "bump",
				},
				Embeds: []discord.Embed{
					{
						Image: &discord.EmbedResource{
							URL: "https://disboard.org/images/bot-command-image-bump-ja.png",
						},
					},
				},
			},
		},
	}

	if err := bumpHandler(c, g, event); err != nil {
		t.Fatalf("bumpHandler failed to replace schedule: %v", err)
	}

	var schedules []models.BumpSchedule
	if err := gdb.Where("guild_id = ? AND type = ?", guildID, models.BumpTypeBump).Find(&schedules).Error; err != nil {
		t.Fatalf("failed to query schedules: %v", err)
	}

	if len(schedules) != 1 {
		t.Fatalf("expected exactly 1 schedule, got %d", len(schedules))
	}
	if schedules[0].MessageID != newMessageID {
		t.Errorf("expected schedule message ID %v, got %v", newMessageID, schedules[0].MessageID)
	}
}

func TestScheduler_ProcessesMultipleDueSchedules(t *testing.T) {
	c, gdb := setupTestComponent(t)

	pastTime := time.Now().Add(-10 * time.Minute)

	// Create 3 guilds and 3 due schedules
	for i := 1; i <= 3; i++ {
		gid := snowflake.ID(2000 + i)
		cid := snowflake.ID(3000 + i)
		g := &models.Guild{
			ID:          gid,
			BumpEnabled: true,
		}
		_ = gdb.Create(g)

		s := models.BumpSchedule{
			GuildID:   gid,
			ChannelID: cid,
			Type:      models.BumpTypeBump,
			RemindAt:  pastTime.Add(time.Duration(i) * time.Minute),
			MessageID: snowflake.New(pastTime),
		}
		if err := gdb.Create(&s).Error; err != nil {
			t.Fatalf("failed to create schedule %d: %v", i, err)
		}
	}

	cmd := Command(c)
	schedulers := cmd.Scheduler()
	if len(schedulers) == 0 {
		t.Fatalf("no schedulers registered")
	}

	worker := schedulers[0].Worker
	if err := worker(c, nil); err != nil {
		t.Fatalf("worker returned error: %v", err)
	}

	// All 3 schedules must be deleted in a single pass without statement accumulation errors
	var remainingCount int64
	if err := gdb.Model(&models.BumpSchedule{}).Count(&remainingCount).Error; err != nil {
		t.Fatalf("failed to count remaining schedules: %v", err)
	}
	if remainingCount != 0 {
		t.Errorf("expected 0 remaining schedules, got %d", remainingCount)
	}
}

func TestScheduler_GuildNotFound_DeletesSchedule(t *testing.T) {
	c, gdb := setupTestComponent(t)

	nonExistentGuildID := snowflake.ID(99999)
	channelID := snowflake.ID(88888)
	pastTime := time.Now().Add(-10 * time.Minute)

	s := models.BumpSchedule{
		GuildID:   nonExistentGuildID,
		ChannelID: channelID,
		Type:      models.BumpTypeBump,
		RemindAt:  pastTime,
		MessageID: snowflake.New(pastTime),
	}
	if err := gdb.Create(&s).Error; err != nil {
		t.Fatalf("failed to create schedule: %v", err)
	}

	cmd := Command(c)
	worker := cmd.Scheduler()[0].Worker
	if err := worker(c, nil); err != nil {
		t.Fatalf("worker returned error: %v", err)
	}

	// Non-existent guild record should be removed (gorm.ErrRecordNotFound)
	var count int64
	gdb.Model(&models.BumpSchedule{}).Where("guild_id = ?", nonExistentGuildID).Count(&count)
	if count != 0 {
		t.Errorf("expected orphan schedule to be deleted, but %d remain", count)
	}
}

func TestBumpHandler_IgnoresStaleAndOlderMessages(t *testing.T) {
	c, gdb := setupTestComponent(t)

	guildID := snowflake.ID(1008)
	channelID := snowflake.ID(2008)

	g := &models.Guild{
		ID:          guildID,
		BumpEnabled: true,
	}
	_ = gdb.Create(g)

	// 1. Stale message (3 hours ago, remindAt is 1 hour in the past)
	staleTime := time.Now().UTC().Add(-3 * time.Hour)
	staleMessageID := snowflake.New(staleTime)
	staleEvent := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			Message: discord.Message{
				ID:        staleMessageID,
				CreatedAt: staleTime,
				//nolint:staticcheck // SA1019: Interaction is deprecated
				Interaction: &discord.MessageInteraction{
					Name: "bump",
				},
				Embeds: []discord.Embed{
					{
						Image: &discord.EmbedResource{
							URL: "https://disboard.org/images/bot-command-image-bump-ja.png",
						},
					},
				},
			},
		},
	}

	if err := bumpHandler(c, g, staleEvent); err != nil {
		t.Fatalf("bumpHandler returned error for stale event: %v", err)
	}

	var count int64
	gdb.Model(&models.BumpSchedule{}).Where("guild_id = ?", guildID).Count(&count)
	if count != 0 {
		t.Fatalf("expected stale event to be ignored (0 schedules), got %d", count)
	}

	// 2. Current valid bump message (now)
	currentTime := time.Now().UTC()
	currentMessageID := snowflake.New(currentTime)
	currentEvent := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			Message: discord.Message{
				ID:        currentMessageID,
				CreatedAt: currentTime,
				//nolint:staticcheck // SA1019: Interaction is deprecated
				Interaction: &discord.MessageInteraction{
					Name: "bump",
				},
				Embeds: []discord.Embed{
					{
						Image: &discord.EmbedResource{
							URL: "https://disboard.org/images/bot-command-image-bump-ja.png",
						},
					},
				},
			},
		},
	}
	if err := bumpHandler(c, g, currentEvent); err != nil {
		t.Fatalf("bumpHandler failed for current event: %v", err)
	}

	// 3. Out-of-order update for an older message (30 minutes ago, still within 2h window but older than currentMessageID)
	olderTime := currentTime.Add(-30 * time.Minute)
	olderMessageID := snowflake.New(olderTime)
	olderEvent := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			Message: discord.Message{
				ID:        olderMessageID,
				CreatedAt: olderTime,
				//nolint:staticcheck // SA1019: Interaction is deprecated
				Interaction: &discord.MessageInteraction{
					Name: "bump",
				},
				Embeds: []discord.Embed{
					{
						Image: &discord.EmbedResource{
							URL: "https://disboard.org/images/bot-command-image-bump-ja.png",
						},
					},
				},
			},
		},
	}
	if err := bumpHandler(c, g, olderEvent); err != nil {
		t.Fatalf("bumpHandler failed for older event: %v", err)
	}

	var schedule models.BumpSchedule
	if err := gdb.Where("guild_id = ? AND type = ?", guildID, models.BumpTypeBump).First(&schedule).Error; err != nil {
		t.Fatalf("failed to fetch schedule: %v", err)
	}
	if schedule.MessageID != currentMessageID {
		t.Errorf("expected schedule to keep newer MessageID %v, but was overwritten with %v", currentMessageID, schedule.MessageID)
	}
}

func TestBumpHandler_ConcurrentSameMessage(t *testing.T) {
	c, gdb := setupTestComponent(t)

	guildID := snowflake.ID(1009)
	channelID := snowflake.ID(2009)
	now := time.Now().UTC()
	messageID := snowflake.New(now)

	g := &models.Guild{
		ID:          guildID,
		BumpEnabled: true,
	}
	_ = gdb.Create(g)

	event := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GuildID:   guildID,
			ChannelID: channelID,
			Message: discord.Message{
				ID:        messageID,
				CreatedAt: now,
				//nolint:staticcheck // SA1019: Interaction is deprecated
				Interaction: &discord.MessageInteraction{
					Name: "bump",
				},
				Embeds: []discord.Embed{
					{
						Image: &discord.EmbedResource{
							URL: "https://disboard.org/images/bot-command-image-bump-ja.png",
						},
					},
				},
			},
		},
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			if err := bumpHandler(c, g, event); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent bumpHandler returned error: %v", err)
	}

	var count int64
	gdb.Model(&models.BumpSchedule{}).Where("guild_id = ? AND type = ?", guildID, models.BumpTypeBump).Count(&count)
	if count != 1 {
		t.Errorf("expected 1 schedule after concurrent calls, got %d", count)
	}
}

func newTestComponentEvent(
	t *testing.T,
	client *bot.Client,
	guildID snowflake.ID,
	userLocale string,
	dataMap map[string]any,
) (*events.ComponentInteractionCreate, *discord.InteractionResponseType, *discord.InteractionResponseData) {
	t.Helper()
	m := map[string]any{
		"type":           discord.InteractionTypeComponent,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "comp-token",
		"guild_id":       guildID.String(),
		"locale":         userLocale,
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member":         map[string]any{"user": map[string]any{"id": "123456", "username": "tester"}},
		"message":        map[string]any{"id": "777001", "channel_id": "555001", "content": ""},
		"data":           dataMap,
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal component interaction: %v", err)
	}
	var ci discord.ComponentInteraction
	if err := json.Unmarshal(raw, &ci); err != nil {
		t.Fatalf("unmarshal component interaction: %v", err)
	}
	var rt discord.InteractionResponseType
	var rd discord.InteractionResponseData
	ev := &events.ComponentInteractionCreate{
		GenericEvent:         events.NewGenericEvent(client, 0, 0),
		ComponentInteraction: ci,
		Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			rt = respType
			rd = data
			return nil
		},
	}
	return ev, &rt, &rd
}

func dispatchInteraction(
	t *testing.T,
	c *components.Components,
	client *bot.Client,
	payload map[string]any,
) (discord.InteractionResponseType, discord.InteractionResponseData) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal interaction: %v", err)
	}
	interaction, err := discord.UnmarshalInteraction(raw)
	if err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
	}
	var rt discord.InteractionResponseType
	var rd discord.InteractionResponseData
	e := &events.InteractionCreate{
		GenericEvent: events.NewGenericEvent(client, 0, 0),
		Interaction:  interaction,
		Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			rt = respType
			rd = data
			return nil
		},
	}
	c.OnEvent()(e)
	return rt, rd
}

func TestSettingsCommand_ConsolidatedAndInteractiveUI(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}

	c, gdb := setupTestComponent(t)
	cmd := Command(c)
	c.AddCommand(cmd)
	cmd.RegisterRoutes(c.Router())

	// 1. Only /settings is registered; legacy /setting command group must be gone.
	creates := cmd.Create()
	if len(creates) != 1 {
		t.Fatalf("expected exactly 1 top-level command (/settings), got %d", len(creates))
	}
	sc, ok := creates[0].(discord.SlashCommandCreate)
	if !ok || sc.Name != "settings" {
		t.Fatalf("expected /settings slash command, got %#v", creates[0])
	}

	guildID := snowflake.ID(91001)
	adminUserID := snowflake.ID(123456)
	localeOnlyUserID := snowflake.ID(123457)
	noPermUserID := snowflake.ID(123458)

	if err := gdb.Create(&models.Guild{
		ID:                     guildID,
		Name:                   "InteractiveGuild",
		BumpEnabled:            true,
		UpEnabled:              true,
		BumpMessageTitle:       "Bump!",
		BumpMessage:            "Thanks",
		BumpRemindMessageTitle: "Remind",
		BumpRemindMessage:      "Time to bump",
	}).Error; err != nil {
		t.Fatalf("create guild failed: %v", err)
	}
	var localePerm permissions.Permission
	localePerm.Set("setting.locale", true)
	if err := gdb.Create(&models.Member{
		GuildID:    guildID,
		UserID:     localeOnlyUserID,
		Permission: localePerm,
	}).Error; err != nil {
		t.Fatalf("create locale-only member failed: %v", err)
	}

	client := &bot.Client{
		Caches: cache.New(cache.WithCaches(cache.FlagsAll)),
	}
	client.Caches.AddGuild(discord.CacheGuild{
		ID:              guildID,
		Name:            "InteractiveGuild",
		PreferredLocale: "en-US",
	})

	// 2. /settings routed through c.Router() for ManageGuild user renders ephemeral Components V2 screen.
	rtOpen, rdOpen := dispatchInteraction(t, c, client, map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "open-token",
		"guild_id":       guildID.String(),
		"locale":         "ja",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": adminUserID.String(), "username": "admin"},
			"permissions": strconv.FormatInt(int64(discord.PermissionManageGuild), 10),
		},
		"data": map[string]any{
			"id":   "111",
			"name": "settings",
			"type": discord.ApplicationCommandTypeSlash,
		},
	})
	if rtOpen != discord.InteractionResponseTypeCreateMessage {
		t.Fatalf("expected CreateMessage on /settings, got %v", rtOpen)
	}
	rawScreen, _ := json.Marshal(rdOpen)
	sStr := string(rawScreen)
	for _, want := range []string{customIDTabGeneral, customIDTabBump, customIDTabUp, customIDLocaleSelect, customIDLevelingDisable, "English (US) (en-US)"} {
		if !strings.Contains(sStr, want) {
			t.Fatalf("expected general settings screen to contain %q, got %s", want, sStr)
		}
	}

	// 2b. Member with only setting.locale (without setting.view or ManageGuild) can open /settings.
	rtLocaleUser, rdLocaleUser := dispatchInteraction(t, c, client, map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "locale-user-token",
		"guild_id":       guildID.String(),
		"locale":         "ja",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": localeOnlyUserID.String(), "username": "locale_user"},
			"permissions": "0",
		},
		"data": map[string]any{
			"id":   "111",
			"name": "settings",
			"type": discord.ApplicationCommandTypeSlash,
		},
	})
	if rtLocaleUser != discord.InteractionResponseTypeCreateMessage {
		t.Fatalf("expected locale-only user to open /settings, got %v", rtLocaleUser)
	}
	rawLocaleScreen, _ := json.Marshal(rdLocaleUser)
	if !strings.Contains(string(rawLocaleScreen), customIDLocaleSelect) {
		t.Fatalf("expected locale-only user to see locale select, got %s", string(rawLocaleScreen))
	}

	// 2c. Member without any setting permission is denied.
	rtDenied, rdDenied := dispatchInteraction(t, c, client, map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "denied-token",
		"guild_id":       guildID.String(),
		"locale":         "ja",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": noPermUserID.String(), "username": "noperm"},
			"permissions": "0",
		},
		"data": map[string]any{
			"id":   "111",
			"name": "settings",
			"type": discord.ApplicationCommandTypeSlash,
		},
	})
	rawDenied, _ := json.Marshal(rdDenied)
	if rtDenied != discord.InteractionResponseTypeCreateMessage || !strings.Contains(string(rawDenied), "setting.view") {
		t.Fatalf("expected permission denial message for unauthorized user, got rt=%v body=%s", rtDenied, string(rawDenied))
	}

	// 3. Switch to Bump tab via production router (c.Router() / ID normalization) and verify Bump tab content.
	rtTab, rdTab := dispatchInteraction(t, c, client, map[string]any{
		"type":           discord.InteractionTypeComponent,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "tab-token",
		"guild_id":       guildID.String(),
		"locale":         "ja",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": adminUserID.String(), "username": "admin"},
			"permissions": strconv.FormatInt(int64(discord.PermissionManageGuild), 10),
		},
		"message": map[string]any{"id": "777001", "channel_id": "555001", "content": ""},
		"data": map[string]any{
			"component_type": discord.ComponentTypeButton,
			"custom_id":      customIDTabBump,
		},
	})
	if rtTab != discord.InteractionResponseTypeUpdateMessage {
		t.Fatalf("expected UpdateMessage on tab switch, got %v", rtTab)
	}
	rawBumpTab, _ := json.Marshal(rdTab)
	if !strings.Contains(string(rawBumpTab), customIDBumpDisable) || !strings.Contains(string(rawBumpTab), customIDBumpMentionSelect) {
		t.Fatalf("expected Bump tab components after routed tab switch, got %s", string(rawBumpTab))
	}

	// 4. Explicit disable button is idempotent even if clicked twice from stale screens.
	for range 2 {
		_, _ = dispatchInteraction(t, c, client, map[string]any{
			"type":           discord.InteractionTypeComponent,
			"id":             snowflake.New(time.Now()).String(),
			"application_id": "999000",
			"token":          "bump-disable-token",
			"guild_id":       guildID.String(),
			"locale":         "ja",
			"channel":        map[string]any{"id": "555001", "type": 0},
			"member": map[string]any{
				"user":        map[string]any{"id": adminUserID.String(), "username": "admin"},
				"permissions": strconv.FormatInt(int64(discord.PermissionManageGuild), 10),
			},
			"message": map[string]any{"id": "777001", "channel_id": "555001", "content": ""},
			"data": map[string]any{
				"component_type": discord.ComponentTypeButton,
				"custom_id":      customIDBumpDisable,
			},
		})
	}
	var g models.Guild
	_ = gdb.First(&g, "id = ?", guildID)
	if g.BumpEnabled {
		t.Fatal("expected BumpEnabled to remain false after duplicate disable clicks")
	}

	// 5. Select & clear Bump mention role.
	roleID := snowflake.ID(888001)
	evRole, _, _ := newTestComponentEvent(t, client, guildID, "ja", map[string]any{
		"component_type": discord.ComponentTypeRoleSelectMenu,
		"custom_id":      customIDBumpMentionSelect,
		"values":         []string{roleID.String()},
	})
	if err := handleBumpMentionSelect(c, evRole); err != nil {
		t.Fatalf("handleBumpMentionSelect failed: %v", err)
	}
	_ = gdb.First(&g, "id = ?", guildID)
	if g.BumpMention == nil || *g.BumpMention != roleID {
		t.Fatalf("expected BumpMention=%d, got %v", roleID, g.BumpMention)
	}

	evClear, _, _ := newTestComponentEvent(t, client, guildID, "ja", map[string]any{
		"component_type": discord.ComponentTypeButton,
		"custom_id":      customIDBumpMentionClear,
	})
	if err := handleBumpMentionClear(c, evClear); err != nil {
		t.Fatalf("handleBumpMentionClear failed: %v", err)
	}
	_ = gdb.First(&g, "id = ?", guildID)
	if g.BumpMention != nil {
		t.Fatalf("expected BumpMention cleared to nil, got %v", *g.BumpMention)
	}

	// 6. Disable leveling & UP via explicit disable handlers.
	evLvl, _, _ := newTestComponentEvent(t, client, guildID, "ja", map[string]any{
		"component_type": discord.ComponentTypeButton,
		"custom_id":      customIDLevelingDisable,
	})
	if err := handleLevelingSet(false)(c, evLvl); err != nil {
		t.Fatalf("handleLevelingSet(false) failed: %v", err)
	}
	_ = gdb.First(&g, "id = ?", guildID)
	if !g.LevelingDisabled {
		t.Fatal("expected LevelingDisabled set to true")
	}

	evUp, _, _ := newTestComponentEvent(t, client, guildID, "ja", map[string]any{
		"component_type": discord.ComponentTypeButton,
		"custom_id":      customIDUpDisable,
	})
	if err := handleUpSet(false)(c, evUp); err != nil {
		t.Fatalf("handleUpSet(false) failed: %v", err)
	}
	_ = gdb.First(&g, "id = ?", guildID)
	if g.UpEnabled {
		t.Fatal("expected UpEnabled set to false")
	}

	// 7. Open Bump message modal & verify modal submit rejects unauthorized user.
	evOpenModal, rtModal, _ := newTestComponentEvent(t, client, guildID, "ja", map[string]any{
		"component_type": discord.ComponentTypeButton,
		"custom_id":      customIDBumpMessageOpen,
	})
	if err := handleOpenNoticeMessageModal(false)(c, evOpenModal); err != nil {
		t.Fatalf("handleOpenNoticeMessageModal failed: %v", err)
	}
	if *rtModal != discord.InteractionResponseTypeModal {
		t.Fatalf("expected Modal response type, got %v", *rtModal)
	}

	rtModalDenied, _ := dispatchInteraction(t, c, client, map[string]any{
		"type":           discord.InteractionTypeModalSubmit,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "modal-denied-token",
		"guild_id":       guildID.String(),
		"locale":         "ja",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": noPermUserID.String(), "username": "noperm"},
			"permissions": "0",
		},
		"data": map[string]any{
			"custom_id": customIDBumpMessageModal,
			"components": []map[string]any{
				{"type": 1, "components": []map[string]any{{"type": 4, "custom_id": "message_title", "value": "Hacked"}}},
				{"type": 1, "components": []map[string]any{{"type": 4, "custom_id": "message", "value": "Hacked"}}},
				{"type": 1, "components": []map[string]any{{"type": 4, "custom_id": "remind.message_title", "value": "Hacked"}}},
				{"type": 1, "components": []map[string]any{{"type": 4, "custom_id": "remind.message", "value": "Hacked"}}},
			},
		},
	})
	if rtModalDenied != discord.InteractionResponseTypeCreateMessage {
		t.Fatalf("expected ephemeral CreateMessage denial on unauthorized modal submit, got %v", rtModalDenied)
	}
	_ = gdb.First(&g, "id = ?", guildID)
	if g.BumpMessageTitle != "Bump!" {
		t.Fatalf("expected BumpMessageTitle unchanged after denied modal submit, got %q", g.BumpMessageTitle)
	}
}

func TestSettingsLocaleSelect_DefaultFallbackAndDeferFlow(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	c, gdb := setupTestComponent(t)

	guildID := snowflake.ID(91099)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "FallbackGuild", BumpEnabled: true}).Error; err != nil {
		t.Fatalf("create guild failed: %v", err)
	}

	var mu sync.Mutex
	var eventsLog []string
	var patchedBody string
	var followupBody string
	var failPatch bool

	httpClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/messages/@original") {
				raw, _ := io.ReadAll(req.Body)
				mu.Lock()
				shouldFail := failPatch
				eventsLog = append(eventsLog, "patch_original")
				patchedBody = string(raw)
				mu.Unlock()
				if shouldFail {
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"message":"patch failed"}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"777001","channel_id":"555001","content":"ok"}`)),
				}, nil
			}
			if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/webhooks/") {
				raw, _ := io.ReadAll(req.Body)
				mu.Lock()
				eventsLog = append(eventsLog, "followup")
				followupBody = string(raw)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"777002","channel_id":"555001","content":"followup"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"message":"unexpected"}`)),
			}, nil
		}),
	}
	client := &bot.Client{
		ApplicationID: snowflake.ID(999000),
		Caches:        cache.New(cache.WithCaches(cache.FlagsAll)),
		Rest:          rest.New(rest.NewClient("Bot test-token", rest.WithHTTPClient(httpClient))),
	}

	c.RegisterGuildLocaleChangeHook(func(_ context.Context, _ *bot.Client, _ snowflake.ID, _ discord.Locale) {
		mu.Lock()
		eventsLog = append(eventsLog, "hook")
		mu.Unlock()
	})

	// 1. Default fallback to i18n.DefaultLocale() ("ja").
	var g models.Guild
	if err := gdb.First(&g, "id = ?", guildID).Error; err != nil {
		t.Fatalf("load guild failed: %v", err)
	}
	autoView := formatGuildLocaleView(c, client, discord.LocaleEnglishUS, nil, &g)
	if !strings.Contains(autoView, i18n.LocaleDisplayName(i18n.DefaultLocale())) {
		t.Fatalf("expected auto view fallback to %q, got %q", i18n.LocaleDisplayName(i18n.DefaultLocale()), autoView)
	}

	// 2. Selecting en-US with REST client defers update -> runs hook -> patches original response,
	//    persists LocaleOverride == "en-US", and marks en-US option as default:true.
	evSel, _, _ := newTestComponentEvent(t, client, guildID, "en-US", map[string]any{
		"component_type": discord.ComponentTypeStringSelectMenu,
		"custom_id":      customIDLocaleSelect,
		"values":         []string{"en-US"},
	})
	origRespond := evSel.Respond
	evSel.Respond = func(rt discord.InteractionResponseType, data discord.InteractionResponseData, opts ...rest.RequestOpt) error {
		mu.Lock()
		if rt == discord.InteractionResponseTypeDeferredUpdateMessage {
			eventsLog = append(eventsLog, "defer_update")
		} else {
			eventsLog = append(eventsLog, "other_respond")
		}
		mu.Unlock()
		return origRespond(rt, data, opts...)
	}
	if err := handleLocaleSelect(c, evSel); err != nil {
		t.Fatalf("handleLocaleSelect(en-US) failed: %v", err)
	}
	mu.Lock()
	gotLog := slices.Clone(eventsLog)
	gotPatch := patchedBody
	mu.Unlock()
	if !slices.Equal(gotLog, []string{"defer_update", "hook", "patch_original"}) {
		t.Fatalf("expected defer_update -> hook -> patch_original order, got %v", gotLog)
	}
	_ = gdb.First(&g, "id = ?", guildID)
	if g.LocaleOverride != discord.LocaleEnglishUS {
		t.Fatalf("expected LocaleOverride persisted as %q, got %q", discord.LocaleEnglishUS, g.LocaleOverride)
	}
	if !strings.Contains(gotPatch, `"value":"en-US","default":true`) {
		t.Fatalf("expected patched response to mark en-US as default:true, got %q", gotPatch)
	}

	// 3. Patch failure after defer sends ephemeral followup without returning error to overwrite screen.
	mu.Lock()
	eventsLog = nil
	failPatch = true
	mu.Unlock()
	evSelFail, _, _ := newTestComponentEvent(t, client, guildID, "en-US", map[string]any{
		"component_type": discord.ComponentTypeStringSelectMenu,
		"custom_id":      customIDLocaleSelect,
		"values":         []string{"ja"},
	})
	if err := handleLocaleSelect(c, evSelFail); err != nil {
		t.Fatalf("expected nil error on post-defer patch failure (handled via followup), got %v", err)
	}
	mu.Lock()
	gotFailLog := slices.Clone(eventsLog)
	gotFollowup := followupBody
	mu.Unlock()
	if !slices.Equal(gotFailLog, []string{"hook", "patch_original", "followup"}) {
		t.Fatalf("expected hook -> patch_original -> followup on patch failure, got %v", gotFailLog)
	}
	if !strings.Contains(gotFollowup, "updating the settings screen failed") {
		t.Fatalf("expected refresh_failed followup message, got %q", gotFollowup)
	}

	// 4. Invalid locale responds immediately as ephemeral CreateMessage without defer.
	evBad, rtBad, rdBad := newTestComponentEvent(t, client, guildID, "ja", map[string]any{
		"component_type": discord.ComponentTypeStringSelectMenu,
		"custom_id":      customIDLocaleSelect,
		"values":         []string{"bad-loc"},
	})
	if err := handleLocaleSelect(c, evBad); err != nil {
		t.Fatalf("handleLocaleSelect(invalid) failed: %v", err)
	}
	mc, ok := (*rdBad).(discord.MessageCreate)
	if *rtBad != discord.InteractionResponseTypeCreateMessage || !ok || !mc.Flags.Has(discord.MessageFlagEphemeral) {
		t.Fatalf("expected immediate ephemeral CreateMessage for invalid locale, got rt=%v data=%T", *rtBad, *rdBad)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func registerQueryCounter(t testing.TB, gdb *gorm.DB) *atomic.Int64 {
	t.Helper()
	var count atomic.Int64
	if err := gdb.Callback().Query().Before("gorm:query").Register("test:count_queries", func(_ *gorm.DB) {
		count.Add(1)
	}); err != nil {
		t.Fatalf("failed to register query counter callback: %v", err)
	}
	return &count
}

func setupDelegatedSettingsFixture(t testing.TB, totalRoles, memberRoleCount int) (
	*components.Components,
	*gorm.DB,
	*bot.Client,
	snowflake.ID,
	snowflake.ID,
	[]snowflake.ID,
) {
	t.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}

	c, gdb := setupTestComponent(t)
	guildID := snowflake.ID(92001)
	userID := snowflake.ID(223456)

	client := &bot.Client{
		Caches: cache.New(cache.WithCaches(cache.FlagsAll)),
	}
	client.Caches.AddGuild(discord.CacheGuild{
		Guild: discord.Guild{
			ID:              guildID,
			Name:            "BenchGuild",
			PreferredLocale: "en-US",
		},
	})
	client.Caches.AddRole(discord.Role{
		ID:       guildID,
		GuildID:  guildID,
		Name:     "@everyone",
		Position: 0,
	})

	memberRoleIDs := make([]snowflake.ID, 0, memberRoleCount)
	for i := 1; i <= totalRoles; i++ {
		roleID := snowflake.ID(93000 + i)
		client.Caches.AddRole(discord.Role{
			ID:       roleID,
			GuildID:  guildID,
			Name:     fmt.Sprintf("role-%d", i),
			Position: i,
		})
		if i <= memberRoleCount {
			memberRoleIDs = append(memberRoleIDs, roleID)
		}
	}

	var upMsgPerm permissions.Permission
	upMsgPerm.Set("setting.up.message", true)
	grantedRoleID := memberRoleIDs[len(memberRoleIDs)-1]

	if err := gdb.Create(&models.Guild{
		ID:          guildID,
		Name:        "BenchGuild",
		Permissions: map[snowflake.ID]permissions.Permission{grantedRoleID: upMsgPerm},
	}).Error; err != nil {
		t.Fatalf("create guild failed: %v", err)
	}
	if err := gdb.Create(&models.Member{
		GuildID:    guildID,
		UserID:     userID,
		Permission: permissions.Permission{},
	}).Error; err != nil {
		t.Fatalf("create member failed: %v", err)
	}

	return c, gdb, client, guildID, userID, memberRoleIDs
}

func newDelegatedSettingsCommandEvent(
	t testing.TB,
	client *bot.Client,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
) (*events.ApplicationCommandInteractionCreate, *discord.InteractionResponseType, *discord.InteractionResponseData) {
	t.Helper()
	roleStrs := make([]string, len(roleIDs))
	for i, id := range roleIDs {
		roleStrs[i] = id.String()
	}
	payload := map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "settings-token",
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": userID.String(), "username": "delegated"},
			"roles":       roleStrs,
			"permissions": "0",
		},
		"data": map[string]any{
			"id":   "111",
			"name": "settings",
			"type": discord.ApplicationCommandTypeSlash,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal command interaction: %v", err)
	}
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(raw, &aci); err != nil {
		t.Fatalf("unmarshal command interaction: %v", err)
	}
	var rt discord.InteractionResponseType
	var rd discord.InteractionResponseData
	ev := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			rt = respType
			rd = data
			return nil
		},
	}
	return ev, &rt, &rd
}

func newDelegatedTabSwitchEvent(
	t testing.TB,
	client *bot.Client,
	guildID, userID snowflake.ID,
	roleIDs []snowflake.ID,
	customID string,
) (*events.ComponentInteractionCreate, *discord.InteractionResponseType, *discord.InteractionResponseData) {
	t.Helper()
	roleStrs := make([]string, len(roleIDs))
	for i, id := range roleIDs {
		roleStrs[i] = id.String()
	}
	payload := map[string]any{
		"type":           discord.InteractionTypeComponent,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "tab-token",
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": userID.String(), "username": "delegated"},
			"roles":       roleStrs,
			"permissions": "0",
		},
		"message": map[string]any{"id": "777001", "channel_id": "555001", "content": ""},
		"data": map[string]any{
			"component_type": discord.ComponentTypeButton,
			"custom_id":      customID,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal component interaction: %v", err)
	}
	var ci discord.ComponentInteraction
	if err := json.Unmarshal(raw, &ci); err != nil {
		t.Fatalf("unmarshal component interaction: %v", err)
	}
	var rt discord.InteractionResponseType
	var rd discord.InteractionResponseData
	ev := &events.ComponentInteractionCreate{
		GenericEvent:         events.NewGenericEvent(client, 0, 0),
		ComponentInteraction: ci,
		Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			rt = respType
			rd = data
			return nil
		},
	}
	return ev, &rt, &rd
}

func TestSettingsPermission_QueryCountRegression(t *testing.T) {
	c, gdb, client, guildID, userID, memberRoleIDs := setupDelegatedSettingsFixture(t, 100, 5)

	var total, guilds, members atomic.Int64
	if err := gdb.Callback().Query().Before("gorm:query").Register("test:settings_query_regression", func(db *gorm.DB) {
		total.Add(1)
		if db.Statement != nil {
			switch db.Statement.Table {
			case "guilds":
				guilds.Add(1)
			case "members":
				members.Add(1)
			}
		}
	}); err != nil {
		t.Fatalf("failed to register query counter: %v", err)
	}

	// 1. Opening /settings for a delegated user holding only setting.up.message
	//    must execute at most 2 SQL queries (1 guilds, 1 members) and select the up tab.
	total.Store(0)
	guilds.Store(0)
	members.Store(0)

	cmdEv, cmdRT, cmdRD := newDelegatedSettingsCommandEvent(t, client, guildID, userID, memberRoleIDs)
	if err := handleSettingsCommand(c, cmdEv); err != nil {
		t.Fatalf("handleSettingsCommand returned error: %v", err)
	}
	if *cmdRT != discord.InteractionResponseTypeCreateMessage {
		t.Fatalf("expected CreateMessage response, got %v", *cmdRT)
	}
	rawCmdResp, err := json.Marshal(*cmdRD)
	if err != nil {
		t.Fatalf("marshal settings response: %v", err)
	}
	if !strings.Contains(string(rawCmdResp), customIDUpMessageOpen) {
		t.Fatalf("expected initial tab to be 'up' (containing %q), got %s", customIDUpMessageOpen, string(rawCmdResp))
	}
	if total.Load() > 2 || guilds.Load() > 1 || members.Load() > 1 {
		t.Fatalf("expected /settings to execute at most 2 SQL queries (1 guilds, 1 members), got total=%d guilds=%d members=%d",
			total.Load(), guilds.Load(), members.Load())
	}

	// 2. Switching tabs for the same delegated user must execute at most 2 SQL queries
	//    (1 guilds, 1 members) and update the message.
	total.Store(0)
	guilds.Store(0)
	members.Store(0)

	tabEv, tabRT, tabRD := newDelegatedTabSwitchEvent(t, client, guildID, userID, memberRoleIDs, customIDTabBump)
	if err := handleTabSwitch(settingTabBump)(c, tabEv); err != nil {
		t.Fatalf("handleTabSwitch returned error: %v", err)
	}
	if *tabRT != discord.InteractionResponseTypeUpdateMessage {
		t.Fatalf("expected UpdateMessage response on tab switch, got %v", *tabRT)
	}
	rawTabResp, err := json.Marshal(*tabRD)
	if err != nil {
		t.Fatalf("marshal tab switch response: %v", err)
	}
	if !strings.Contains(string(rawTabResp), customIDBumpMessageOpen) {
		t.Fatalf("expected bump tab response (containing %q), got %s", customIDBumpMessageOpen, string(rawTabResp))
	}
	if total.Load() > 2 || guilds.Load() > 1 || members.Load() > 1 {
		t.Fatalf("expected tab switch to execute at most 2 SQL queries (1 guilds, 1 members), got total=%d guilds=%d members=%d",
			total.Load(), guilds.Load(), members.Load())
	}

	// 3. Guild manager with PermissionManageGuild and explicit member denial on setting.view
	//    must still be allowed access and select the first permitted tab (general).
	adminUserID := snowflake.ID(223999)
	var partialDeny permissions.Permission
	partialDeny.Set("setting.view", false)
	if err := gdb.Create(&models.Member{
		GuildID:    guildID,
		UserID:     adminUserID,
		Permission: partialDeny,
	}).Error; err != nil {
		t.Fatalf("create partially denied manager failed: %v", err)
	}

	total.Store(0)
	guilds.Store(0)
	members.Store(0)

	adminPayload := map[string]any{
		"type":           discord.InteractionTypeApplicationCommand,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "admin-partial-deny-token",
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": adminUserID.String(), "username": "manager"},
			"permissions": strconv.FormatInt(int64(discord.PermissionManageGuild), 10),
		},
		"data": map[string]any{
			"id":   "111",
			"name": "settings",
			"type": discord.ApplicationCommandTypeSlash,
		},
	}
	rawAdmin, err := json.Marshal(adminPayload)
	if err != nil {
		t.Fatalf("marshal admin command interaction: %v", err)
	}
	var adminACI discord.ApplicationCommandInteraction
	if err := json.Unmarshal(rawAdmin, &adminACI); err != nil {
		t.Fatalf("unmarshal admin command interaction: %v", err)
	}
	var adminRT discord.InteractionResponseType
	var adminRD discord.InteractionResponseData
	adminEv := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: adminACI,
		Respond: func(respType discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			adminRT = respType
			adminRD = data
			return nil
		},
	}
	if err := handleSettingsCommand(c, adminEv); err != nil {
		t.Fatalf("handleSettingsCommand for partially denied manager failed: %v", err)
	}
	if adminRT != discord.InteractionResponseTypeCreateMessage {
		t.Fatalf("expected CreateMessage for partially denied manager, got %v", adminRT)
	}
	rawAdminResp, err := json.Marshal(adminRD)
	if err != nil {
		t.Fatalf("marshal admin response: %v", err)
	}
	if !strings.Contains(string(rawAdminResp), customIDLocaleSelect) {
		t.Fatalf("expected general tab for partially denied manager (containing %q), got %s", customIDLocaleSelect, string(rawAdminResp))
	}
	if total.Load() > 2 || guilds.Load() > 1 || members.Load() > 1 {
		t.Fatalf("expected manager /settings to execute at most 2 SQL queries (1 guilds, 1 members), got total=%d guilds=%d members=%d",
			total.Load(), guilds.Load(), members.Load())
	}
}

func BenchmarkSettingsPermission(b *testing.B) {
	c, gdb, client, guildID, userID, memberRoleIDs := setupDelegatedSettingsFixture(b, 100, 5)
	queryCount := registerQueryCounter(b, gdb)

	b.Run("OpenSettings", func(b *testing.B) {
		ev, _, _ := newDelegatedSettingsCommandEvent(b, client, guildID, userID, memberRoleIDs)
		queryCount.Store(0)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if err := handleSettingsCommand(c, ev); err != nil {
				b.Fatalf("handleSettingsCommand failed: %v", err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(queryCount.Load())/float64(b.N), "queries/op")
	})

	b.Run("TabSwitch", func(b *testing.B) {
		ev, _, _ := newDelegatedTabSwitchEvent(b, client, guildID, userID, memberRoleIDs, customIDTabUp)
		tabHandler := handleTabSwitch(settingTabUp)
		queryCount.Store(0)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if err := tabHandler(c, ev); err != nil {
				b.Fatalf("handleTabSwitch failed: %v", err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(queryCount.Load())/float64(b.N), "queries/op")
	})
}
