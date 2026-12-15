package database

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/database/models"
)

func TestCurrencyAndFXCascadeConstraints(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}

	cases := []struct {
		name  string
		model any
		rels  []string
	}{
		{name: "Currency", model: &models.Currency{}, rels: []string{"User", "Guild"}},
		{name: "CurrencyConfig", model: &models.CurrencyConfig{}, rels: []string{"Guild"}},
		{name: "FXPosition", model: &models.FXPosition{}, rels: []string{"User", "Guild"}},
		{name: "FXOrder", model: &models.FXOrder{}, rels: []string{"User", "Guild"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmt := &gorm.Statement{DB: db}
			if err := stmt.Parse(tc.model); err != nil {
				t.Fatalf("parse schema for %s: %v", tc.name, err)
			}
			for _, relName := range tc.rels {
				rel, ok := stmt.Schema.Relationships.Relations[relName]
				if !ok {
					t.Fatalf("%s missing relationship %q", tc.name, relName)
				}
				constraint := rel.ParseConstraint()
				if constraint == nil {
					t.Fatalf("%s.%s has nil foreign key constraint", tc.name, relName)
				}
				if constraint.OnDelete != "CASCADE" {
					t.Errorf("%s.%s OnDelete = %q, want %q", tc.name, relName, constraint.OnDelete, "CASCADE")
				}
			}
		})
	}
}

func TestQuoteSQLIdent(t *testing.T) {
	if got, err := QuoteSQLIdent("guilds"); err != nil || got != "`guilds`" {
		t.Fatalf("QuoteSQLIdent(guilds) = (%q, %v), want (`guilds`, nil)", got, err)
	}
	if got, err := QuoteSQLIdent("a`b"); err != nil || got != "`a``b`" {
		t.Fatalf("QuoteSQLIdent(a`b) = (%q, %v), want (`a``b`, nil)", got, err)
	}
	if _, err := QuoteSQLIdent(""); err == nil {
		t.Fatal("expected error for empty identifier")
	}
	if _, err := QuoteSQLIdent("bad\x00ident"); err == nil {
		t.Fatal("expected error for identifier containing NUL byte")
	}
}
