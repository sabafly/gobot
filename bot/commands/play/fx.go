package play

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/sabafly/gobot/bot/commands/currency"
	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
)

var (
	fx_sessions = database.NewMemoryValues[uuid.UUID, *FXSession](time.Minute * 15)
)

type FXSession struct {
	ID               uuid.UUID
	UserID           snowflake.ID
	GuildID          snowflake.ID
	SelectedSymbol   string
	SelectedMargin   int64
	SelectedLeverage int // index of fxLeverages
	ActivePositionID *uuid.UUID
}

func (s *FXSession) OnDelete() error {
	return nil
}

var (
	fxSymbols = []string{
		"USD_JPY", "EUR_JPY", "GBP_JPY", "AUD_JPY", "NZD_JPY", "CAD_JPY", "CHF_JPY",
		"BTC_JPY", "ETH_JPY", "BCH_JPY", "LTC_JPY", "XRP_JPY",
	}
	fxLeverages = []LeverageOption{
		{Leverage: 1, MinRatio: 0, MarginCallRatio: 50.0, LiquidationRatio: 20.0},
		{Leverage: 25, MinRatio: 0.05, MarginCallRatio: 50.0, LiquidationRatio: 20.0},
		{Leverage: 50, MinRatio: 0.1, MarginCallRatio: 50.0, LiquidationRatio: 20.0},
		{Leverage: 150, MinRatio: 0.15, MarginCallRatio: 50.0, LiquidationRatio: 30.0},
		{Leverage: 1000, MinRatio: 0.85, MarginCallRatio: 80.0, LiquidationRatio: 50.0},
	}
)

type LeverageOption struct {
	Leverage         int     // レバレッジ倍率
	MinRatio         float64 // 総所持ポイントに対する証拠金の比率の最小値
	MarginCallRatio  float64 // 追証ライン (%)
	LiquidationRatio float64 // ロスカットライン (%)
}

func getLeverageOption(leverage int) LeverageOption {
	for _, opt := range fxLeverages {
		if opt.Leverage == leverage {
			return opt
		}
	}
	return LeverageOption{Leverage: leverage, MarginCallRatio: 50.0, LiquidationRatio: 20.0}
}

type TickerResponse struct {
	Status       int          `json:"status"`
	ResponseTime string       `json:"responsetime"`
	Data         []TickerData `json:"data"`
}

type TickerData struct {
	Symbol    string `json:"symbol"`
	Ask       string `json:"ask"`
	Bid       string `json:"bid"`
	Timestamp string `json:"timestamp"`
	Status    string `json:"status"`
}

func (t *TickerResponse) GetSymbolData(symbol string) (TickerData, bool) {
	for _, d := range t.Data {
		if d.Symbol == symbol {
			return d, true
		}
	}
	return TickerData{}, false
}

var (
	tickerCache   *TickerResponse
	lastFetchTime time.Time
	tickerCacheMu sync.Mutex

	fxTickerCacheTTL   = 3 * time.Second
	fxTickerHTTPClient = &http.Client{Timeout: 5 * time.Second}
	fxForexTickerURL   = "https://forex-api.coin.z.com/public/v1/ticker"
	fxCryptoTickerURL  = "https://api.coin.z.com/public/v1/ticker"
)

const defaultFXReconcileInterval = 60 * time.Second

type fxWorkGate struct {
	active            atomic.Bool
	gen               atomic.Uint64
	lastScanUnixNano  atomic.Int64
	reconcileInterval time.Duration
	now               func() time.Time
}

func newFXWorkGate(reconcileInterval time.Duration) *fxWorkGate {
	g := &fxWorkGate{
		reconcileInterval: reconcileInterval,
		now:               time.Now,
	}
	// Start active so pre-existing database rows are scanned on the first tick.
	g.active.Store(true)
	return g
}

func (g *fxWorkGate) nowTime() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *fxWorkGate) notify() {
	g.gen.Add(1)
	g.active.Store(true)
}

func (g *fxWorkGate) beginTick() (uint64, bool) {
	if !g.active.Load() {
		last := g.lastScanUnixNano.Load()
		if last != 0 && g.reconcileInterval > 0 && g.nowTime().UnixNano()-last < g.reconcileInterval.Nanoseconds() {
			return 0, false
		}
	}
	return g.gen.Load(), true
}

func (g *fxWorkGate) finishScan(startGen uint64, hasWork bool) {
	g.lastScanUnixNano.Store(g.nowTime().UnixNano())
	if hasWork {
		g.active.Store(true)
		return
	}
	if g.gen.Load() != startGen {
		g.active.Store(true)
		return
	}
	g.active.Store(false)
	// Re-check generation after clearing active so a concurrent notify() cannot be lost.
	if g.gen.Load() != startGen {
		g.active.Store(true)
	}
}

var fxSchedulerGate = newFXWorkGate(defaultFXReconcileInterval)

func notifyFXWork() {
	fxSchedulerGate.notify()
}

const (
	fxDMQueueSize   = 256
	fxDMWorkerCount = 4
)

type fxDMJob struct {
	c                *components.Components
	client           *bot.Client
	userID           snowflake.ID
	guildID          snowflake.ID
	defaultGuildName string
	build            func(guildName string) discord.MessageCreate
}

type fxDMDispatcher struct {
	queue chan fxDMJob
	wg    sync.WaitGroup
}

func newFXDMDispatcher(queueSize, workerCount int) *fxDMDispatcher {
	d := &fxDMDispatcher{
		queue: make(chan fxDMJob, queueSize),
	}
	for range workerCount {
		d.wg.Add(1)
		go d.worker()
	}
	return d
}

func (d *fxDMDispatcher) worker() {
	defer d.wg.Done()
	for job := range d.queue {
		d.processJob(job)
	}
}

func (d *fxDMDispatcher) processJob(job fxDMJob) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("recovered from panic in FX DM worker", "user_id", job.userID, "guild_id", job.guildID, "panic", r)
		}
	}()

	var dbUser models.User
	if err := job.c.GormDB().First(&dbUser, "id = ?", job.userID).Error; err != nil {
		dbUser = models.User{
			ID:        job.userID,
			DMEnabled: true,
		}
	}

	guildName := job.defaultGuildName
	if dbGuild, err := database.GetGuild(job.c.GormDB(), job.guildID); err == nil {
		guildName = dbGuild.Name
	}

	msg := job.build(guildName)
	if _, err := dbUser.SendDM(job.client, msg); err != nil {
		slog.Warn("failed to send FX DM", "user_id", job.userID, "guild_id", job.guildID, "error", err)
	}
}

func (d *fxDMDispatcher) enqueue(job fxDMJob) bool {
	select {
	case d.queue <- job:
		return true
	default:
		slog.Warn("FX DM queue full, dropping notification", "user_id", job.userID, "guild_id", job.guildID)
		return false
	}
}

func (d *fxDMDispatcher) closeAndWait() {
	close(d.queue)
	d.wg.Wait()
}

var (
	fxDMDispatcherMu  sync.RWMutex
	fxDMDispatcherVal *fxDMDispatcher
)

func getFXDMDispatcher() *fxDMDispatcher {
	fxDMDispatcherMu.RLock()
	d := fxDMDispatcherVal
	fxDMDispatcherMu.RUnlock()
	if d != nil {
		return d
	}
	fxDMDispatcherMu.Lock()
	defer fxDMDispatcherMu.Unlock()
	if fxDMDispatcherVal == nil {
		fxDMDispatcherVal = newFXDMDispatcher(fxDMQueueSize, fxDMWorkerCount)
	}
	return fxDMDispatcherVal
}

func enqueueFXDM(c *components.Components, client *bot.Client, userID, guildID snowflake.ID, defaultGuildName string, build func(guildName string) discord.MessageCreate) bool {
	if client == nil || client.Rest == nil {
		return false
	}
	return getFXDMDispatcher().enqueue(fxDMJob{
		c:                c,
		client:           client,
		userID:           userID,
		guildID:          guildID,
		defaultGuildName: defaultGuildName,
		build:            build,
	})
}

func fetchSingleTicker(client *http.Client, url string, kind string) (TickerResponse, error) {
	resp, err := client.Get(url)
	if err != nil {
		return TickerResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return TickerResponse{}, fmt.Errorf("unexpected status code for %s: %d", kind, resp.StatusCode)
	}
	var tickerResp TickerResponse
	if err := json.NewDecoder(resp.Body).Decode(&tickerResp); err != nil {
		return TickerResponse{}, err
	}
	return tickerResp, nil
}

var fetchTickerData = fetchTickerDataDefault

func fetchTickerDataDefault() (*TickerResponse, error) {
	tickerCacheMu.Lock()
	// Rate limit: Reuse cached response if last fetch was within fxTickerCacheTTL.
	if tickerCache != nil && time.Since(lastFetchTime) < fxTickerCacheTTL {
		res := tickerCache
		tickerCacheMu.Unlock()
		return res, nil
	}
	tickerCacheMu.Unlock()

	client := fxTickerHTTPClient
	forexURL := fxForexTickerURL
	cryptoURL := fxCryptoTickerURL

	var (
		tickerResp1 TickerResponse
		tickerResp2 TickerResponse
		err1        error
		err2        error
		wg          sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		tickerResp1, err1 = fetchSingleTicker(client, forexURL, "forex")
	}()
	go func() {
		defer wg.Done()
		tickerResp2, err2 = fetchSingleTicker(client, cryptoURL, "crypto")
	}()
	wg.Wait()

	if err1 != nil {
		return nil, err1
	}
	if err2 != nil {
		return nil, err2
	}

	// Combine data preserving exact order (forex followed by crypto).
	combinedData := make([]TickerData, 0, len(tickerResp1.Data)+len(tickerResp2.Data))
	combinedData = append(combinedData, tickerResp1.Data...)
	combinedData = append(combinedData, tickerResp2.Data...)
	combinedResp := &TickerResponse{
		Status:       tickerResp1.Status,
		ResponseTime: tickerResp1.ResponseTime,
		Data:         combinedData,
	}

	tickerCacheMu.Lock()
	tickerCache = combinedResp
	lastFetchTime = time.Now()
	tickerCacheMu.Unlock()

	return combinedResp, nil
}

func getPnL(pos *models.FXPosition, currentPrice float64) float64 {
	initMargin := pos.GetInitialMargin()
	if pos.Direction == models.FXPositionDirectionBuy {
		return float64(initMargin) * float64(pos.Leverage) * ((currentPrice / pos.EntryPrice) - 1.0)
	} else {
		return float64(initMargin) * float64(pos.Leverage) * (1.0 - (currentPrice / pos.EntryPrice))
	}
}

func getLiquidationPrice(pos *models.FXPosition) float64 {
	initMargin := pos.GetInitialMargin()
	opt := getLeverageOption(pos.Leverage)
	targetValuation := float64(initMargin) * (opt.LiquidationRatio / 100.0)
	diff := targetValuation - float64(pos.Margin)

	if pos.Direction == models.FXPositionDirectionBuy {
		return pos.EntryPrice * (1.0 + diff/(float64(initMargin)*float64(pos.Leverage)))
	} else {
		return pos.EntryPrice * (1.0 - diff/(float64(initMargin)*float64(pos.Leverage)))
	}
}

func checkLiquidation(c *components.Components, pos *models.FXPosition, ticker *TickerResponse) (bool, float64, float64, error) {
	symbolData, ok := ticker.GetSymbolData(pos.Symbol)
	if !ok {
		return false, 0, 0, fmt.Errorf("symbol not found in ticker data")
	}

	ask, err := strconv.ParseFloat(symbolData.Ask, 64)
	if err != nil {
		return false, 0, 0, err
	}
	bid, err := strconv.ParseFloat(symbolData.Bid, 64)
	if err != nil {
		return false, 0, 0, err
	}

	var currentPrice float64
	if pos.Direction == models.FXPositionDirectionBuy {
		currentPrice = bid
	} else {
		currentPrice = ask
	}
	pnl := getPnL(pos, currentPrice)

	opt := getLeverageOption(pos.Leverage)
	initMargin := pos.GetInitialMargin()
	ratio := (float64(pos.Margin) + pnl) / float64(initMargin) * 100.0
	if ratio <= opt.LiquidationRatio {
		return true, currentPrice, pnl, nil
	}

	return false, currentPrice, pnl, nil
}

func getFXPositions(c *components.Components, userID snowflake.ID, guildID snowflake.ID) ([]models.FXPosition, error) {
	var positions []models.FXPosition
	err := c.GormDB().Where("user_id = ? AND guild_id = ?", userID, guildID).Find(&positions).Error
	if err != nil {
		return nil, err
	}
	return positions, nil
}

func getFXPositionByID(c *components.Components, id uuid.UUID) (*models.FXPosition, error) {
	var pos models.FXPosition
	err := c.GormDB().Where("id = ?", id).First(&pos).Error
	if err != nil {
		return nil, err
	}
	return &pos, nil
}

func getFXOrders(c *components.Components, userID snowflake.ID, guildID snowflake.ID) ([]models.FXOrder, error) {
	var orders []models.FXOrder
	err := c.GormDB().Where("user_id = ? AND guild_id = ?", userID, guildID).Find(&orders).Error
	if err != nil {
		return nil, err
	}
	return orders, nil
}

func hasMarginCall(c *components.Components, userID snowflake.ID, guildID snowflake.ID) (bool, error) {
	positions, err := getFXPositions(c, userID, guildID)
	if err != nil {
		return false, err
	}
	if len(positions) == 0 {
		return false, nil
	}
	ticker, err := fetchTickerData()
	if err != nil {
		return false, err
	}
	for _, pos := range positions {
		symbolData, ok := ticker.GetSymbolData(pos.Symbol)
		if !ok {
			continue
		}
		ask, _ := strconv.ParseFloat(symbolData.Ask, 64)
		bid, _ := strconv.ParseFloat(symbolData.Bid, 64)
		var currentPrice float64
		if pos.Direction == models.FXPositionDirectionBuy {
			currentPrice = bid
		} else {
			currentPrice = ask
		}
		pnl := getPnL(&pos, currentPrice)
		initMargin := pos.GetInitialMargin()
		ratio := (float64(pos.Margin) + pnl) / float64(initMargin) * 100.0
		opt := getLeverageOption(pos.Leverage)
		if ratio < opt.MarginCallRatio {
			return true, nil
		}
	}
	return false, nil
}

var (
	errFXMaxPositions   = errors.New("fx max positions reached")
	errFXMinRatioMargin = errors.New("fx margin below minimum ratio")
)

func getPointsTxForUpdate(tx *gorm.DB, userID snowflake.ID, guildID snowflake.ID) (int64, error) {
	var userPoint models.Currency
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("user_id = ? AND guild_id = ?", userID, guildID).
		First(&userPoint).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, err
	}
	return userPoint.Points, nil
}

// redirectRefundToMarginCalls distributes the refund of a closed healthy position to other warned positions of the user.
// Returns the remaining refund that should be returned to the user's wallet.
func redirectRefundToMarginCalls(tx *gorm.DB, userID snowflake.ID, guildID snowflake.ID, closedPosID uuid.UUID, refund int64, ticker *TickerResponse) (int64, error) {
	if refund <= 0 {
		return refund, nil
	}

	var otherPositions []models.FXPosition
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("user_id = ? AND guild_id = ? AND id != ?", userID, guildID, closedPosID).
		Find(&otherPositions).Error; err != nil {
		return refund, err
	}

	actualRefund := refund
	for i := range otherPositions {
		other := &otherPositions[i]
		otherSymData, ok := ticker.GetSymbolData(other.Symbol)
		if !ok {
			continue
		}
		otherAsk, _ := strconv.ParseFloat(otherSymData.Ask, 64)
		otherBid, _ := strconv.ParseFloat(otherSymData.Bid, 64)
		var otherPrice float64
		if other.Direction == models.FXPositionDirectionBuy {
			otherPrice = otherBid
		} else {
			otherPrice = otherAsk
		}
		otherPnl := getPnL(other, otherPrice)
		otherInitMargin := other.GetInitialMargin()
		otherRatio := (float64(other.Margin) + otherPnl) / float64(otherInitMargin) * 100.0
		otherOpt := getLeverageOption(other.Leverage)

		if otherRatio < otherOpt.MarginCallRatio {
			// This is a warned position. Calculate how much is needed to clear the margin call.
			needed := int64(math.Ceil(float64(otherInitMargin)*otherOpt.MarginCallRatio/100.0)) - other.Margin - int64(otherPnl)
			if needed > 0 && actualRefund > 0 {
				addAmount := min(actualRefund, needed)
				res := tx.Model(&models.FXPosition{}).
					Where("id = ?", other.ID).
					Updates(map[string]any{
						"margin":               gorm.Expr("margin + ?", addAmount),
						"margin_call_notified": false,
					})
				if res.Error != nil {
					return actualRefund, res.Error
				}
				if res.RowsAffected == 1 {
					other.Margin += addAmount
					other.MarginCallNotified = false
					actualRefund -= addAmount
				}
			}
		}
	}

	return actualRefund, nil
}

func liquidatePosition(c *components.Components, client *bot.Client, pos *models.FXPosition, ticker *TickerResponse, currentPrice float64, pnl float64) error {
	pnlInt := int64(pnl)
	var deficit int64

	type closedInfo struct {
		symbol    string
		direction string
		exitPrice float64
		pnl       int64
		margin    int64
		valuation int64
	}
	var closedPositions []closedInfo
	var liquidatedMargin int64

	err := c.GormDB().Transaction(func(tx *gorm.DB) error {
		closedPositions = nil
		deficit = 0

		var dbPos models.FXPosition
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", pos.ID).
			First(&dbPos).Error; err != nil {
			return err
		}
		liquidatedMargin = dbPos.Margin
		if dbPos.Margin+pnlInt < 0 {
			deficit = -(dbPos.Margin + pnlInt)
		}

		res := tx.Where("id = ?", dbPos.ID).Delete(&models.FXPosition{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}

		if deficit == 0 {
			remaining := dbPos.Margin + pnlInt
			if remaining > 0 {
				if err := currency.AddPointTx(tx, dbPos.UserID, dbPos.GuildID, remaining); err != nil {
					return err
				}
			}
		} else {
			var otherPositions []models.FXPosition
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("user_id = ? AND guild_id = ? AND id != ?", dbPos.UserID, dbPos.GuildID, dbPos.ID).
				Find(&otherPositions).Error; err != nil {
				return err
			}

			for _, other := range otherPositions {
				if deficit <= 0 {
					break
				}

				otherSymData, ok := ticker.GetSymbolData(other.Symbol)
				if !ok {
					continue
				}
				otherAsk, _ := strconv.ParseFloat(otherSymData.Ask, 64)
				otherBid, _ := strconv.ParseFloat(otherSymData.Bid, 64)
				var otherPrice float64
				if other.Direction == models.FXPositionDirectionBuy {
					otherPrice = otherBid
				} else {
					otherPrice = otherAsk
				}
				otherPnl := getPnL(&other, otherPrice)
				otherVal := other.Margin + int64(otherPnl)

				otherRes := tx.Where("id = ?", other.ID).Delete(&models.FXPosition{})
				if otherRes.Error != nil {
					return otherRes.Error
				}
				if otherRes.RowsAffected != 1 {
					continue
				}

				closedPositions = append(closedPositions, closedInfo{
					symbol:    other.Symbol,
					direction: string(other.Direction),
					exitPrice: otherPrice,
					pnl:       int64(otherPnl),
					margin:    other.Margin,
					valuation: otherVal,
				})

				if otherVal > 0 {
					if otherVal >= deficit {
						remaining := otherVal - deficit
						if err := currency.AddPointTx(tx, dbPos.UserID, dbPos.GuildID, remaining); err != nil {
							return err
						}
						deficit = 0
					} else {
						deficit -= otherVal
					}
				}
			}

			if deficit > 0 {
				var userPoint models.Currency
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
					Where("user_id = ? AND guild_id = ?", dbPos.UserID, dbPos.GuildID).
					First(&userPoint).Error; err == nil {
					points := userPoint.Points
					deduct := min(points, deficit)
					if deduct > 0 {
						if err := currency.DeductPointTx(tx, dbPos.UserID, dbPos.GuildID, deduct); err != nil {
							return err
						}
						deficit -= deduct
					}
				}
			}
		}

		return nil
	})
	if err != nil {
		return err
	}
	pos.Margin = liquidatedMargin

	posUserID := pos.UserID
	posGuildID := pos.GuildID
	posSymbol := pos.Symbol
	posMargin := pos.Margin
	enqueueFXDM(c, client, posUserID, posGuildID, "不明なサーバー", func(guildName string) discord.MessageCreate {
		locale := discord.LocaleJapanese
		var detailStr strings.Builder

		if len(closedPositions) > 0 {
			detailStr.WriteString(i18n.TranslateText(locale, "components.play.fx.liquidation_detail_header"))
			for _, cp := range closedPositions {
				detailStr.WriteString(i18n.TranslateText(locale, "components.play.fx.liquidation_detail_item", withCurrency(c, posGuildID, map[string]any{
					"symbol":    strings.Replace(cp.symbol, "_", "/", 1),
					"direction": cp.direction,
					"margin":    cp.margin,
					"exit":      fmt.Sprintf("%.3f", cp.exitPrice),
					"pnl":       fmt.Sprintf("%+d", cp.pnl),
					"val":       cp.valuation,
				})))
			}
		}

		if deficit > 0 {
			detailStr.WriteString(i18n.TranslateText(locale, "components.play.fx.liquidation_detail_deficit", withCurrency(c, posGuildID, map[string]any{
				"deficit": deficit,
			})))
		}

		var refund int64
		if deficit == 0 {
			refund = posMargin + pnlInt
		}
		descKey := "components.play.fx.liquidation_desc"
		templateMap := map[string]any{
			"symbol":  strings.Replace(posSymbol, "_", "/", 1),
			"exit":    fmt.Sprintf("%.3f", currentPrice),
			"pnl":     strconv.FormatInt(-pnlInt, 10),
			"margin":  strconv.FormatInt(posMargin, 10),
			"deficit": strconv.FormatInt(posMargin+pnlInt, 10),
			"refund":  strconv.FormatInt(refund, 10),
		}
		if len(closedPositions) > 0 {
			descKey = "components.play.fx.liquidation_deficit_desc"
			templateMap["deficit"] = strconv.FormatInt(posMargin+pnlInt, 10)
		}

		templateMap["guild"] = guildName
		descText := i18n.TranslateText(locale, descKey, withCurrency(c, posGuildID, templateMap)) + detailStr.String()

		return discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(locale, "components.play.fx.liquidation_title")),
					discord.NewTextDisplay(descText),
				).WithAccentColor(0xE74C3C),
			).BuildCreate()
	})

	return nil
}

func withCurrency(c *components.Components, guildID snowflake.ID, m map[string]any) map[string]any {
	if m == nil {
		m = make(map[string]any)
	}
	cName := currency.GetCurrencyName(c, guildID)
	m["currency_name"] = cName
	m["currency"] = cName
	return m
}

func FXMessage(c *components.Components, session *FXSession, positions []models.FXPosition, ticker *TickerResponse, points int64, locale discord.Locale) []discord.LayoutComponent {
	ctx := i18n.BuildContext()
	cName := currency.GetCurrencyName(c, session.GuildID)
	ctx.WithText("currency_name", cName)
	ctx.WithText("currency", cName)

	var ratesText []string
	for _, sym := range fxSymbols {
		if data, ok := ticker.GetSymbolData(sym); ok {
			ask, _ := strconv.ParseFloat(data.Ask, 64)
			bid, _ := strconv.ParseFloat(data.Bid, 64)
			spread := (ask - bid) * 100.0
			ratesText = append(ratesText, i18n.TranslateText(locale, "components.play.fx.rates_entry", withCurrency(c, session.GuildID, map[string]any{
				"symbol": strings.Replace(sym, "_", "/", 1),
				"bid":    fmt.Sprintf("%.3f", bid),
				"ask":    fmt.Sprintf("%.3f", ask),
				"spread": fmt.Sprintf("%.1f", spread),
			})))
		}
	}
	ctx.WithText("rates_text", strings.Join(ratesText, "\n"))
	ctx.WithText("points", strconv.FormatInt(points, 10))
	ctx.WithCustomID("uuid", session.ID.String())

	var positionOpts []discord.StringSelectMenuOption
	positionOpts = append(positionOpts, discord.StringSelectMenuOption{
		Label:   i18n.TranslateText(locale, "components.play.fx.option_new_order"),
		Value:   "new_order",
		Default: session.ActivePositionID == nil,
	})

	hasMc := false
	var activePos *models.FXPosition

	for _, p := range positions {
		pSymData, ok := ticker.GetSymbolData(p.Symbol)
		var pPrice float64
		if ok {
			pAsk, _ := strconv.ParseFloat(pSymData.Ask, 64)
			pBid, _ := strconv.ParseFloat(pSymData.Bid, 64)
			if p.Direction == models.FXPositionDirectionBuy {
				pPrice = pBid
			} else {
				pPrice = pAsk
			}
		}
		pPnl := getPnL(&p, pPrice)
		pRatio := (float64(p.Margin) + pPnl) / float64(p.GetInitialMargin()) * 100.0
		pOpt := getLeverageOption(p.Leverage)
		if pRatio < pOpt.MarginCallRatio {
			hasMc = true
		}

		pnlSign := ""
		if int64(pPnl) > 0 {
			pnlSign = "+"
		}
		dirStr := "L"
		if p.Direction == models.FXPositionDirectionSell {
			dirStr = "S"
		}
		label := i18n.TranslateText(locale, "components.play.fx.option_pos_item", withCurrency(c, session.GuildID, map[string]any{
			"symbol":    strings.Replace(p.Symbol, "_", "/", 1),
			"direction": dirStr,
			"leverage":  p.Leverage,
			"margin":    strconv.FormatInt(p.Margin, 10),
			"pnl":       fmt.Sprintf("%s%d", pnlSign, int64(pPnl)),
		}))
		positionOpts = append(positionOpts, discord.StringSelectMenuOption{
			Label:   label,
			Value:   p.ID.String(),
			Default: session.ActivePositionID != nil && *session.ActivePositionID == p.ID,
		})

		if session.ActivePositionID != nil && *session.ActivePositionID == p.ID {
			pCopy := p
			activePos = &pCopy
		}
	}

	orders, _ := getFXOrders(c, session.UserID, session.GuildID)
	var activeOrder *models.FXOrder
	for _, o := range orders {
		ordTypeStr := i18n.TranslateText(locale, "components.play.fx.order_type.limit")
		switch o.OrderType {
		case "STOP":
			ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.stop")
		case "MARKET":
			ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.market")
			if ordTypeStr == "" || strings.HasPrefix(ordTypeStr, "components.play.fx.order_type.market") {
				ordTypeStr = "成行"
			}
		case "MARKET_CLOSE":
			ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.market_close")
			if ordTypeStr == "" || strings.HasPrefix(ordTypeStr, "components.play.fx.order_type.market_close") {
				ordTypeStr = "成行決済"
			}
		}
		dirStr := "L"
		if o.Direction == models.FXPositionDirectionSell {
			dirStr = "S"
		}
		ordLabel := i18n.TranslateText(locale, "components.play.fx.option_order_item", withCurrency(c, session.GuildID, map[string]any{
			"type":      ordTypeStr,
			"symbol":    strings.Replace(o.Symbol, "_", "/", 1),
			"direction": dirStr,
			"target":    fmt.Sprintf("%.3f", o.TargetPrice),
			"margin":    o.Margin,
		}))
		positionOpts = append(positionOpts, discord.StringSelectMenuOption{
			Label:   ordLabel,
			Value:   o.ID.String(),
			Default: session.ActivePositionID != nil && *session.ActivePositionID == o.ID,
		})

		if session.ActivePositionID != nil && *session.ActivePositionID == o.ID {
			oCopy := o
			activeOrder = &oCopy
		}
	}

	ctx.WithStringOptions("position_options", positionOpts)

	var symbolOpts []discord.StringSelectMenuOption
	for _, sym := range fxSymbols {
		symbolOpts = append(symbolOpts, discord.StringSelectMenuOption{
			Label:   strings.Replace(sym, "_", "/", 1),
			Value:   sym,
			Default: sym == session.SelectedSymbol,
		})
	}
	ctx.WithStringOptions("symbol_options", symbolOpts)

	var leverageOpts []discord.StringSelectMenuOption
	for i, l := range fxLeverages {
		leverageOpts = append(leverageOpts, discord.StringSelectMenuOption{
			Label:   fmt.Sprintf("%dx レバレッジ", l.Leverage),
			Value:   strconv.Itoa(i),
			Default: i == session.SelectedLeverage,
		})
	}
	ctx.WithStringOptions("leverage_options", leverageOpts)

	restrictionWarning := ""
	if hasMc {
		restrictionWarning = "\n" + i18n.TranslateText(locale, "components.play.fx.trade_restricted_warning")
		ctx.WithDisabled("play:fx_buy:"+session.ID.String(), true)
		ctx.WithDisabled("play:fx_sell:"+session.ID.String(), true)
		ctx.WithDisabled("play:fx_close:"+session.ID.String(), true)
	}
	ctx.WithText("restriction_warning", restrictionWarning)

	if activePos == nil && activeOrder == nil {
		opt := fxLeverages[session.SelectedLeverage]
		formInfo := i18n.TranslateText(locale, "components.play.fx.form_selected", withCurrency(c, session.GuildID, map[string]any{
			"symbol":   strings.Replace(session.SelectedSymbol, "_", "/", 1),
			"margin":   strconv.FormatInt(session.SelectedMargin, 10),
			"leverage": opt.Leverage,
		}))
		ctx.WithText("form_info", formInfo)
		ctx.WithText("btn_input_margin", i18n.TranslateText(locale, "components.play.fx.btn_input_margin", withCurrency(c, session.GuildID, map[string]any{
			"margin": strconv.FormatInt(session.SelectedMargin, 10),
		})))

		return ctx.Translate(i18n.TranslateLayout(locale, "command.play.fx.order_screen"))
	} else if activeOrder != nil {
		ordTypeStr := i18n.TranslateText(locale, "components.play.fx.order_type.limit")
		switch activeOrder.OrderType {
		case "STOP":
			ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.stop")
		case "MARKET":
			ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.market")
			if ordTypeStr == "" || strings.HasPrefix(ordTypeStr, "components.play.fx.order_type.market") {
				ordTypeStr = "成行"
			}
		case "MARKET_CLOSE":
			ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.market_close")
			if ordTypeStr == "" || strings.HasPrefix(ordTypeStr, "components.play.fx.order_type.market_close") {
				ordTypeStr = "成行決済"
			}
		}
		dirEmoji := i18n.TranslateText(locale, "components.play.fx.direction.buy")
		if activeOrder.Direction == models.FXPositionDirectionSell {
			dirEmoji = i18n.TranslateText(locale, "components.play.fx.direction.sell")
		}
		pSymData, _ := ticker.GetSymbolData(activeOrder.Symbol)
		pAsk, _ := strconv.ParseFloat(pSymData.Ask, 64)
		pBid, _ := strconv.ParseFloat(pSymData.Bid, 64)
		var currentPrice float64
		if activeOrder.OrderType == "MARKET_CLOSE" {
			if activeOrder.Direction == models.FXPositionDirectionBuy {
				currentPrice = pBid
			} else {
				currentPrice = pAsk
			}
		} else {
			if activeOrder.Direction == models.FXPositionDirectionBuy {
				currentPrice = pAsk
			} else {
				currentPrice = pBid
			}
		}
		orderDesc := i18n.TranslateText(locale, "components.play.fx.active_order_desc", withCurrency(c, session.GuildID, map[string]any{
			"symbol":     strings.Replace(activeOrder.Symbol, "_", "/", 1),
			"type":       ordTypeStr,
			"order_type": activeOrder.OrderType,
			"direction":  dirEmoji,
			"target":     fmt.Sprintf("%.3f", activeOrder.TargetPrice),
			"current":    fmt.Sprintf("%.3f", currentPrice),
			"leverage":   activeOrder.Leverage,
			"margin":     strconv.FormatInt(activeOrder.Margin, 10),
		}))
		var ordInfoBuilder strings.Builder
		ordInfoBuilder.WriteString(i18n.TranslateText(locale, "components.play.fx.active_order_title"))
		ordInfoBuilder.WriteString("\n" + orderDesc)
		ctx.WithText("order_info", ordInfoBuilder.String())

		return ctx.Translate(i18n.TranslateLayout(locale, "command.play.fx.order_detail_screen"))
	} else {
		pSymData, _ := ticker.GetSymbolData(activePos.Symbol)
		pAsk, _ := strconv.ParseFloat(pSymData.Ask, 64)
		pBid, _ := strconv.ParseFloat(pSymData.Bid, 64)
		var currentPrice float64
		if activePos.Direction == models.FXPositionDirectionBuy {
			currentPrice = pBid
		} else {
			currentPrice = pAsk
		}
		pPnl := getPnL(activePos, currentPrice)
		pnlInt := int64(pPnl)
		pnlStr := fmt.Sprintf("%+d", pnlInt)
		if pnlInt == 0 {
			pnlStr = "0"
		}

		dirEmoji := i18n.TranslateText(locale, "components.play.fx.direction.buy")
		if activePos.Direction == models.FXPositionDirectionSell {
			dirEmoji = i18n.TranslateText(locale, "components.play.fx.direction.sell")
		}

		initMargin := activePos.GetInitialMargin()
		ratio := (float64(activePos.Margin) + pPnl) / float64(initMargin) * 100.0
		ratioText := fmt.Sprintf("%.1f%%", ratio)
		liqPrice := getLiquidationPrice(activePos)
		activeOpt := getLeverageOption(activePos.Leverage)

		tpText := "N/A"
		if activePos.TakeProfitPrice != nil {
			tpText = fmt.Sprintf("%.3f", *activePos.TakeProfitPrice)
		}
		slText := "N/A"
		if activePos.StopLossPrice != nil {
			slText = fmt.Sprintf("%.3f", *activePos.StopLossPrice)
		}

		posDesc := i18n.TranslateText(locale, "components.play.fx.active_position_desc", withCurrency(c, session.GuildID, map[string]any{
			"symbol":    strings.Replace(activePos.Symbol, "_", "/", 1),
			"direction": dirEmoji,
			"leverage":  activePos.Leverage,
			"margin":    strconv.FormatInt(activePos.Margin, 10),
			"init":      strconv.FormatInt(initMargin, 10),
			"size":      strconv.FormatInt(initMargin*int64(activePos.Leverage), 10),
			"entry":     fmt.Sprintf("%.3f", activePos.EntryPrice),
			"current":   fmt.Sprintf("%.3f", currentPrice),
			"liq":       fmt.Sprintf("%.3f", liqPrice),
			"pnl":       pnlStr,
			"ratio":     ratioText,
			"mc_line":   fmt.Sprintf("%.1f%%", activeOpt.MarginCallRatio),
			"liq_line":  fmt.Sprintf("%.1f%%", activeOpt.LiquidationRatio),
			"tp":        tpText,
			"sl":        slText,
		}))

		var posInfoBuilder strings.Builder
		totalPos := len(positions)
		currentIndex := 1
		for idx, p := range positions {
			if p.ID == activePos.ID {
				currentIndex = idx + 1
				break
			}
		}

		posInfoBuilder.WriteString(i18n.TranslateText(locale, "components.play.fx.active_position_title", withCurrency(c, session.GuildID, map[string]any{
			"current": currentIndex,
			"total":   totalPos,
		})))
		posInfoBuilder.WriteString("\n" + posDesc)

		if ratio < activeOpt.MarginCallRatio {
			posInfoBuilder.WriteString("\n\n" + i18n.TranslateText(locale, "components.play.fx.margin_call_warning", withCurrency(c, session.GuildID, map[string]any{
				"mc_line": fmt.Sprintf("%.1f%%", activeOpt.MarginCallRatio),
			})))
		}
		ctx.WithText("position_info", posInfoBuilder.String())

		return ctx.Translate(i18n.TranslateLayout(locale, "command.play.fx.position_screen"))
	}
}

func FXPrecondition(event *events.ComponentInteractionCreate) (*FXSession, errors.Error) {
	args := strings.Split(event.Data.CustomID(), ":")
	if len(args) < 3 {
		return nil, errors.NewError(fmt.Errorf("invalid custom ID"))
	}
	id, err := uuid.Parse(args[2])
	if err != nil {
		return nil, errors.NewError(err)
	}
	sessionPtr, ok := fx_sessions.Get(id)
	if !ok {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_session_expired")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil, nil
	}
	sessionCopy := *sessionPtr
	session := &sessionCopy
	if session.UserID != event.User().ID {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_not_your_session")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil, nil
	}
	return session, nil
}

func FXPlayCommand(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	if err := event.DeferCreateMessage(false); err != nil {
		return errors.NewError(err)
	}

	points, _, err := currency.GetPoint(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	ticker, err := fetchTickerData()
	if err != nil {
		slog.Error("failed to fetch ticker data", "error", err)
		return errors.NewError(err)
	}

	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	var remainingPositions []models.FXPosition
	for _, p := range positions {
		posCopy := p
		liquidated, currentPrice, pnl, err := checkLiquidation(c, &posCopy, ticker)
		if err != nil {
			return errors.NewError(err)
		}
		if liquidated {
			if err := liquidatePosition(c, event.Client(), &p, ticker, currentPrice, pnl); err != nil {
				return errors.NewError(err)
			}
		} else {
			remainingPositions = append(remainingPositions, p)
		}
	}
	positions = remainingPositions

	session := &FXSession{
		ID:               uuid.New(),
		UserID:           event.User().ID,
		GuildID:          *event.GuildID(),
		SelectedSymbol:   "USD_JPY",
		SelectedMargin:   100,
		SelectedLeverage: 0,
	}
	if len(positions) > 0 {
		session.ActivePositionID = &positions[0].ID
	}
	fx_sessions.Set(session.ID, session)

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXSymbolHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	if data := event.StringSelectMenuInteractionData(); len(data.Values) > 0 {
		val := data.Values[0]
		isValid := slices.Contains(fxSymbols, val)
		if !isValid {
			return errors.NewError(fmt.Errorf("invalid symbol selected"))
		}
		session.SelectedSymbol = val
	}

	fx_sessions.Set(session.ID, session)

	points, _, err := currency.GetPoint(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXMarginButtonHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	modal := discordutil.NewModalCreateBuilder().
		SetTitle(i18n.TranslateText(event.Locale(), "components.play.fx.modal_input_margin_title")).
		SetCustomID("play:fx_margin_modal:" + session.ID.String()).
		SetComponents(
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.play.fx.modal_input_margin_label", withCurrency(c, *event.GuildID(), map[string]any{})),
				discord.TextInputComponent{
					CustomID:    "margin",
					Style:       discord.TextInputStyleShort,
					MinLength:   new(1),
					MaxLength:   10,
					Required:    true,
					Value:       strconv.FormatInt(session.SelectedMargin, 10),
					Placeholder: "例: 100",
				},
			),
		).
		Build()

	if err := event.Modal(modal); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXMarginModalHandler(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	args := strings.Split(event.Data.CustomID, ":")
	if len(args) < 3 {
		return errors.NewError(fmt.Errorf("invalid custom ID"))
	}
	id, err := uuid.Parse(args[2])
	if err != nil {
		return errors.NewError(err)
	}
	session, ok := fx_sessions.Get(id)
	if !ok {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_session_expired")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}
	if session.UserID != event.User().ID {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_not_your_session")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	marginStr := event.Data.Text("margin")
	margin, err := strconv.ParseInt(strings.TrimSpace(marginStr), 10, 64)
	if err != nil || margin <= 0 {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_invalid_input")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	points, _, err := currency.GetPoint(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	opt := fxLeverages[session.SelectedLeverage]
	minMargin := max(int64(float64(points)*opt.MinRatio), 1)

	if margin < minMargin {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_min_ratio_margin", withCurrency(c, *event.GuildID(), map[string]any{
						"leverage": opt.Leverage,
						"points":   points,
						"ratio":    opt.MinRatio * 100.0,
						"min":      minMargin,
					}))),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	session.SelectedMargin = margin
	fx_sessions.Set(session.ID, session)

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXAddMarginButtonHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	modal := discordutil.NewModalCreateBuilder().
		SetTitle(i18n.TranslateText(event.Locale(), "components.play.fx.modal_add_margin_title")).
		SetCustomID("play:fx_add_margin_modal:" + session.ID.String()).
		SetComponents(
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.play.fx.modal_add_margin_label", withCurrency(c, *event.GuildID(), nil)),
				discord.TextInputComponent{
					CustomID:    "amount",
					Style:       discord.TextInputStyleShort,
					MinLength:   new(1),
					MaxLength:   10,
					Required:    true,
					Placeholder: "例: 500",
				},
			),
		).
		Build()

	if err := event.Modal(modal); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXAddMarginModalHandler(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	args := strings.Split(event.Data.CustomID, ":")
	if len(args) < 3 {
		return errors.NewError(fmt.Errorf("invalid custom ID"))
	}
	id, err := uuid.Parse(args[2])
	if err != nil {
		return errors.NewError(err)
	}
	sessionPtr, ok := fx_sessions.Get(id)
	if !ok {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_session_expired")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}
	sessionCopy := *sessionPtr
	session := &sessionCopy
	if session.UserID != event.User().ID {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_not_your_session")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	amountStr := event.Data.Text("amount")
	amount, err := strconv.ParseInt(strings.TrimSpace(amountStr), 10, 64)
	if err != nil || amount <= 0 {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_invalid_input")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	if session.ActivePositionID == nil {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_pos_not_found")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&models.FXPosition{}).
			Where("id = ? AND user_id = ? AND guild_id = ?", *session.ActivePositionID, event.User().ID, *event.GuildID()).
			Updates(map[string]any{
				"margin":               gorm.Expr("margin + ?", amount),
				"margin_call_notified": false,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}

		return currency.DeductPointTx(tx, event.User().ID, *event.GuildID(), amount)
	})
	if txErr != nil {
		if errors.Is(txErr, gorm.ErrRecordNotFound) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_pos_not_found")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, currency.ErrInsufficientPoints) {
			points, _, _ := currency.GetPoint(c, event.User().ID, *event.GuildID())
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_insufficient_points", withCurrency(c, *event.GuildID(), map[string]any{
							"margin": amount,
							"points": points,
						}))),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(txErr)
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	points, _, _ := currency.GetPoint(c, event.User().ID, *event.GuildID())
	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXLeverageHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	if data := event.StringSelectMenuInteractionData(); len(data.Values) > 0 {
		l, err := strconv.Atoi(data.Values[0])
		if err != nil {
			return errors.NewError(err)
		}
		if l < 0 || l >= len(fxLeverages) {
			return errors.NewError(fmt.Errorf("invalid leverage option selected"))
		}
		session.SelectedLeverage = l
	}

	fx_sessions.Set(session.ID, session)

	points, _, err := currency.GetPoint(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXBuyHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	mcRestricted, err := hasMarginCall(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	if mcRestricted {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_restricted")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	if len(positions) >= 10 {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_max_positions")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	symbolData, ok := ticker.GetSymbolData(session.SelectedSymbol)
	if !ok {
		return errors.NewError(fmt.Errorf("symbol data not found"))
	}

	ask, err := strconv.ParseFloat(symbolData.Ask, 64)
	if err != nil {
		return errors.NewError(err)
	}

	opt := fxLeverages[session.SelectedLeverage]
	order := &models.FXOrder{
		UserID:            event.User().ID,
		GuildID:           *event.GuildID(),
		Symbol:            session.SelectedSymbol,
		Direction:         models.FXPositionDirectionBuy,
		OrderType:         "MARKET",
		TargetPrice:       ask,
		ExpectedPrice:     ask,
		SlippageTolerance: 0.002, // 0.2%
		Margin:            session.SelectedMargin,
		Leverage:          opt.Leverage,
		ExecuteAt:         time.Now().Add(time.Duration(1+rand.IntN(3)) * time.Second),
	}

	var currentPoints, minMargin int64
	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var posCount int64
		if err := tx.Model(&models.FXPosition{}).
			Where("user_id = ? AND guild_id = ?", event.User().ID, *event.GuildID()).
			Count(&posCount).Error; err != nil {
			return err
		}
		if posCount >= 10 {
			return errFXMaxPositions
		}

		var err error
		currentPoints, err = getPointsTxForUpdate(tx, event.User().ID, *event.GuildID())
		if err != nil {
			return err
		}
		minMargin = max(int64(float64(currentPoints)*opt.MinRatio), 1)
		if session.SelectedMargin < minMargin {
			return errFXMinRatioMargin
		}

		if err := currency.DeductPointTx(tx, event.User().ID, *event.GuildID(), session.SelectedMargin); err != nil {
			return err
		}

		return tx.Create(order).Error
	})
	if txErr != nil {
		if errors.Is(txErr, errFXMaxPositions) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_max_positions")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, errFXMinRatioMargin) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_min_ratio_margin", withCurrency(c, *event.GuildID(), map[string]any{
							"leverage": opt.Leverage,
							"points":   currentPoints,
							"ratio":    opt.MinRatio * 100.0,
							"min":      minMargin,
						}))),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, currency.ErrInsufficientPoints) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_insufficient_points", withCurrency(c, *event.GuildID(), map[string]any{
							"margin": session.SelectedMargin,
							"points": currentPoints,
						}))),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(txErr)
	}

	notifyFXWork()

	session.ActivePositionID = &order.ID
	fx_sessions.Set(session.ID, session)

	points, _, _ := currency.GetPoint(c, event.User().ID, *event.GuildID())
	positions, _ = getFXPositions(c, event.User().ID, *event.GuildID())

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXSellHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	mcRestricted, err := hasMarginCall(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	if mcRestricted {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_restricted")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	if len(positions) >= 10 {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_max_positions")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	symbolData, ok := ticker.GetSymbolData(session.SelectedSymbol)
	if !ok {
		return errors.NewError(fmt.Errorf("symbol data not found"))
	}

	bid, err := strconv.ParseFloat(symbolData.Bid, 64)
	if err != nil {
		return errors.NewError(err)
	}

	opt := fxLeverages[session.SelectedLeverage]
	order := &models.FXOrder{
		UserID:            event.User().ID,
		GuildID:           *event.GuildID(),
		Symbol:            session.SelectedSymbol,
		Direction:         models.FXPositionDirectionSell,
		OrderType:         "MARKET",
		TargetPrice:       bid,
		ExpectedPrice:     bid,
		SlippageTolerance: 0.002, // 0.2%
		Margin:            session.SelectedMargin,
		Leverage:          opt.Leverage,
		ExecuteAt:         time.Now().Add(time.Duration(1+rand.IntN(3)) * time.Second),
	}

	var currentPoints, minMargin int64
	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var posCount int64
		if err := tx.Model(&models.FXPosition{}).
			Where("user_id = ? AND guild_id = ?", event.User().ID, *event.GuildID()).
			Count(&posCount).Error; err != nil {
			return err
		}
		if posCount >= 10 {
			return errFXMaxPositions
		}

		var err error
		currentPoints, err = getPointsTxForUpdate(tx, event.User().ID, *event.GuildID())
		if err != nil {
			return err
		}
		minMargin = max(int64(float64(currentPoints)*opt.MinRatio), 1)
		if session.SelectedMargin < minMargin {
			return errFXMinRatioMargin
		}

		if err := currency.DeductPointTx(tx, event.User().ID, *event.GuildID(), session.SelectedMargin); err != nil {
			return err
		}

		return tx.Create(order).Error
	})
	if txErr != nil {
		if errors.Is(txErr, errFXMaxPositions) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_max_positions")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, errFXMinRatioMargin) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_min_ratio_margin", withCurrency(c, *event.GuildID(), map[string]any{
							"leverage": opt.Leverage,
							"points":   currentPoints,
							"ratio":    opt.MinRatio * 100.0,
							"min":      minMargin,
						}))),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, currency.ErrInsufficientPoints) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_insufficient_points", withCurrency(c, *event.GuildID(), map[string]any{
							"margin": session.SelectedMargin,
							"points": currentPoints,
						}))),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(txErr)
	}

	notifyFXWork()

	session.ActivePositionID = &order.ID
	fx_sessions.Set(session.ID, session)

	points, _, _ := currency.GetPoint(c, event.User().ID, *event.GuildID())
	positions, _ = getFXPositions(c, event.User().ID, *event.GuildID())

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXPendingOrderButtonHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	mcRestricted, err := hasMarginCall(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	if mcRestricted {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_restricted")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	// We allow up to 10 active positions + pending orders total
	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	orders, err := getFXOrders(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	if len(positions)+len(orders) >= 10 {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_max_positions")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	modal := discordutil.NewModalCreateBuilder().
		SetTitle(i18n.TranslateText(event.Locale(), "components.play.fx.modal_pending_order_title")).
		SetCustomID("play:fx_order_modal:"+session.ID.String()).
		SetComponents(
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.play.fx.modal_pending_order_price_label"),
				discord.TextInputComponent{
					CustomID:    "target_price",
					Style:       discord.TextInputStyleShort,
					MinLength:   new(1),
					MaxLength:   10,
					Required:    true,
					Placeholder: i18n.TranslateText(event.Locale(), "components.play.fx.modal_pending_order_price_placeholder"),
				},
			),
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.play.fx.modal_pending_order_dir_label"),
				discord.NewStringSelectMenu("direction", i18n.TranslateText(event.Locale(), "components.play.fx.modal_pending_order_dir_placeholder")).
					SetOptions(
						discord.StringSelectMenuOption{
							Label: i18n.TranslateText(event.Locale(), "components.play.fx.direction.buy"),
							Value: "BUY",
						},
						discord.StringSelectMenuOption{
							Label: i18n.TranslateText(event.Locale(), "components.play.fx.direction.sell"),
							Value: "SELL",
						},
					),
			),
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.play.fx.modal_pending_order_type_label"),
				discord.NewStringSelectMenu("order_type", i18n.TranslateText(event.Locale(), "components.play.fx.modal_pending_order_type_placeholder")).
					SetOptions(
						discord.StringSelectMenuOption{
							Label: i18n.TranslateText(event.Locale(), "components.play.fx.order_type.limit"),
							Value: "LIMIT",
						},
						discord.StringSelectMenuOption{
							Label: i18n.TranslateText(event.Locale(), "components.play.fx.order_type.stop"),
							Value: "STOP",
						},
					),
			),
		).
		Build()

	if err := event.Modal(modal); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXOrderModalHandler(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	args := strings.Split(event.Data.CustomID, ":")
	if len(args) < 3 {
		return errors.NewError(fmt.Errorf("invalid custom ID"))
	}
	id, err := uuid.Parse(args[2])
	if err != nil {
		return errors.NewError(err)
	}
	sessionPtr, ok := fx_sessions.Get(id)
	if !ok {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_session_expired")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}
	sessionCopy := *sessionPtr
	session := &sessionCopy
	if session.UserID != event.User().ID {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_not_your_session")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	priceStr := event.Data.Text("target_price")
	dirValues := event.Data.StringValues("direction")
	var dirStr string
	if len(dirValues) > 0 {
		dirStr = strings.ToUpper(strings.TrimSpace(dirValues[0]))
	}
	typeValues := event.Data.StringValues("order_type")
	var typeStr string
	if len(typeValues) > 0 {
		typeStr = strings.ToUpper(strings.TrimSpace(typeValues[0]))
	}

	targetPrice, err := strconv.ParseFloat(strings.TrimSpace(priceStr), 64)
	if err != nil || math.IsNaN(targetPrice) || math.IsInf(targetPrice, 0) || targetPrice <= 0 || (dirStr != "BUY" && dirStr != "SELL") || (typeStr != "LIMIT" && typeStr != "STOP") {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_invalid_order_inputs")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}
	symbolData, ok := ticker.GetSymbolData(session.SelectedSymbol)
	if !ok {
		return errors.NewError(fmt.Errorf("symbol not found in ticker data"))
	}
	ask, err := strconv.ParseFloat(symbolData.Ask, 64)
	if err != nil || math.IsNaN(ask) || math.IsInf(ask, 0) || ask <= 0 {
		return errors.NewError(fmt.Errorf("invalid ask price for %s", session.SelectedSymbol))
	}
	bid, err := strconv.ParseFloat(symbolData.Bid, 64)
	if err != nil || math.IsNaN(bid) || math.IsInf(bid, 0) || bid <= 0 {
		return errors.NewError(fmt.Errorf("invalid bid price for %s", session.SelectedSymbol))
	}

	validPrice := false
	switch typeStr {
	case "LIMIT":
		if dirStr == "BUY" {
			validPrice = targetPrice < ask
		} else {
			validPrice = targetPrice > bid
		}
	case "STOP":
		if dirStr == "BUY" {
			validPrice = targetPrice > ask
		} else {
			validPrice = targetPrice < bid
		}
	}
	if !validPrice {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_invalid_order_inputs")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	opt := fxLeverages[session.SelectedLeverage]
	order := &models.FXOrder{
		UserID:      event.User().ID,
		GuildID:     *event.GuildID(),
		Symbol:      session.SelectedSymbol,
		Direction:   models.FXPositionDirection(dirStr),
		OrderType:   typeStr,
		TargetPrice: targetPrice,
		Margin:      session.SelectedMargin,
		Leverage:    opt.Leverage,
	}

	var currentPoints, minMargin int64
	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var err error
		currentPoints, err = getPointsTxForUpdate(tx, event.User().ID, *event.GuildID())
		if err != nil {
			return err
		}
		minMargin = max(int64(float64(currentPoints)*opt.MinRatio), 1)
		if session.SelectedMargin < minMargin {
			return errFXMinRatioMargin
		}

		if err := currency.DeductPointTx(tx, event.User().ID, *event.GuildID(), session.SelectedMargin); err != nil {
			return err
		}

		return tx.Create(order).Error
	})
	if txErr != nil {
		if errors.Is(txErr, errFXMinRatioMargin) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_min_ratio_margin", withCurrency(c, *event.GuildID(), map[string]any{
							"leverage": opt.Leverage,
							"points":   currentPoints,
							"ratio":    opt.MinRatio * 100.0,
							"min":      minMargin,
						}))),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, currency.ErrInsufficientPoints) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_insufficient_points", withCurrency(c, *event.GuildID(), map[string]any{
							"margin": session.SelectedMargin,
							"points": currentPoints,
						}))),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(txErr)
	}

	notifyFXWork()

	session.ActivePositionID = &order.ID
	fx_sessions.Set(session.ID, session)

	points, _, _ := currency.GetPoint(c, event.User().ID, *event.GuildID())
	positions, _ := getFXPositions(c, event.User().ID, *event.GuildID())

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXCancelOrderHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	if session.ActivePositionID == nil {
		return errors.NewError(fmt.Errorf("no active order selected"))
	}

	var order models.FXOrder
	err := c.GormDB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", *session.ActivePositionID).
			First(&order).Error; err != nil {
			return err
		}
		res := tx.Where("id = ?", order.ID).Delete(&models.FXOrder{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		if order.PositionID == nil && order.OrderType != "MARKET_CLOSE" {
			if err := currency.AddPointTx(tx, order.UserID, order.GuildID, order.Margin); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_pos_not_found")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(err)
	}

	if order.PositionID != nil {
		session.ActivePositionID = order.PositionID
	} else {
		session.ActivePositionID = nil
	}
	fx_sessions.Set(session.ID, session)

	points, _, err := currency.GetPoint(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	positions, _ := getFXPositions(c, event.User().ID, *event.GuildID())
	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXSetTPSLButtonHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	mcRestricted, err := hasMarginCall(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	if mcRestricted {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_restricted")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	if session.ActivePositionID == nil {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_pos_not_found")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	pos, err := getFXPositionByID(c, *session.ActivePositionID)
	if err != nil {
		return errors.NewError(err)
	}

	tpVal := ""
	if pos.TakeProfitPrice != nil {
		tpVal = fmt.Sprintf("%.3f", *pos.TakeProfitPrice)
	}
	slVal := ""
	if pos.StopLossPrice != nil {
		slVal = fmt.Sprintf("%.3f", *pos.StopLossPrice)
	}

	modal := discordutil.NewModalCreateBuilder().
		SetTitle(i18n.TranslateText(event.Locale(), "components.play.fx.modal_tpsl_title")).
		SetCustomID("play:fx_tpsl_modal:"+session.ID.String()).
		SetComponents(
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.play.fx.modal_tpsl_tp_label"),
				discord.TextInputComponent{
					CustomID:    "take_profit",
					Style:       discord.TextInputStyleShort,
					MaxLength:   10,
					Required:    false,
					Placeholder: i18n.TranslateText(event.Locale(), "components.play.fx.modal_tpsl_tp_placeholder"),
					Value:       tpVal,
				},
			),
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.play.fx.modal_tpsl_sl_label"),
				discord.TextInputComponent{
					CustomID:    "stop_loss",
					Style:       discord.TextInputStyleShort,
					MaxLength:   10,
					Required:    false,
					Placeholder: i18n.TranslateText(event.Locale(), "components.play.fx.modal_tpsl_sl_placeholder"),
					Value:       slVal,
				},
			),
		).
		Build()

	if err := event.Modal(modal); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXTPSLModalHandler(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	args := strings.Split(event.Data.CustomID, ":")
	if len(args) < 3 {
		return errors.NewError(fmt.Errorf("invalid custom ID"))
	}
	id, err := uuid.Parse(args[2])
	if err != nil {
		return errors.NewError(err)
	}
	session, ok := fx_sessions.Get(id)
	if !ok {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_session_expired")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}
	if session.UserID != event.User().ID {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_not_your_session")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	if session.ActivePositionID == nil {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_pos_not_found")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	pos, err := getFXPositionByID(c, *session.ActivePositionID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_pos_not_found")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(err)
	}

	tpStr := strings.TrimSpace(event.Data.Text("take_profit"))
	slStr := strings.TrimSpace(event.Data.Text("stop_loss"))

	var tp *float64
	if tpStr != "" {
		val, err := strconv.ParseFloat(tpStr, 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_invalid_tpsl_inputs")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		tp = &val
	}

	var sl *float64
	if slStr != "" {
		val, err := strconv.ParseFloat(slStr, 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_invalid_tpsl_inputs")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		sl = &val
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}
	symbolData, ok := ticker.GetSymbolData(pos.Symbol)
	if !ok {
		return errors.NewError(fmt.Errorf("symbol not found in ticker data"))
	}
	ask, err := strconv.ParseFloat(symbolData.Ask, 64)
	if err != nil || math.IsNaN(ask) || math.IsInf(ask, 0) || ask <= 0 {
		return errors.NewError(fmt.Errorf("invalid ask price for %s", pos.Symbol))
	}
	bid, err := strconv.ParseFloat(symbolData.Bid, 64)
	if err != nil || math.IsNaN(bid) || math.IsInf(bid, 0) || bid <= 0 {
		return errors.NewError(fmt.Errorf("invalid bid price for %s", pos.Symbol))
	}

	if pos.Direction == models.FXPositionDirectionBuy {
		if tp != nil && (*tp <= pos.EntryPrice || *tp <= bid) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_tp_must_be_greater")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if sl != nil && (*sl >= pos.EntryPrice || *sl >= bid) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_sl_must_be_less")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
	} else {
		if tp != nil && (*tp >= pos.EntryPrice || *tp >= ask) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_tp_must_be_less")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if sl != nil && (*sl <= pos.EntryPrice || *sl <= ask) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_sl_must_be_greater")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
	}

	res := c.GormDB().Model(&models.FXPosition{}).
		Where("id = ? AND user_id = ? AND guild_id = ?", pos.ID, event.User().ID, *event.GuildID()).
		Updates(map[string]any{
			"take_profit_price": tp,
			"stop_loss_price":   sl,
		})
	if res.Error != nil {
		return errors.NewError(res.Error)
	}
	if res.RowsAffected == 0 {
		var count int64
		if err := c.GormDB().Model(&models.FXPosition{}).
			Where("id = ? AND user_id = ? AND guild_id = ?", pos.ID, event.User().ID, *event.GuildID()).
			Count(&count).Error; err != nil {
			return errors.NewError(err)
		}
		if count == 0 {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_pos_not_found")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
	}

	points, _, err := currency.GetPoint(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXRefreshHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	var remainingPositions []models.FXPosition
	activeLiquidated := false
	for _, p := range positions {
		posCopy := p
		liquidated, currentPrice, pnl, err := checkLiquidation(c, &posCopy, ticker)
		if err != nil {
			return errors.NewError(err)
		}
		if liquidated {
			if err := liquidatePosition(c, event.Client(), &p, ticker, currentPrice, pnl); err != nil {
				return errors.NewError(err)
			}
			if session.ActivePositionID != nil && *session.ActivePositionID == p.ID {
				activeLiquidated = true
			}
		} else {
			remainingPositions = append(remainingPositions, p)
		}
	}
	positions = remainingPositions

	if activeLiquidated {
		if len(positions) > 0 {
			session.ActivePositionID = &positions[0].ID
		} else {
			session.ActivePositionID = nil
		}
		fx_sessions.Set(session.ID, session)
	}

	points, _, err := currency.GetPoint(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXCloseHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	mcRestricted, err := hasMarginCall(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}
	if mcRestricted {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_restricted")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	if session.ActivePositionID == nil {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_pos_not_found")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	pos, err := getFXPositionByID(c, *session.ActivePositionID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_pos_not_found")),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(err)
	}

	var existingOrder models.FXOrder
	if err := c.GormDB().Where("position_id = ?", pos.ID).First(&existingOrder).Error; err == nil {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.err_close_order_already_exists")),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	symbolData, ok := ticker.GetSymbolData(pos.Symbol)
	if !ok {
		return errors.NewError(fmt.Errorf("symbol data not found"))
	}

	ask, err := strconv.ParseFloat(symbolData.Ask, 64)
	if err != nil {
		return errors.NewError(err)
	}
	bid, err := strconv.ParseFloat(symbolData.Bid, 64)
	if err != nil {
		return errors.NewError(err)
	}

	var expectedPrice float64
	if pos.Direction == models.FXPositionDirectionBuy {
		expectedPrice = bid
	} else {
		expectedPrice = ask
	}

	order := &models.FXOrder{
		UserID:            event.User().ID,
		GuildID:           *event.GuildID(),
		Symbol:            pos.Symbol,
		Direction:         pos.Direction,
		OrderType:         "MARKET_CLOSE",
		TargetPrice:       expectedPrice,
		ExpectedPrice:     expectedPrice,
		SlippageTolerance: 0.002, // 0.2%
		Margin:            pos.Margin,
		Leverage:          pos.Leverage,
		PositionID:        &pos.ID,
		ExecuteAt:         time.Now().Add(time.Duration(1+rand.IntN(3)) * time.Second),
	}

	if err := c.GormDB().Create(order).Error; err != nil {
		return errors.NewError(err)
	}

	notifyFXWork()

	session.ActivePositionID = &order.ID
	fx_sessions.Set(session.ID, session)

	points, _, _ := currency.GetPoint(c, event.User().ID, *event.GuildID())
	positions, _ := getFXPositions(c, event.User().ID, *event.GuildID())

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func FXQuitHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	fx_sessions.Delete(session.ID)

	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return errors.NewError(err)
	}

	container := discord.NewContainer().WithAccentColor(0x95A5A6)
	container = container.AddComponents(
		discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.close_quit_title")),
		discord.NewLargeSeparator(),
		discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.play.fx.close_quit_desc")),
	)

	if len(positions) > 0 {
		for _, p := range positions {
			dirText := i18n.TranslateText(event.Locale(), "components.play.fx.direction.buy")
			if p.Direction == models.FXPositionDirectionSell {
				dirText = i18n.TranslateText(event.Locale(), "components.play.fx.direction.sell")
			}
			noticeText := i18n.TranslateText(event.Locale(), "components.play.fx.close_quit_active_notice", withCurrency(c, *event.GuildID(), map[string]any{
				"symbol":    strings.Replace(p.Symbol, "_", "/", 1),
				"direction": dirText,
				"margin":    p.Margin,
			}))
			container = container.AddComponents(discord.NewTextDisplay(noticeText))
		}
	}

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(container).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}

	return nil
}

func FXSwitchPositionHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	session, err1 := FXPrecondition(event)
	if err1 != nil {
		return err1
	}
	if session == nil {
		return nil
	}

	if data := event.StringSelectMenuInteractionData(); len(data.Values) > 0 {
		val := data.Values[0]
		if val == "new_order" {
			session.ActivePositionID = nil
		} else {
			id, err := uuid.Parse(val)
			if err != nil {
				return errors.NewError(err)
			}
			session.ActivePositionID = &id
		}
	}

	fx_sessions.Set(session.ID, session)

	points, _, err := currency.GetPoint(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	positions, err := getFXPositions(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	if err := discordutil.UpdateMessage(event, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(FXMessage(c, session, positions, ticker, points, event.Locale())...).
		BuildUpdate(),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func runFXSchedulerTick(c *components.Components, client *bot.Client, gate *fxWorkGate) error {
	if gate == nil {
		return CheckAllPositionsLiquidation(c, client)
	}
	startGen, shouldRun := gate.beginTick()
	if !shouldRun {
		return nil
	}
	hasWork, err := checkAllPositionsLiquidation(c, client)
	if err != nil {
		if hasWork {
			gate.active.Store(true)
		}
		return err
	}
	gate.finishScan(startGen, hasWork)
	return nil
}

func CheckAllPositionsLiquidation(c *components.Components, client *bot.Client) error {
	_, err := checkAllPositionsLiquidation(c, client)
	return err
}

func checkAllPositionsLiquidation(c *components.Components, client *bot.Client) (bool, error) {
	var positions []models.FXPosition
	if err := c.GormDB().Find(&positions).Error; err != nil {
		return true, err
	}

	var orders []models.FXOrder
	ordersErr := c.GormDB().Find(&orders).Error
	if ordersErr != nil {
		slog.Error("failed to find background orders", "error", ordersErr)
	}

	if len(positions) == 0 && len(orders) == 0 {
		return ordersErr != nil, nil
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return true, err
	}

	for _, pos := range positions {
		posCopy := pos
		liquidated, currentPrice, pnl, err := checkLiquidation(c, &posCopy, ticker)
		if err != nil {
			slog.Error("failed to check background liquidation", "user_id", pos.UserID, "error", err)
			continue
		}
		if liquidated {
			slog.Info("position background liquidated", "user_id", pos.UserID, "symbol", pos.Symbol)
			if err := liquidatePosition(c, client, &posCopy, ticker, currentPrice, pnl); err != nil {
				slog.Error("failed to liquidate position background", "user_id", pos.UserID, "error", err)
			}
		} else {
			tpTriggered := false
			slTriggered := false
			var triggerPrice float64

			symbolData, _ := ticker.GetSymbolData(posCopy.Symbol)
			ask, _ := strconv.ParseFloat(symbolData.Ask, 64)
			bid, _ := strconv.ParseFloat(symbolData.Bid, 64)

			if posCopy.Direction == models.FXPositionDirectionBuy {
				if posCopy.TakeProfitPrice != nil && bid >= *posCopy.TakeProfitPrice {
					tpTriggered = true
					triggerPrice = bid
				} else if posCopy.StopLossPrice != nil && bid <= *posCopy.StopLossPrice {
					slTriggered = true
					triggerPrice = bid
				}
			} else {
				if posCopy.TakeProfitPrice != nil && ask <= *posCopy.TakeProfitPrice {
					tpTriggered = true
					triggerPrice = ask
				} else if posCopy.StopLossPrice != nil && ask >= *posCopy.StopLossPrice {
					slTriggered = true
					triggerPrice = ask
				}
			}

			if tpTriggered || slTriggered {
				typeStr := "利確（Take Profit）"
				triggerType := "TP"
				if slTriggered {
					typeStr = "損切（Stop Loss）"
					triggerType = "SL"
				}

				pnlTrigger := getPnL(&posCopy, triggerPrice)
				val := posCopy.Margin + int64(pnlTrigger)

				posInitMargin := posCopy.GetInitialMargin()
				posRatio := (float64(posCopy.Margin) + pnlTrigger) / float64(posInitMargin) * 100.0
				posOpt := getLeverageOption(posCopy.Leverage)
				posIsWarned := posRatio < posOpt.MarginCallRatio

				actualRefund := val
				err := c.GormDB().Transaction(func(tx *gorm.DB) error {
					var dbPos models.FXPosition
					if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
						Where("id = ?", posCopy.ID).
						First(&dbPos).Error; err != nil {
						return err
					}
					res := tx.Where("id = ?", dbPos.ID).Delete(&models.FXPosition{})
					if res.Error != nil {
						return res.Error
					}
					if res.RowsAffected != 1 {
						return gorm.ErrRecordNotFound
					}
					actualRefund = dbPos.Margin + int64(pnlTrigger)
					if actualRefund > 0 && !posIsWarned {
						var errRedirect error
						actualRefund, errRedirect = redirectRefundToMarginCalls(tx, dbPos.UserID, dbPos.GuildID, dbPos.ID, actualRefund, ticker)
						if errRedirect != nil {
							return errRedirect
						}
					}
					if actualRefund > 0 {
						if err := currency.AddPointTx(tx, dbPos.UserID, dbPos.GuildID, actualRefund); err != nil {
							return err
						}
					}
					return nil
				})

				if err == nil {
					slog.Info("position closed by pending order background", "pos_id", posCopy.ID, "user_id", posCopy.UserID, "type", triggerType)
					enqueueFXDM(c, client, posCopy.UserID, posCopy.GuildID, "UNKNOWN GUILD", func(guildName string) discord.MessageCreate {
						locale := discord.LocaleJapanese
						dirEmoji := i18n.TranslateText(locale, "components.play.fx.direction.buy")
						if posCopy.Direction == models.FXPositionDirectionSell {
							dirEmoji = i18n.TranslateText(locale, "components.play.fx.direction.sell")
						}

						pnlSign := ""
						if pnlTrigger > 0 {
							pnlSign = "+"
						}

						descText := i18n.TranslateText(locale, "components.play.fx.dm_order_closed_desc", withCurrency(c, posCopy.GuildID, map[string]any{
							"symbol":        strings.Replace(posCopy.Symbol, "_", "/", 1),
							"direction":     dirEmoji,
							"margin":        posCopy.Margin,
							"type":          typeStr,
							"trigger_price": fmt.Sprintf("%.3f", triggerPrice),
							"exit":          fmt.Sprintf("%.3f", triggerPrice),
							"pnl":           fmt.Sprintf("%s%d", pnlSign, int64(pnlTrigger)),
							"received":      actualRefund,
							"guild":         guildName,
						}))

						return discordutil.NewMessageBuilder().
							SetIsComponentsV2(true).
							SetComponents(
								discord.NewContainer(
									discord.NewTextDisplay(i18n.TranslateText(locale, "components.play.fx.dm_order_closed_title")),
									discord.NewTextDisplay(descText),
								).WithAccentColor(0x3498DB),
							).BuildCreate()
					})
				} else {
					slog.Error("failed to close position by pending order background", "pos_id", posCopy.ID, "error", err)
				}
			} else {
				opt := getLeverageOption(posCopy.Leverage)
				initMargin := posCopy.GetInitialMargin()
				ratio := (float64(posCopy.Margin) + pnl) / float64(initMargin) * 100.0
				if ratio < opt.MarginCallRatio && !posCopy.MarginCallNotified {
					res := c.GormDB().Model(&models.FXPosition{}).
						Where("id = ? AND margin = ? AND margin_call_notified = ?", posCopy.ID, posCopy.Margin, false).
						Updates(map[string]any{
							"margin_call_notified": true,
						})
					if res.Error != nil {
						slog.Error("failed to save margin call notified state", "pos_id", posCopy.ID, "error", res.Error)
						continue
					}
					if res.RowsAffected == 0 {
						continue
					}
					posCopy.MarginCallNotified = true
					mcLine := opt.MarginCallRatio
					posSymbol := posCopy.Symbol
					enqueueFXDM(c, client, posCopy.UserID, posCopy.GuildID, "UNKNOWN GUILD", func(guildName string) discord.MessageCreate {
						locale := discord.LocaleJapanese
						descText := i18n.TranslateText(locale, "components.play.fx.dm_margin_call_desc", map[string]any{
							"symbol":  strings.Replace(posSymbol, "_", "/", 1),
							"ratio":   fmt.Sprintf("%.1f%%", ratio),
							"mc_line": fmt.Sprintf("%.1f%%", mcLine),
							"guild":   guildName,
						})
						return discordutil.NewMessageBuilder().
							SetIsComponentsV2(true).
							SetComponents(
								discord.NewContainer(
									discord.NewTextDisplay(i18n.TranslateText(locale, "components.play.fx.dm_margin_call_title")),
									discord.NewTextDisplay(descText),
								).WithAccentColor(0xF1C40F),
							).BuildCreate()
					})
				}
			}
		}
	}

	if ordersErr == nil {
		for _, ord := range orders {
			ordCopy := ord
			tickerData, ok := ticker.GetSymbolData(ordCopy.Symbol)
			if !ok {
				continue
			}
			ask, errAsk := strconv.ParseFloat(tickerData.Ask, 64)
			bid, errBid := strconv.ParseFloat(tickerData.Bid, 64)
			if errAsk != nil || errBid != nil || math.IsNaN(ask) || math.IsInf(ask, 0) || ask <= 0 || math.IsNaN(bid) || math.IsInf(bid, 0) || bid <= 0 {
				continue
			}

			var currentPrice float64
			if ordCopy.OrderType == "MARKET_CLOSE" {
				if ordCopy.Direction == models.FXPositionDirectionBuy {
					currentPrice = bid
				} else {
					currentPrice = ask
				}
			} else {
				if ordCopy.Direction == models.FXPositionDirectionBuy {
					currentPrice = ask
				} else {
					currentPrice = bid
				}
			}

			triggered := false
			var executionPrice float64
			var slippageLimitExceeded bool

			switch ordCopy.OrderType {
			case "LIMIT":
				if ordCopy.Direction == models.FXPositionDirectionBuy {
					triggered = currentPrice <= ordCopy.TargetPrice
				} else {
					triggered = currentPrice >= ordCopy.TargetPrice
				}
				executionPrice = currentPrice
			case "STOP":
				if ordCopy.Direction == models.FXPositionDirectionBuy {
					triggered = currentPrice >= ordCopy.TargetPrice
				} else {
					triggered = currentPrice <= ordCopy.TargetPrice
				}
				executionPrice = currentPrice
			case "MARKET":
				if time.Now().Before(ordCopy.ExecuteAt) {
					continue
				}
				triggered = true
				executionPrice = currentPrice
				if ordCopy.Direction == models.FXPositionDirectionBuy {
					tolerancePrice := ordCopy.ExpectedPrice * (1.0 + ordCopy.SlippageTolerance)
					if executionPrice > tolerancePrice {
						slippageLimitExceeded = true
					}
				} else {
					tolerancePrice := ordCopy.ExpectedPrice * (1.0 - ordCopy.SlippageTolerance)
					if executionPrice < tolerancePrice {
						slippageLimitExceeded = true
					}
				}
			case "MARKET_CLOSE":
				if time.Now().Before(ordCopy.ExecuteAt) {
					continue
				}
				triggered = true
				executionPrice = currentPrice
				if ordCopy.Direction == models.FXPositionDirectionBuy {
					// Position is BUY, exit is selling at bid -> price reduction is unfavorable
					tolerancePrice := ordCopy.ExpectedPrice * (1.0 - ordCopy.SlippageTolerance)
					if executionPrice < tolerancePrice {
						slippageLimitExceeded = true
					}
				} else {
					// Position is SELL, exit is buying at ask -> price increase is unfavorable
					tolerancePrice := ordCopy.ExpectedPrice * (1.0 + ordCopy.SlippageTolerance)
					if executionPrice > tolerancePrice {
						slippageLimitExceeded = true
					}
				}
			}

			if triggered {
				if ordCopy.OrderType == "MARKET_CLOSE" || ordCopy.PositionID != nil {
					if slippageLimitExceeded {
						err := c.GormDB().Transaction(func(tx *gorm.DB) error {
							var dbOrd models.FXOrder
							if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
								Where("id = ?", ordCopy.ID).
								First(&dbOrd).Error; err != nil {
								return err
							}
							res := tx.Where("id = ?", dbOrd.ID).Delete(&models.FXOrder{})
							if res.Error != nil {
								return res.Error
							}
							if res.RowsAffected != 1 {
								return gorm.ErrRecordNotFound
							}
							return nil
						})

						if err == nil {
							slog.Info("market close order canceled due to slippage limit exceeded", "order_id", ordCopy.ID, "user_id", ordCopy.UserID)
							enqueueFXDM(c, client, ordCopy.UserID, ordCopy.GuildID, "不明なサーバー", func(guildName string) discord.MessageCreate {
								locale := discord.LocaleJapanese
								dirEmoji := i18n.TranslateText(locale, "components.play.fx.direction.buy")
								if ordCopy.Direction == models.FXPositionDirectionSell {
									dirEmoji = i18n.TranslateText(locale, "components.play.fx.direction.sell")
								}

								descText := i18n.TranslateText(locale, "components.play.fx.dm_market_close_slippage_desc", withCurrency(c, ordCopy.GuildID, map[string]any{
									"symbol":    strings.Replace(ordCopy.Symbol, "_", "/", 1),
									"direction": dirEmoji,
									"expected":  fmt.Sprintf("%.3f", ordCopy.ExpectedPrice),
									"actual":    fmt.Sprintf("%.3f", executionPrice),
									"margin":    ordCopy.Margin,
									"tolerance": fmt.Sprintf("%.2f%%", ordCopy.SlippageTolerance*100.0),
									"guild":     guildName,
								}))

								return discordutil.NewMessageBuilder().
									SetIsComponentsV2(true).
									SetComponents(
										discord.NewContainer(
											discord.NewTextDisplay(i18n.TranslateText(locale, "components.play.fx.dm_market_close_slippage_title")),
											discord.NewTextDisplay(descText),
										).WithAccentColor(0xE74C3C),
									).BuildCreate()
							})
						} else {
							slog.Error("failed to cancel market close order due to slippage", "order_id", ordCopy.ID, "error", err)
						}
					} else {
						var closedPos models.FXPosition
						var actualRefund int64
						var pnlInt int64

						txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
							var dbOrd models.FXOrder
							if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
								Where("id = ?", ordCopy.ID).
								First(&dbOrd).Error; err != nil {
								return err
							}
							ordRes := tx.Where("id = ?", dbOrd.ID).Delete(&models.FXOrder{})
							if ordRes.Error != nil {
								return ordRes.Error
							}
							if ordRes.RowsAffected != 1 {
								return gorm.ErrRecordNotFound
							}

							if ordCopy.PositionID == nil {
								return fmt.Errorf("position_id is nil for MARKET_CLOSE order")
							}

							if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
								Where("id = ?", *ordCopy.PositionID).
								First(&closedPos).Error; err != nil {
								if errors.Is(err, gorm.ErrRecordNotFound) {
									// Position no longer exists (liquidated or already closed)
									return nil
								}
								return err
							}

							posRes := tx.Where("id = ?", closedPos.ID).Delete(&models.FXPosition{})
							if posRes.Error != nil {
								return posRes.Error
							}
							if posRes.RowsAffected != 1 {
								return gorm.ErrRecordNotFound
							}

							pnl := getPnL(&closedPos, executionPrice)
							pnlInt = int64(pnl)
							refund := closedPos.Margin + pnlInt
							var deficit int64
							if refund < 0 {
								deficit = -refund
								refund = 0
							}

							initMargin := closedPos.GetInitialMargin()
							ratio := (float64(closedPos.Margin) + pnl) / float64(initMargin) * 100.0
							opt := getLeverageOption(closedPos.Leverage)
							posIsWarned := ratio < opt.MarginCallRatio

							actualRefund = refund
							if actualRefund > 0 && !posIsWarned {
								var errRedirect error
								actualRefund, errRedirect = redirectRefundToMarginCalls(tx, closedPos.UserID, closedPos.GuildID, closedPos.ID, actualRefund, ticker)
								if errRedirect != nil {
									return errRedirect
								}
							}

							if actualRefund > 0 {
								if err := currency.AddPointTx(tx, closedPos.UserID, closedPos.GuildID, actualRefund); err != nil {
									return err
								}
							}

							if deficit > 0 {
								var otherPositions []models.FXPosition
								if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
									Where("user_id = ? AND guild_id = ? AND id != ?", closedPos.UserID, closedPos.GuildID, closedPos.ID).
									Find(&otherPositions).Error; err != nil {
									return err
								}

								for _, other := range otherPositions {
									if deficit <= 0 {
										break
									}

									otherSymData, ok := ticker.GetSymbolData(other.Symbol)
									if !ok {
										continue
									}
									otherAsk, _ := strconv.ParseFloat(otherSymData.Ask, 64)
									otherBid, _ := strconv.ParseFloat(otherSymData.Bid, 64)
									var otherPrice float64
									if other.Direction == models.FXPositionDirectionBuy {
										otherPrice = otherBid
									} else {
										otherPrice = otherAsk
									}
									otherPnl := getPnL(&other, otherPrice)
									otherVal := other.Margin + int64(otherPnl)

									otherRes := tx.Where("id = ?", other.ID).Delete(&models.FXPosition{})
									if otherRes.Error != nil {
										return otherRes.Error
									}
									if otherRes.RowsAffected != 1 {
										continue
									}

									if otherVal > 0 {
										if otherVal >= deficit {
											remaining := otherVal - deficit
											if err := currency.AddPointTx(tx, closedPos.UserID, closedPos.GuildID, remaining); err != nil {
												return err
											}
											deficit = 0
										} else {
											deficit -= otherVal
										}
									}
								}
							}

							if deficit > 0 {
								var userPoint models.Currency
								if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
									Where("user_id = ? AND guild_id = ?", closedPos.UserID, closedPos.GuildID).
									First(&userPoint).Error; err == nil {
									points := userPoint.Points
									deduct := min(points, deficit)
									if deduct > 0 {
										if err := currency.DeductPointTx(tx, closedPos.UserID, closedPos.GuildID, deduct); err != nil {
											return err
										}
									}
								}
							}

							return nil
						})

						if txErr == nil && closedPos.ID != uuid.Nil {
							slog.Info("position closed by market close order background", "order_id", ordCopy.ID, "user_id", ordCopy.UserID, "pos_id", closedPos.ID)
							enqueueFXDM(c, client, ordCopy.UserID, closedPos.GuildID, "不明なサーバー", func(guildName string) discord.MessageCreate {
								locale := discord.LocaleJapanese
								dirEmoji := i18n.TranslateText(locale, "components.play.fx.direction.buy")
								if closedPos.Direction == models.FXPositionDirectionSell {
									dirEmoji = i18n.TranslateText(locale, "components.play.fx.direction.sell")
								}

								pnlSign := ""
								if pnlInt > 0 {
									pnlSign = "+"
								}

								descText := i18n.TranslateText(locale, "components.play.fx.dm_market_close_filled_desc", withCurrency(c, closedPos.GuildID, map[string]any{
									"symbol":    strings.Replace(closedPos.Symbol, "_", "/", 1),
									"direction": dirEmoji,
									"margin":    closedPos.Margin,
									"exit":      fmt.Sprintf("%.3f", executionPrice),
									"pnl":       fmt.Sprintf("%s%d", pnlSign, pnlInt),
									"received":  actualRefund,
									"guild":     guildName,
								}))

								return discordutil.NewMessageBuilder().
									SetIsComponentsV2(true).
									SetComponents(
										discord.NewContainer(
											discord.NewTextDisplay(i18n.TranslateText(locale, "components.play.fx.dm_market_close_filled_title")),
											discord.NewTextDisplay(descText),
										).WithAccentColor(0x2ECC71),
									).BuildCreate()
							})
						} else if txErr != nil {
							slog.Error("failed to execute market close order background", "order_id", ordCopy.ID, "error", txErr)
						}
					}
				} else if slippageLimitExceeded {
					err := c.GormDB().Transaction(func(tx *gorm.DB) error {
						var dbOrd models.FXOrder
						if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
							Where("id = ?", ordCopy.ID).
							First(&dbOrd).Error; err != nil {
							return err
						}
						res := tx.Where("id = ?", dbOrd.ID).Delete(&models.FXOrder{})
						if res.Error != nil {
							return res.Error
						}
						if res.RowsAffected != 1 {
							return gorm.ErrRecordNotFound
						}
						if err := currency.AddPointTx(tx, dbOrd.UserID, dbOrd.GuildID, dbOrd.Margin); err != nil {
							return err
						}
						return nil
					})

					if err == nil {
						slog.Info("market order canceled due to slippage limit exceeded", "order_id", ordCopy.ID, "user_id", ordCopy.UserID)
						enqueueFXDM(c, client, ordCopy.UserID, ordCopy.GuildID, "不明なサーバー", func(guildName string) discord.MessageCreate {
							locale := discord.LocaleJapanese
							dirEmoji := i18n.TranslateText(locale, "components.play.fx.direction.buy")
							if ordCopy.Direction == models.FXPositionDirectionSell {
								dirEmoji = i18n.TranslateText(locale, "components.play.fx.direction.sell")
							}

							descText := i18n.TranslateText(locale, "components.play.fx.dm_market_order_slippage_desc", withCurrency(c, ordCopy.GuildID, map[string]any{
								"symbol":    strings.Replace(ordCopy.Symbol, "_", "/", 1),
								"direction": dirEmoji,
								"expected":  fmt.Sprintf("%.3f", ordCopy.ExpectedPrice),
								"actual":    fmt.Sprintf("%.3f", executionPrice),
								"margin":    ordCopy.Margin,
								"tolerance": fmt.Sprintf("%.2f%%", ordCopy.SlippageTolerance*100.0),
								"guild":     guildName,
							}))

							return discordutil.NewMessageBuilder().
								SetIsComponentsV2(true).
								SetComponents(
									discord.NewContainer(
										discord.NewTextDisplay(i18n.TranslateText(locale, "components.play.fx.dm_market_order_slippage_title")),
										discord.NewTextDisplay(descText),
									).WithAccentColor(0xE74C3C),
								).BuildCreate()
						})
					} else {
						slog.Error("failed to cancel order due to slippage", "order_id", ordCopy.ID, "error", err)
					}
				} else {
					err := c.GormDB().Transaction(func(tx *gorm.DB) error {
						var dbOrd models.FXOrder
						if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
							Where("id = ?", ordCopy.ID).
							First(&dbOrd).Error; err != nil {
							return err
						}
						res := tx.Where("id = ?", dbOrd.ID).Delete(&models.FXOrder{})
						if res.Error != nil {
							return res.Error
						}
						if res.RowsAffected != 1 {
							return gorm.ErrRecordNotFound
						}

						pos := &models.FXPosition{
							ID:            dbOrd.ID,
							UserID:        dbOrd.UserID,
							GuildID:       dbOrd.GuildID,
							Symbol:        dbOrd.Symbol,
							Direction:     dbOrd.Direction,
							EntryPrice:    executionPrice,
							Margin:        dbOrd.Margin,
							InitialMargin: dbOrd.Margin,
							Leverage:      dbOrd.Leverage,
						}
						if err := tx.Create(pos).Error; err != nil {
							return err
						}
						return nil
					})

					if err == nil {
						notifyFXWork()
						slog.Info("order executed background", "order_id", ordCopy.ID, "user_id", ordCopy.UserID, "symbol", ordCopy.Symbol)
						enqueueFXDM(c, client, ordCopy.UserID, ordCopy.GuildID, "不明なサーバー", func(guildName string) discord.MessageCreate {
							locale := discord.LocaleJapanese
							ordTypeStr := i18n.TranslateText(locale, "components.play.fx.order_type.limit")
							switch ordCopy.OrderType {
							case "STOP":
								ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.stop")
							case "MARKET":
								ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.market")
								if ordTypeStr == "" || strings.HasPrefix(ordTypeStr, "components.play.fx.order_type.market") {
									ordTypeStr = "成行"
								}
							}
							dirEmoji := i18n.TranslateText(locale, "components.play.fx.direction.buy")
							if ordCopy.Direction == models.FXPositionDirectionSell {
								dirEmoji = i18n.TranslateText(locale, "components.play.fx.direction.sell")
							}

							descText := i18n.TranslateText(locale, "components.play.fx.dm_order_filled_desc", map[string]any{
								"symbol":     strings.Replace(ordCopy.Symbol, "_", "/", 1),
								"type":       ordTypeStr,
								"order_type": ordCopy.OrderType,
								"direction":  dirEmoji,
								"price":      fmt.Sprintf("%.3f", executionPrice),
								"guild":      guildName,
							})

							return discordutil.NewMessageBuilder().
								SetIsComponentsV2(true).
								SetComponents(
									discord.NewContainer(
										discord.NewTextDisplay(i18n.TranslateText(locale, "components.play.fx.dm_order_filled_title")),
										discord.NewTextDisplay(descText),
									).WithAccentColor(0x2ECC71),
								).BuildCreate()
						})
					} else {
						slog.Error("failed to execute order background", "order_id", ordCopy.ID, "error", err)
					}
				}
			}
		}
	}
	return true, nil
}

func FXPortfolioCommandHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	if err := event.DeferCreateMessage(false); err != nil {
		return errors.NewError(err)
	}

	targetUser := event.User()
	if userOpt, ok := event.SlashCommandInteractionData().OptUser("user"); ok {
		targetUser = userOpt
	}

	positions, err := getFXPositions(c, targetUser.ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	orders, err := getFXOrders(c, targetUser.ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	ticker, err := fetchTickerData()
	if err != nil {
		return errors.NewError(err)
	}

	points, _, err := currency.GetPoint(c, targetUser.ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	locale := event.Locale()

	var posSB strings.Builder
	if len(positions) == 0 {
		posSB.WriteString(i18n.TranslateText(locale, "components.play.fx.portfolio_no_positions"))
	} else {
		for _, pos := range positions {
			pSymData, _ := ticker.GetSymbolData(pos.Symbol)
			pAsk, _ := strconv.ParseFloat(pSymData.Ask, 64)
			pBid, _ := strconv.ParseFloat(pSymData.Bid, 64)
			var currentPrice float64
			if pos.Direction == models.FXPositionDirectionBuy {
				currentPrice = pBid
			} else {
				currentPrice = pAsk
			}
			pPnl := getPnL(&pos, currentPrice)
			pnlInt := int64(pPnl)
			pnlStr := fmt.Sprintf("%+d", pnlInt)
			if pnlInt == 0 {
				pnlStr = "0"
			}

			dirEmoji := i18n.TranslateText(locale, "components.play.fx.direction.buy")
			if pos.Direction == models.FXPositionDirectionSell {
				dirEmoji = i18n.TranslateText(locale, "components.play.fx.direction.sell")
			}

			initMargin := pos.GetInitialMargin()
			ratio := (float64(pos.Margin) + pPnl) / float64(initMargin) * 100.0
			ratioText := fmt.Sprintf("%.1f%%", ratio)

			tpText := "なし"
			if pos.TakeProfitPrice != nil {
				tpText = fmt.Sprintf("%.3f", *pos.TakeProfitPrice)
			}
			slText := "なし"
			if pos.StopLossPrice != nil {
				slText = fmt.Sprintf("%.3f", *pos.StopLossPrice)
			}

			posDesc := i18n.TranslateText(locale, "components.play.fx.portfolio_position_item", withCurrency(c, *event.GuildID(), map[string]any{
				"symbol":    strings.Replace(pos.Symbol, "_", "/", 1),
				"direction": dirEmoji,
				"leverage":  pos.Leverage,
				"margin":    pos.Margin,
				"init":      initMargin,
				"entry":     fmt.Sprintf("%.3f", pos.EntryPrice),
				"current":   fmt.Sprintf("%.3f", currentPrice),
				"ratio":     ratioText,
				"pnl":       pnlStr,
				"tp":        tpText,
				"sl":        slText,
			}))
			posSB.WriteString(posDesc + "\n")
		}
	}

	var ordSB strings.Builder
	if len(orders) == 0 {
		ordSB.WriteString(i18n.TranslateText(locale, "components.play.fx.portfolio_no_orders"))
	} else {
		for _, ord := range orders {
			pSymData, _ := ticker.GetSymbolData(ord.Symbol)
			pAsk, _ := strconv.ParseFloat(pSymData.Ask, 64)
			pBid, _ := strconv.ParseFloat(pSymData.Bid, 64)
			var currentPrice float64
			if ord.OrderType == "MARKET_CLOSE" {
				if ord.Direction == models.FXPositionDirectionBuy {
					currentPrice = pBid
				} else {
					currentPrice = pAsk
				}
			} else {
				if ord.Direction == models.FXPositionDirectionBuy {
					currentPrice = pAsk
				} else {
					currentPrice = pBid
				}
			}

			dirEmoji := i18n.TranslateText(locale, "components.play.fx.direction.buy")
			if ord.Direction == models.FXPositionDirectionSell {
				dirEmoji = i18n.TranslateText(locale, "components.play.fx.direction.sell")
			}

			ordTypeStr := i18n.TranslateText(locale, "components.play.fx.order_type.limit")
			switch ord.OrderType {
			case "STOP":
				ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.stop")
			case "MARKET":
				ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.market")
				if ordTypeStr == "" || strings.HasPrefix(ordTypeStr, "components.play.fx.order_type.market") {
					ordTypeStr = "成行"
				}
			case "MARKET_CLOSE":
				ordTypeStr = i18n.TranslateText(locale, "components.play.fx.order_type.market_close")
				if ordTypeStr == "" || strings.HasPrefix(ordTypeStr, "components.play.fx.order_type.market_close") {
					ordTypeStr = "成行決済"
				}
			}

			ordDesc := i18n.TranslateText(locale, "components.play.fx.portfolio_order_item", withCurrency(c, *event.GuildID(), map[string]any{
				"symbol":    strings.Replace(ord.Symbol, "_", "/", 1),
				"type":      ordTypeStr,
				"direction": dirEmoji,
				"leverage":  ord.Leverage,
				"target":    fmt.Sprintf("%.3f", ord.TargetPrice),
				"current":   fmt.Sprintf("%.3f", currentPrice),
				"margin":    ord.Margin,
			}))
			ordSB.WriteString(ordDesc + "\n")
		}
	}

	member, err := event.Client().Rest.GetMember(*event.GuildID(), targetUser.ID)
	var userName string
	if err == nil && member != nil {
		userName = member.EffectiveName()
	} else {
		userName = targetUser.Username
	}

	cName := currency.GetCurrencyName(c, *event.GuildID())
	layoutCtx := i18n.BuildContext().
		WithText("currency_name", cName).
		WithText("currency", cName).
		WithText("user_name", userName).
		WithText("points", strconv.FormatInt(points, 10)).
		WithText("pos_count", strconv.Itoa(len(positions))).
		WithText("positions_list", strings.TrimSpace(posSB.String())).
		WithText("order_count", strconv.Itoa(len(orders))).
		WithText("orders_list", strings.TrimSpace(ordSB.String()))

	componentsList := layoutCtx.Translate(i18n.TranslateLayout(locale, "command.play.portfolio"))

	builder := discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(componentsList...)

	err = discordutil.RespondMessage(event, builder)
	if err != nil {
		return errors.NewError(err)
	}
	return nil
}
