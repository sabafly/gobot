package bet

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"

	currencyCmd "github.com/sabafly/gobot/bot/commands/currency"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
)

// BenchmarkSettlementCredits compares legacy per-user AddCurrencyTx loops against batched SettleSession
// for N=50 and N=200 credited participants, reporting both latency and SQL query counts.
func BenchmarkSettlementCredits(b *testing.B) {
	for _, n := range []int{50, 200} {
		b.Run(fmt.Sprintf("Before_Sequential_N%d", n), func(b *testing.B) {
			db, counter := setupCountingTestDB(b)
			guildID := snowflake.ID(9100)
			season := models.CurrencySeason{ID: uuid.New(), GuildID: guildID, Name: "Bench", IsActive: true}
			if err := db.Create(&season).Error; err != nil {
				b.Fatalf("create season: %v", err)
			}

			userIDs := make([]snowflake.ID, n)
			users := make([]models.User, n)
			currencies := make([]models.Currency, n)
			for i := range n {
				uid := snowflake.ID(30000 + i)
				userIDs[i] = uid
				users[i] = models.User{ID: uid, DMEnabled: true}
				currencies[i] = models.Currency{UserID: uid, GuildID: guildID, Points: 500}
			}
			if err := db.Create(&users).Error; err != nil {
				b.Fatalf("seed users: %v", err)
			}
			if err := db.Create(&currencies).Error; err != nil {
				b.Fatalf("seed currencies: %v", err)
			}

			var totalQueries int64
			b.ResetTimer()
			for range b.N {
				counter.reset()
				err := db.Transaction(func(tx *gorm.DB) error {
					for _, uid := range userIDs {
						if err := currencyCmd.AddCurrencyTx(tx, uid, guildID, 100); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil {
					b.Fatalf("sequential AddCurrencyTx: %v", err)
				}
				totalQueries += int64(len(counter.snapshot()))
			}
			b.StopTimer()
			b.ReportMetric(float64(totalQueries)/float64(b.N), "queries/op")
		})

		b.Run(fmt.Sprintf("After_Batched_N%d", n), func(b *testing.B) {
			db, counter := setupCountingTestDB(b)
			guildID := snowflake.ID(9100)
			season := models.CurrencySeason{ID: uuid.New(), GuildID: guildID, Name: "Bench", IsActive: true}
			if err := db.Create(&season).Error; err != nil {
				b.Fatalf("create season: %v", err)
			}

			credits := make([]currencyCmd.CurrencyCredit, n)
			users := make([]models.User, n)
			currencies := make([]models.Currency, n)
			for i := range n {
				uid := snowflake.ID(30000 + i)
				credits[i] = currencyCmd.CurrencyCredit{UserID: uid, Amount: 100}
				users[i] = models.User{ID: uid, DMEnabled: true}
				currencies[i] = models.Currency{UserID: uid, GuildID: guildID, Points: 500}
			}
			if err := db.Create(&users).Error; err != nil {
				b.Fatalf("seed users: %v", err)
			}
			if err := db.Create(&currencies).Error; err != nil {
				b.Fatalf("seed currencies: %v", err)
			}

			var totalQueries int64
			b.ResetTimer()
			for range b.N {
				counter.reset()
				err := db.Transaction(func(tx *gorm.DB) error {
					return currencyCmd.AddCurrencyBatchTx(tx, guildID, credits)
				})
				if err != nil {
					b.Fatalf("batched AddCurrencyBatchTx: %v", err)
				}
				totalQueries += int64(len(counter.snapshot()))
			}
			b.StopTimer()
			b.ReportMetric(float64(totalQueries)/float64(b.N), "queries/op")
		})
	}
}

// BenchmarkSettlementDMs compares legacy sequential per-user DB lookups + sequential REST DMs
// against batched DB lookup + bounded concurrent sendSettlementDMs for N=50 and N=200 participants.
func BenchmarkSettlementDMs(b *testing.B) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		b.Fatalf("failed to load locales: %v", err)
	}

	const mockRESTDelay = 500 * time.Microsecond

	for _, n := range []int{50, 200} {
		userIDs := make([]snowflake.ID, n)
		users := make([]models.User, n)
		for i := range n {
			uid := snowflake.ID(40000 + i)
			userIDs[i] = uid
			users[i] = models.User{ID: uid, DMEnabled: true}
		}
		session := models.BetSession{
			ID:     uuid.New(),
			Mode:   models.BetModePoll,
			Title:  "Benchmark DM Delivery",
			Locale: string(discord.LocaleEnglishUS),
		}
		res := buildTestSettlementResult(userIDs)

		b.Run(fmt.Sprintf("Before_Sequential_N%d", n), func(b *testing.B) {
			db, counter := setupCountingTestDB(b)
			if err := db.Create(&users).Error; err != nil {
				b.Fatalf("seed users: %v", err)
			}
			rt := newMockDMRoundTripper(mockRESTDelay, nil)
			client := newMockDMClient(rt)

			var totalQueries int64
			b.ResetTimer()
			for range b.N {
				counter.reset()
				for _, uid := range res.OrderedUserIDs {
					var u models.User
					if err := db.First(&u, "id = ?", uid).Error; err != nil {
						b.Fatalf("query user: %v", err)
					}
					if _, err := u.SendDM(client, discord.MessageCreate{}); err != nil {
						b.Fatalf("SendDM: %v", err)
					}
				}
				totalQueries += int64(len(counter.snapshot()))
			}
			b.StopTimer()
			b.ReportMetric(float64(totalQueries)/float64(b.N), "queries/op")
		})

		b.Run(fmt.Sprintf("After_Parallel_N%d", n), func(b *testing.B) {
			db, counter := setupCountingTestDB(b)
			if err := db.Create(&users).Error; err != nil {
				b.Fatalf("seed users: %v", err)
			}
			rt := newMockDMRoundTripper(mockRESTDelay, nil)
			client := newMockDMClient(rt)

			var totalQueries int64
			b.ResetTimer()
			for range b.N {
				counter.reset()
				sendSettlementDMs(db, client, session, res, "Coins")
				totalQueries += int64(len(counter.snapshot()))
			}
			b.StopTimer()
			b.ReportMetric(float64(totalQueries)/float64(b.N), "queries/op")
		})
	}
}
