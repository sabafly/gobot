package database

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"gorm.io/driver/mysql"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/database/models"
)

type noopDryRunConnPool struct{}

func (noopDryRunConnPool) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, nil
}

func (noopDryRunConnPool) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, nil
}

func (noopDryRunConnPool) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, nil
}

func (noopDryRunConnPool) QueryRowContext(context.Context, string, ...any) *sql.Row {
	return nil
}

func TestLockForUpdate_SQLiteAndMySQLDialects(t *testing.T) {
	t.Run("sqlite_omits_for_update", func(t *testing.T) {
		db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{DryRun: true})
		if err != nil {
			t.Fatalf("open sqlite dry-run: %v", err)
		}
		var guild models.Guild
		stmt := LockForUpdate(db).Where("id = ?", 123).First(&guild).Statement
		sqlStr := stmt.SQL.String()
		if strings.Contains(strings.ToUpper(sqlStr), "FOR UPDATE") {
			t.Fatalf("expected sqlite query to omit FOR UPDATE, got: %s", sqlStr)
		}
	})

	t.Run("mysql_emits_for_update", func(t *testing.T) {
		db, err := gorm.Open(mysql.New(mysql.Config{
			Conn:                      noopDryRunConnPool{},
			SkipInitializeWithVersion: true,
		}), &gorm.Config{DryRun: true})
		if err != nil {
			t.Fatalf("open mysql dry-run: %v", err)
		}
		var guild models.Guild
		stmt := LockForUpdate(db).Where("id = ?", 123).First(&guild).Statement
		sqlStr := stmt.SQL.String()
		if !strings.Contains(strings.ToUpper(sqlStr), "FOR UPDATE") {
			t.Fatalf("expected mysql query to contain FOR UPDATE, got: %s", sqlStr)
		}
	})
}
