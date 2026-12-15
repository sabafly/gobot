package components_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
)

func TestUserCreate_ConcurrentSameUser(t *testing.T) {
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})

	if err := createSQLiteTable(gdb, &models.User{}); err != nil {
		t.Fatalf("failed to create users table: %v", err)
	}

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	u := discord.User{
		ID:       snowflake.ID(500),
		Username: "tester",
	}

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got, err := c.UserCreate(context.Background(), u)
			if err != nil {
				errCh <- err
				return
			}
			if got == nil || got.ID != u.ID {
				errCh <- fmt.Errorf("unexpected user result: %+v", got)
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent UserCreate failed: %v", err)
	}

	var count int64
	if err := gdb.Model(&models.User{}).Where("id = ?", u.ID).Count(&count).Error; err != nil {
		t.Fatalf("failed to count users: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 user row, got %d", count)
	}
}
