package currency

import (
	"bytes"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/xppoint"
)

type TaxBracket struct {
	Min  int64
	Max  int64 // -1 means no upper limit (e.g. 1000+)
	Rate int   // percentage, e.g. 5
}

func parseTaxBrackets(locale discord.Locale, text string) ([]TaxBracket, error) {
	var brackets []TaxBracket
	lines := strings.SplitSeq(text, "\n")
	for line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Format: range:rate
		parts := strings.Split(line, ":")
		if len(parts) != 2 {
			return nil, fmt.Errorf("%s", i18n.TranslateText(locale, "components.currency.admin.tax_bracket_err_invalid_format", map[string]any{"line": line}))
		}
		rangeStr := strings.TrimSpace(parts[0])
		rateStr := strings.TrimSpace(parts[1])

		rate, err := strconv.Atoi(strings.TrimSuffix(rateStr, "%"))
		if err != nil || rate < 0 || rate > 100 {
			return nil, fmt.Errorf("%s", i18n.TranslateText(locale, "components.currency.admin.tax_bracket_err_invalid_rate", map[string]any{"rate": rateStr}))
		}

		var min, max int64
		if before, ok := strings.CutSuffix(rangeStr, "+"); ok {
			minStr := before
			minVal, err := strconv.ParseInt(minStr, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s", i18n.TranslateText(locale, "components.currency.admin.tax_bracket_err_invalid_range", map[string]any{"range": rangeStr}))
			}
			min = minVal
			max = -1
		} else {
			rangeParts := strings.Split(rangeStr, "-")
			if len(rangeParts) != 2 {
				return nil, fmt.Errorf("%s", i18n.TranslateText(locale, "components.currency.admin.tax_bracket_err_invalid_range_spec", map[string]any{"range": rangeStr}))
			}
			minVal, err := strconv.ParseInt(strings.TrimSpace(rangeParts[0]), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s", i18n.TranslateText(locale, "components.currency.admin.tax_bracket_err_parse_min", map[string]any{"min": rangeParts[0]}))
			}
			maxVal, err := strconv.ParseInt(strings.TrimSpace(rangeParts[1]), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s", i18n.TranslateText(locale, "components.currency.admin.tax_bracket_err_parse_max", map[string]any{"max": rangeParts[1]}))
			}
			min = minVal
			max = maxVal
		}

		brackets = append(brackets, TaxBracket{
			Min:  min,
			Max:  max,
			Rate: rate,
		})
	}
	return brackets, nil
}

func calculateUserTaxAmount(p int64, cfg *models.CurrencyTaxConfig) int64 {
	if p < cfg.MinPoints {
		return 0
	}

	rate := cfg.Rate
	if cfg.Brackets != "" {
		brackets, err := parseTaxBrackets(discord.LocaleUnknown, cfg.Brackets)
		if err == nil {
			for _, b := range brackets {
				if b.Max == -1 {
					if p >= b.Min {
						rate = b.Rate
						break
					}
				} else {
					if p >= b.Min && p <= b.Max {
						rate = b.Rate
						break
					}
				}
			}
		}
	}

	if rate <= 0 {
		return 0 // Exempt
	}

	taxAmount := (p * int64(rate)) / 100
	if taxAmount == 0 {
		taxAmount = 1
	}
	if taxAmount > p {
		taxAmount = p
	}
	return taxAmount
}

func TaxSetupHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	guildID := *event.GuildID()

	var cfg models.CurrencyTaxConfig
	err := c.GormDB().Where("guild_id = ?", guildID).First(&cfg).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			cfg = models.CurrencyTaxConfig{
				GuildID:      guildID,
				Rate:         10,
				IntervalDays: 7,
				Enabled:      false,
				MinPoints:    0,
				Brackets:     "",
			}
		} else {
			return errors.NewError(err)
		}
	}

	rateOptions := []discord.StringSelectMenuOption{
		{Label: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_rate_exempt"), Value: "0"},
		{Label: "5%", Value: "5"},
		{Label: "10%", Value: "10"},
		{Label: "15%", Value: "15"},
		{Label: "20%", Value: "20"},
		{Label: "25%", Value: "25"},
		{Label: "30%", Value: "30"},
		{Label: "40%", Value: "40"},
		{Label: "50%", Value: "50"},
	}
	rateFound := false
	for _, opt := range rateOptions {
		if opt.Value == strconv.Itoa(cfg.Rate) {
			rateFound = true
			break
		}
	}
	if !rateFound {
		rateOptions = append([]discord.StringSelectMenuOption{
			{Label: fmt.Sprintf("%d%%", cfg.Rate), Value: strconv.Itoa(cfg.Rate)},
		}, rateOptions...)
	}
	for i, opt := range rateOptions {
		if opt.Value == strconv.Itoa(cfg.Rate) {
			rateOptions[i].Default = true
		}
	}

	intervalOptions := []discord.StringSelectMenuOption{
		{Label: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_interval_1day"), Value: "1"},
		{Label: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_interval_3days"), Value: "3"},
		{Label: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_interval_1week"), Value: "7"},
		{Label: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_interval_2weeks"), Value: "14"},
		{Label: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_interval_1month"), Value: "30"},
		{Label: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_interval_3months"), Value: "90"},
	}
	intervalFound := false
	for _, opt := range intervalOptions {
		if opt.Value == strconv.Itoa(cfg.IntervalDays) {
			intervalFound = true
			break
		}
	}
	if !intervalFound && cfg.IntervalDays > 0 {
		intervalOptions = append([]discord.StringSelectMenuOption{
			{Label: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_interval_days", map[string]any{"days": cfg.IntervalDays}), Value: strconv.Itoa(cfg.IntervalDays)},
		}, intervalOptions...)
	}
	for i, opt := range intervalOptions {
		if opt.Value == strconv.Itoa(cfg.IntervalDays) {
			intervalOptions[i].Default = true
		}
	}

	enabledOptions := []discord.StringSelectMenuOption{
		{Label: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_enabled_label"), Value: "true"},
		{Label: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_disabled_label"), Value: "false"},
	}
	for i, opt := range enabledOptions {
		if opt.Value == strconv.FormatBool(cfg.Enabled) {
			enabledOptions[i].Default = true
		}
	}

	cName := GetCurrencyName(c, guildID)

	modal := discordutil.NewModalCreateBuilder().
		SetTitle(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_modal_title")).
		SetCustomID("currency:tax_setup_modal").
		SetComponents(
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_label_rate"),
				discord.StringSelectMenuComponent{
					CustomID:  "rate",
					MinValues: new(1),
					MaxValues: 1,
					Options:   rateOptions,
				}),
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_label_min_points", map[string]any{"currency_name": cName}),
				discord.TextInputComponent{
					CustomID: "min_points",
					Style:    discord.TextInputStyleShort,
					Value:    strconv.FormatInt(cfg.MinPoints, 10),
					Required: true,
				}),
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_label_interval"),
				discord.StringSelectMenuComponent{
					CustomID:  "interval_days",
					MinValues: new(1),
					MaxValues: 1,
					Options:   intervalOptions,
				}),
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_label_enabled"),
				discord.StringSelectMenuComponent{
					CustomID:  "enabled",
					MinValues: new(1),
					MaxValues: 1,
					Options:   enabledOptions,
				}),
			discord.NewLabel(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_label_brackets"),
				discord.TextInputComponent{
					CustomID:    "brackets",
					Style:       discord.TextInputStyleParagraph,
					Value:       cfg.Brackets,
					Placeholder: i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_placeholder_brackets"),
					Required:    false,
				}),
		).
		Build()

	if err := event.Modal(modal); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func TaxSetupModalSubmitHandler(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	guildID := *event.GuildID()
	cName := GetCurrencyName(c, guildID)

	var rateStr string
	if rates := event.Data.StringValues("rate"); len(rates) > 0 {
		rateStr = rates[0]
	}
	minPointsStr := event.Data.Text("min_points")
	var intervalDaysStr string
	if intervals := event.Data.StringValues("interval_days"); len(intervals) > 0 {
		intervalDaysStr = intervals[0]
	}
	var enabledStr string
	if enableds := event.Data.StringValues("enabled"); len(enableds) > 0 {
		enabledStr = enableds[0]
	}
	bracketsStr := event.Data.Text("brackets")

	rate, err := strconv.Atoi(rateStr)
	if err != nil || rate < 0 || rate > 100 {
		return respondModalError(event, i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_err_rate_range"))
	}

	minPoints, err := strconv.ParseInt(minPointsStr, 10, 64)
	if err != nil || minPoints < 0 {
		return respondModalError(event, i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_err_min_points", map[string]any{"currency_name": cName}))
	}

	intervalDays, err := strconv.Atoi(intervalDaysStr)
	if err != nil || intervalDays < 1 || intervalDays > 365 {
		return respondModalError(event, i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_err_interval_range"))
	}

	enabled := false
	enabledStrClean := strings.ToLower(strings.TrimSpace(enabledStr))
	if enabledStrClean == "true" || enabledStrClean == "1" || enabledStrClean == "yes" {
		enabled = true
	}

	bracketsText := strings.ReplaceAll(bracketsStr, "\r\n", "\n")
	_, errParse := parseTaxBrackets(event.Locale(), bracketsText)
	if errParse != nil {
		return respondModalError(event, i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_err_brackets_parse", map[string]any{"error": errParse.Error()}))
	}

	var cfg models.CurrencyTaxConfig
	errLoad := c.GormDB().Where("guild_id = ?", guildID).First(&cfg).Error
	if errLoad != nil {
		if errors.Is(errLoad, gorm.ErrRecordNotFound) {
			cfg = models.CurrencyTaxConfig{
				GuildID:      guildID,
				Rate:         rate,
				MinPoints:    minPoints,
				IntervalDays: intervalDays,
				Enabled:      enabled,
				Brackets:     bracketsText,
				NextTaxTime:  time.Now().Add(time.Duration(intervalDays) * 24 * time.Hour),
			}
			if errCreate := c.GormDB().Create(&cfg).Error; errCreate != nil {
				return errors.NewError(errCreate)
			}
		} else {
			return errors.NewError(errLoad)
		}
	} else {
		prevInterval := cfg.IntervalDays
		cfg.Rate = rate
		cfg.MinPoints = minPoints
		cfg.IntervalDays = intervalDays
		cfg.Enabled = enabled
		cfg.Brackets = bracketsText
		if cfg.NextTaxTime.Before(time.Now()) || cfg.NextTaxTime.IsZero() || prevInterval != intervalDays {
			cfg.NextTaxTime = time.Now().Add(time.Duration(intervalDays) * 24 * time.Hour)
		}
		if errSave := c.GormDB().Save(&cfg).Error; errSave != nil {
			return errors.NewError(errSave)
		}
	}

	statusStr := i18n.TranslateText(event.Locale(), "components.currency.admin.tax_status_disabled")
	if cfg.Enabled {
		statusStr = i18n.TranslateText(event.Locale(), "components.currency.admin.tax_status_enabled")
	}

	msg := i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_success", map[string]any{
		"rate":          cfg.Rate,
		"min_points":    cfg.MinPoints,
		"interval":      cfg.IntervalDays,
		"status":        statusStr,
		"next_time":     discord.NewTimestamp(discord.TimestampStyleLongDateTime, cfg.NextTaxTime).String(),
		"currency_name": cName,
	})

	if errResp := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetEphemeral(true).
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay(msg),
			).WithAccentColor(0x2ECC71),
		),
	); errResp != nil {
		return errors.NewError(errResp)
	}

	return nil
}

func respondModalError(event *events.ModalSubmitInteractionCreate, text string) errors.Error {
	_ = discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetEphemeral(true).
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_setup_error_title")+text),
			).WithAccentColor(0xE74C3C),
		),
	)
	return nil
}

func TaxStatusHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	guildID := *event.GuildID()

	var cfg models.CurrencyTaxConfig
	err := c.GormDB().Where("guild_id = ?", guildID).First(&cfg).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			cfg = models.CurrencyTaxConfig{
				GuildID:      guildID,
				Rate:         0,
				IntervalDays: 0,
				Enabled:      false,
				MinPoints:    0,
				Brackets:     "",
			}
		} else {
			return errors.NewError(err)
		}
	}

	statusStr := i18n.TranslateText(event.Locale(), "components.currency.admin.tax_status_disabled")
	if cfg.Enabled {
		statusStr = i18n.TranslateText(event.Locale(), "components.currency.admin.tax_status_enabled")
	}

	nextTimeStr := "-"
	if !cfg.NextTaxTime.IsZero() {
		nextTimeStr = discord.NewTimestamp(discord.TimestampStyleLongDateTime, cfg.NextTaxTime).String()
	}

	bracketsText := cfg.Brackets
	if bracketsText == "" {
		bracketsText = i18n.TranslateText(event.Locale(), "components.currency.admin.tax_brackets_none")
	} else {
		bracketsText = "```\n" + bracketsText + "\n```"
	}

	cName := GetCurrencyName(c, guildID)

	var sb strings.Builder
	sb.WriteString(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_status_info", map[string]any{
		"enabled":       statusStr,
		"rate":          cfg.Rate,
		"min_points":    cfg.MinPoints,
		"interval":      cfg.IntervalDays,
		"next_time":     nextTimeStr,
		"brackets":      bracketsText,
		"currency_name": cName,
	}))

	var pending []models.CurrencyPendingTax
	errFind := c.GormDB().Where("guild_id = ? AND collected = ? AND exempted = ?", guildID, false, false).
		Order("collect_time asc").Limit(10).Find(&pending).Error
	if errFind != nil {
		return errors.NewError(errFind)
	}
	if len(pending) > 0 {
		sb.WriteString(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_status_pending_title"))
		for _, p := range pending {
			sb.WriteString(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_status_pending_item", map[string]any{
				"user_id":       p.UserID.String(),
				"tax_amount":    p.TaxAmount,
				"collect_time":  discord.NewTimestamp(discord.TimestampStyleLongDateTime, p.CollectTime).String(),
				"currency_name": cName,
			}))
		}
	} else {
		sb.WriteString(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_status_no_pending"))
	}

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetEphemeral(true).
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay(sb.String()),
			).WithAccentColor(0x3498DB),
		),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

const currencyBatchSize = 100

var errTaxClaimContention = fmt.Errorf("pending tax claim contention")

type taxCollectionResult struct {
	Collected int
	Exempted  int
}

func lockForUpdate(tx *gorm.DB) *gorm.DB {
	if tx.Name() != "sqlite" {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

func determineGuildTaxesTx(tx *gorm.DB, cfg *models.CurrencyTaxConfig, now time.Time, overwrite bool, nextTaxTime time.Time) (int, error) {
	var points []models.Currency
	if err := tx.Where("guild_id = ? AND points > 0", cfg.GuildID).Find(&points).Error; err != nil {
		return 0, err
	}

	var existingSet map[snowflake.ID]struct{}
	if len(points) > 0 {
		if overwrite {
			userIDs := make([]snowflake.ID, len(points))
			for i, p := range points {
				userIDs[i] = p.UserID
			}
			for start := 0; start < len(userIDs); start += currencyBatchSize {
				end := min(start+currencyBatchSize, len(userIDs))
				if err := tx.Where("guild_id = ? AND user_id IN ? AND collected = ? AND exempted = ?",
					cfg.GuildID, userIDs[start:end], false, false).
					Delete(&models.CurrencyPendingTax{}).Error; err != nil {
					return 0, err
				}
			}
		} else {
			var existingUserIDs []snowflake.ID
			if err := tx.Model(&models.CurrencyPendingTax{}).
				Where("guild_id = ? AND collected = ? AND exempted = ?", cfg.GuildID, false, false).
				Pluck("user_id", &existingUserIDs).Error; err != nil {
				return 0, err
			}
			existingSet = make(map[snowflake.ID]struct{}, len(existingUserIDs))
			for _, uid := range existingUserIDs {
				existingSet[uid] = struct{}{}
			}
		}
	}

	collectTime := now.Add(7 * 24 * time.Hour) // 1 week later
	pendingRows := make([]models.CurrencyPendingTax, 0, len(points))
	for _, p := range points {
		if !overwrite {
			if _, exists := existingSet[p.UserID]; exists {
				continue // Already has a pending tax, skip to avoid double tax
			}
		}

		taxAmount := calculateUserTaxAmount(p.Points, cfg)
		exempted := taxAmount == 0

		pendingRows = append(pendingRows, models.CurrencyPendingTax{
			ID:            uuid.New(),
			GuildID:       cfg.GuildID,
			UserID:        p.UserID,
			BasePoints:    p.Points,
			TaxAmount:     taxAmount,
			CalculateTime: now,
			CollectTime:   collectTime,
			Collected:     false,
			Exempted:      exempted,
		})
	}

	if len(pendingRows) > 0 {
		if err := tx.CreateInBatches(&pendingRows, currencyBatchSize).Error; err != nil {
			return 0, err
		}
	}

	if err := tx.Model(&models.CurrencyTaxConfig{}).
		Where("guild_id = ?", cfg.GuildID).
		Update("next_tax_time", nextTaxTime).Error; err != nil {
		return 0, err
	}
	cfg.NextTaxTime = nextTaxTime

	return len(pendingRows), nil
}

func determineGuildTax(c *components.Components, guildID snowflake.ID, now time.Time, force bool, overwrite bool) (int, error) {
	var calcCount int
	err := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var cfg models.CurrencyTaxConfig
		if err := lockForUpdate(tx).Where("guild_id = ?", guildID).First(&cfg).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if !cfg.Enabled {
			return nil
		}
		if !force && cfg.NextTaxTime.After(now) {
			return nil
		}

		var nextTaxTime time.Time
		if force {
			nextTaxTime = now.Add(time.Duration(cfg.IntervalDays) * 24 * time.Hour)
		} else {
			nextTaxTime = cfg.NextTaxTime.Add(time.Duration(cfg.IntervalDays) * 24 * time.Hour)
			if nextTaxTime.Before(now) {
				nextTaxTime = now.Add(time.Duration(cfg.IntervalDays) * 24 * time.Hour)
			}
		}

		created, err := determineGuildTaxesTx(tx, &cfg, now, overwrite, nextTaxTime)
		if err != nil {
			return err
		}
		calcCount = created
		return nil
	})
	if err != nil {
		return 0, err
	}
	return calcCount, nil
}

func collectPendingTaxesChunkTx(tx *gorm.DB, guildID snowflake.ID, chunk []models.CurrencyPendingTax) (int, int, error) {
	if len(chunk) == 0 {
		return 0, 0, nil
	}

	chunkIDSet := make(map[uuid.UUID]struct{}, len(chunk))
	chunkIDs := make([]uuid.UUID, 0, len(chunk))
	for _, tax := range chunk {
		if _, exists := chunkIDSet[tax.ID]; !exists {
			chunkIDSet[tax.ID] = struct{}{}
			chunkIDs = append(chunkIDs, tax.ID)
		}
	}
	slices.SortFunc(chunkIDs, func(a, b uuid.UUID) int {
		return bytes.Compare(a[:], b[:])
	})

	var lockedTaxes []models.CurrencyPendingTax
	if err := lockForUpdate(tx).
		Where("id IN ? AND collected = ? AND exempted = ?", chunkIDs, false, false).
		Order("id ASC").
		Find(&lockedTaxes).Error; err != nil {
		return 0, 0, err
	}
	if len(lockedTaxes) == 0 {
		return 0, 0, nil
	}

	lockedByID := make(map[uuid.UUID]models.CurrencyPendingTax, len(lockedTaxes))
	userIDSet := make(map[snowflake.ID]struct{}, len(lockedTaxes))
	userIDs := make([]snowflake.ID, 0, len(lockedTaxes))
	for _, tax := range lockedTaxes {
		lockedByID[tax.ID] = tax
		if _, exists := userIDSet[tax.UserID]; !exists {
			userIDSet[tax.UserID] = struct{}{}
			userIDs = append(userIDs, tax.UserID)
		}
	}
	slices.Sort(userIDs)

	var currencies []models.Currency
	if err := lockForUpdate(tx).Where("guild_id = ? AND user_id IN ?", guildID, userIDs).Order("user_id ASC").Find(&currencies).Error; err != nil {
		return 0, 0, err
	}

	balances := make(map[snowflake.ID]int64, len(currencies))
	for _, cur := range currencies {
		balances[cur.UserID] = cur.Points
	}

	deductions := make(map[snowflake.ID]int64)
	var collectedIDs []uuid.UUID
	var exemptedIDs []uuid.UUID
	var chunkCollected, chunkExempted int

	for _, c := range chunk {
		tax, ok := lockedByID[c.ID]
		if !ok {
			continue
		}
		delete(lockedByID, c.ID)

		pts, exists := balances[tax.UserID]
		if !exists {
			exemptedIDs = append(exemptedIDs, tax.ID)
			continue
		}

		if pts < tax.BasePoints {
			exemptedIDs = append(exemptedIDs, tax.ID)
			chunkExempted++
		} else {
			if tax.TaxAmount > 0 {
				if pts > tax.TaxAmount {
					pts -= tax.TaxAmount
				} else {
					pts = 0
				}
				balances[tax.UserID] = pts
				if tax.TaxAmount > math.MaxInt64-deductions[tax.UserID] {
					deductions[tax.UserID] = math.MaxInt64
				} else {
					deductions[tax.UserID] += tax.TaxAmount
				}
			}
			collectedIDs = append(collectedIDs, tax.ID)
			chunkCollected++
		}
	}

	if len(collectedIDs) > 0 {
		claimRes := tx.Model(&models.CurrencyPendingTax{}).
			Where("id IN ? AND collected = ? AND exempted = ?", collectedIDs, false, false).
			Update("collected", true)
		if claimRes.Error != nil {
			return 0, 0, claimRes.Error
		}
		if claimRes.RowsAffected != int64(len(collectedIDs)) {
			return 0, 0, errTaxClaimContention
		}
	}

	if len(exemptedIDs) > 0 {
		exemptRes := tx.Model(&models.CurrencyPendingTax{}).
			Where("id IN ? AND collected = ? AND exempted = ?", exemptedIDs, false, false).
			Update("exempted", true)
		if exemptRes.Error != nil {
			return 0, 0, exemptRes.Error
		}
		if exemptRes.RowsAffected != int64(len(exemptedIDs)) {
			return 0, 0, errTaxClaimContention
		}
	}

	if len(deductions) > 0 {
		deductUserIDs := make([]snowflake.ID, 0, len(deductions))
		var caseExpr strings.Builder
		caseExpr.WriteString("CASE user_id")
		args := make([]any, 0, len(deductions)*3)
		for _, uid := range userIDs {
			amt, ok := deductions[uid]
			if !ok || amt <= 0 {
				continue
			}
			deductUserIDs = append(deductUserIDs, uid)
			caseExpr.WriteString(" WHEN ? THEN CASE WHEN points >= ? THEN points - ? ELSE 0 END")
			args = append(args, uid, amt, amt)
		}
		caseExpr.WriteString(" ELSE points END")
		if len(deductUserIDs) > 0 {
			if err := tx.Model(&models.Currency{}).
				Where("guild_id = ? AND user_id IN ?", guildID, deductUserIDs).
				Update("points", gorm.Expr(caseExpr.String(), args...)).Error; err != nil {
				return 0, 0, err
			}
		}
	}

	return chunkCollected, chunkExempted, nil
}

func collectPendingTaxes(db *gorm.DB, pending []models.CurrencyPendingTax) (int, int, error) {
	if len(pending) == 0 {
		return 0, 0, nil
	}

	byGuild := make(map[snowflake.ID][]models.CurrencyPendingTax)
	var guildOrder []snowflake.ID
	for _, tax := range pending {
		if _, exists := byGuild[tax.GuildID]; !exists {
			guildOrder = append(guildOrder, tax.GuildID)
		}
		byGuild[tax.GuildID] = append(byGuild[tax.GuildID], tax)
	}

	var collectedCount, exemptedCount int
	for _, guildID := range guildOrder {
		guildTaxes := byGuild[guildID]
		for start := 0; start < len(guildTaxes); start += currencyBatchSize {
			end := min(start+currencyBatchSize, len(guildTaxes))
			chunk := guildTaxes[start:end]

			for len(chunk) > 0 {
				var chunkCollected, chunkExempted int
				errTx := db.Transaction(func(tx *gorm.DB) error {
					var err error
					chunkCollected, chunkExempted, err = collectPendingTaxesChunkTx(tx, guildID, chunk)
					return err
				})
				if errors.Is(errTx, errTaxClaimContention) {
					chunkIDs := make([]uuid.UUID, len(chunk))
					for i, tax := range chunk {
						chunkIDs[i] = tax.ID
					}
					var activeIDs []uuid.UUID
					if err := db.Model(&models.CurrencyPendingTax{}).
						Where("id IN ? AND collected = ? AND exempted = ?", chunkIDs, false, false).
						Pluck("id", &activeIDs).Error; err != nil {
						return collectedCount, exemptedCount, err
					}
					if len(activeIDs) == 0 {
						break
					}
					activeSet := make(map[uuid.UUID]struct{}, len(activeIDs))
					for _, id := range activeIDs {
						activeSet[id] = struct{}{}
					}
					remaining := make([]models.CurrencyPendingTax, 0, len(activeIDs))
					for _, tax := range chunk {
						if _, ok := activeSet[tax.ID]; ok {
							remaining = append(remaining, tax)
						}
					}
					chunk = remaining
					continue
				}
				if errTx != nil {
					return collectedCount, exemptedCount, errTx
				}

				collectedCount += chunkCollected
				exemptedCount += chunkExempted
				break
			}
		}
	}

	return collectedCount, exemptedCount, nil
}

func collectDuePendingTaxes(c *components.Components, guildID *snowflake.ID, now time.Time) (taxCollectionResult, error) {
	var pending []models.CurrencyPendingTax
	query := c.GormDB().Where("collected = ? AND exempted = ? AND collect_time <= ?", false, false, now)
	if guildID != nil {
		query = query.Where("guild_id = ?", *guildID)
	}
	if err := query.Find(&pending).Error; err != nil {
		return taxCollectionResult{}, err
	}

	collected, exempted, err := collectPendingTaxes(c.GormDB(), pending)
	if err != nil {
		slog.Error("failed to execute tax collection transaction", "error", err)
		return taxCollectionResult{Collected: collected, Exempted: exempted}, err
	}
	return taxCollectionResult{Collected: collected, Exempted: exempted}, nil
}

func TaxForceHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	if err := event.DeferCreateMessage(true); err != nil {
		return errors.NewError(err)
	}

	guildID := *event.GuildID()
	now := time.Now()

	overwrite := false
	if opt, ok := event.SlashCommandInteractionData().OptBool("overwrite"); ok {
		overwrite = opt
	}

	calcCount, err := determineGuildTax(c, guildID, now, true, overwrite)
	if err != nil {
		slog.Error("failed force tax determination transaction", "guild_id", guildID, "error", err)
		return errors.NewError(err)
	}
	collectionRes, err := collectDuePendingTaxes(c, &guildID, now)
	if err != nil {
		return errors.NewError(err)
	}

	var sb strings.Builder
	sb.WriteString(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_force_determination", map[string]any{
		"count": calcCount,
	}))
	sb.WriteString("\n")
	sb.WriteString(i18n.TranslateText(event.Locale(), "components.currency.admin.tax_force_collection", map[string]any{
		"collected": collectionRes.Collected,
		"exempted":  collectionRes.Exempted,
	}))

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetEphemeral(true).
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay(sb.String()),
			).WithAccentColor(0xE67E22),
		),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func resetPointsByLevelTx(tx *gorm.DB, guildID snowflake.ID) error {
	var members []models.Member
	if err := tx.Where("guild_id = ?", guildID).Find(&members).Error; err != nil {
		return err
	}

	if err := tx.Model(&models.Currency{}).Where("guild_id = ?", guildID).Update("points", int64(0)).Error; err != nil {
		return err
	}

	if len(members) > 0 {
		currencies := make([]models.Currency, len(members))
		for i, m := range members {
			level := m.XP.Level()
			currencies[i] = models.Currency{
				UserID:  m.UserID,
				GuildID: guildID,
				Points:  int64(xppoint.TotalPoint(level)),
			}
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "user_id"}, {Name: "guild_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"points"}),
		}).CreateInBatches(&currencies, currencyBatchSize).Error; err != nil {
			return err
		}
	}

	return nil
}

func ResetPointsHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	if err := event.DeferCreateMessage(false); err != nil {
		return errors.NewError(err)
	}

	data := event.SlashCommandInteractionData()
	points, hasPoints := data.OptInt("points")
	var targetPoints int64 = 0
	if hasPoints {
		targetPoints = int64(points)
	}

	byLevel := false
	if opt, ok := data.OptBool("by_level"); ok {
		byLevel = opt
	}

	guildID := *event.GuildID()
	cName := GetCurrencyName(c, guildID)

	var msg string
	if byLevel {
		err := c.GormDB().Transaction(func(tx *gorm.DB) error {
			return resetPointsByLevelTx(tx, guildID)
		})
		if err != nil {
			return errors.NewError(err)
		}
		msg = i18n.TranslateText(event.Locale(), "components.currency.admin.reset_by_level_success", map[string]any{
			"currency_name": cName,
		})
	} else {
		if err := c.GormDB().Model(&models.Currency{}).Where("guild_id = ?", guildID).Update("points", targetPoints).Error; err != nil {
			return errors.NewError(err)
		}
		msg = i18n.TranslateText(event.Locale(), "components.currency.admin.reset_success", map[string]any{
			"points":        targetPoints,
			"currency_name": cName,
		})
	}

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetEphemeral(false).
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay(msg),
			).WithAccentColor(0xC0392B),
		),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func criteriaDisplayName(locale discord.Locale, c string, cName string) string {
	if c == "final" {
		return i18n.TranslateText(locale, "components.currency.admin.season_criteria_final", map[string]any{"currency_name": cName})
	}
	return i18n.TranslateText(locale, "components.currency.admin.season_criteria_earned", map[string]any{"currency_name": cName})
}

func SeasonStartHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	data := event.SlashCommandInteractionData()
	name := data.String("name")
	durationDays := data.Int("duration_days")
	startDelayHours, hasDelay := data.OptInt("start_delay_hours")
	criteria := data.String("criteria")
	if criteria == "" {
		criteria = "earned"
	}

	guildID := *event.GuildID()

	var active models.CurrencySeason
	err := c.GormDB().Where("guild_id = ? AND is_active = ?", guildID, true).First(&active).Error
	if err == nil {
		if errResp := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
			SetEphemeral(true).
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.currency.admin.season_err_active_exists", map[string]any{
						"name": active.Name,
					})),
				).WithAccentColor(0xE74C3C),
			),
		); errResp != nil {
			return errors.NewError(errResp)
		}
		return nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return errors.NewError(err)
	}

	startTime := time.Now()
	if hasDelay && startDelayHours > 0 {
		startTime = startTime.Add(time.Duration(startDelayHours) * time.Hour)
	}
	endTime := startTime.AddDate(0, 0, durationDays)

	season := models.CurrencySeason{
		ID:         uuid.New(),
		GuildID:    guildID,
		Name:       name,
		StartTime:  startTime,
		EndTime:    endTime,
		IsActive:   (startTime.Before(time.Now()) || startTime.Equal(time.Now())),
		HasAwarded: false,
		ChannelID:  event.Channel().ID(),
		Criteria:   criteria,
	}

	errTx := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var overlap models.CurrencySeason
		errOverlap := tx.Where("guild_id = ? AND has_awarded = ? AND start_time < ? AND end_time > ?", guildID, false, endTime, startTime).First(&overlap).Error
		if errOverlap == nil {
			return fmt.Errorf("overlap:%s", overlap.Name)
		}
		if !errors.Is(errOverlap, gorm.ErrRecordNotFound) {
			return errOverlap
		}

		if errCreate := tx.Create(&season).Error; errCreate != nil {
			return errCreate
		}
		return nil
	})

	if errTx != nil {
		if after, ok := strings.CutPrefix(errTx.Error(), "overlap:"); ok {
			overlapName := after
			if errResp := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
				SetEphemeral(true).
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.currency.admin.season_err_active_exists", map[string]any{
							"name": overlapName,
						})),
					).WithAccentColor(0xE74C3C),
				),
			); errResp != nil {
				return errors.NewError(errResp)
			}
			return nil
		}
		slog.Error("failed to create new season", "guild_id", guildID, "error", errTx)
		return errors.NewError(errTx)
	}

	cName := GetCurrencyName(c, guildID)
	var msg string
	if season.IsActive {
		msg = i18n.TranslateText(event.Locale(), "components.currency.admin.season_start_success", map[string]any{
			"name":     season.Name,
			"duration": durationDays,
			"criteria": criteriaDisplayName(event.Locale(), criteria, cName),
			"end_time": discord.NewTimestamp(discord.TimestampStyleLongDateTime, season.EndTime).String(),
		})
	} else {
		msg = i18n.TranslateText(event.Locale(), "components.currency.admin.season_start_scheduled", map[string]any{
			"name":       season.Name,
			"criteria":   criteriaDisplayName(event.Locale(), criteria, cName),
			"start_time": discord.NewTimestamp(discord.TimestampStyleLongDateTime, season.StartTime).String(),
			"end_time":   discord.NewTimestamp(discord.TimestampStyleLongDateTime, season.EndTime).String(),
		})
	}

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetEphemeral(false).
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay(msg),
			).WithAccentColor(0x9B59B6),
		),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func closeSeasonTx(tx *gorm.DB, s *models.CurrencySeason) error {
	s.IsActive = false
	s.HasAwarded = true
	if err := tx.Save(s).Error; err != nil {
		return err
	}
	if s.Criteria == "final" {
		var gp []models.Currency
		if err := tx.Where("guild_id = ?", s.GuildID).Find(&gp).Error; err != nil {
			return err
		}
		if len(gp) > 0 {
			seasonUsers := make([]models.CurrencySeasonUser, len(gp))
			for i, p := range gp {
				seasonUsers[i] = models.CurrencySeasonUser{
					SeasonID:     s.ID,
					UserID:       p.UserID,
					GuildID:      s.GuildID,
					PointsEarned: p.Points,
				}
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "season_id"}, {Name: "user_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"guild_id", "points_earned"}),
			}).CreateInBatches(&seasonUsers, currencyBatchSize).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

func SeasonEndHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	if err := event.DeferCreateMessage(true); err != nil {
		return errors.NewError(err)
	}

	guildID := *event.GuildID()

	var active models.CurrencySeason
	if err := c.GormDB().Where("guild_id = ? AND is_active = ?", guildID, true).First(&active).Error; err != nil {
		if errResp := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
			SetEphemeral(true).
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.currency.admin.season_err_no_active")),
				).WithAccentColor(0xE74C3C),
			),
		); errResp != nil {
			return errors.NewError(errResp)
		}
		return nil
	}

	errTx := c.GormDB().Transaction(func(tx *gorm.DB) error {
		return closeSeasonTx(tx, &active)
	})
	if errTx != nil {
		return errors.NewError(errTx)
	}

	announceSeasonResults(c, event.Client(), active.ID)

	msg := i18n.TranslateText(event.Locale(), "components.currency.admin.season_end_early", map[string]any{
		"name": active.Name,
	})

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetEphemeral(true).
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay(msg),
			).WithAccentColor(0x7F8C8D),
		),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func SeasonStatusHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	guildID := *event.GuildID()

	var active models.CurrencySeason
	if err := c.GormDB().Where("guild_id = ? AND is_active = ?", guildID, true).First(&active).Error; err != nil {
		if errResp := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
			SetEphemeral(true).
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.currency.admin.season_err_no_active")),
				).WithAccentColor(0xE74C3C),
			),
		); errResp != nil {
			return errors.NewError(errResp)
		}
		return nil
	}

	var records []models.CurrencySeasonUser
	if active.Criteria == "final" {
		var gp []models.Currency
		errFind := c.GormDB().Where("guild_id = ?", guildID).Order("points desc").Limit(10).Find(&gp).Error
		if errFind != nil {
			return errors.NewError(errFind)
		}
		for _, p := range gp {
			records = append(records, models.CurrencySeasonUser{
				UserID:       p.UserID,
				PointsEarned: p.Points,
			})
		}
	} else {
		if err := c.GormDB().Where("season_id = ?", active.ID).Order("points_earned desc").Limit(10).Find(&records).Error; err != nil {
			return errors.NewError(err)
		}
	}

	cName := GetCurrencyName(c, guildID)

	var rankingLines []string
	if len(records) == 0 {
		rankingLines = append(rankingLines, i18n.TranslateText(event.Locale(), "components.currency.admin.season_ranking_no_data"))
	} else {
		for i, r := range records {
			medal := ""
			switch i {
			case 0:
				medal = "🥇 "
			case 1:
				medal = "🥈 "
			case 2:
				medal = "🥉 "
			default:
				medal = fmt.Sprintf("#%d ", i+1)
			}
			rankingLines = append(rankingLines, i18n.TranslateText(event.Locale(), "components.currency.admin.season_ranking_entry", map[string]any{
				"medal":         medal,
				"user_id":       r.UserID.String(),
				"points":        r.PointsEarned,
				"currency_name": cName,
			}))
		}
	}

	remaining := time.Until(active.EndTime).Round(time.Minute)
	statusStr := i18n.TranslateText(event.Locale(), "components.currency.admin.season_status_active")
	if remaining < 0 {
		remaining = 0
		statusStr = i18n.TranslateText(event.Locale(), "components.currency.admin.season_status_ended")
	}

	msg := i18n.TranslateText(event.Locale(), "components.currency.admin.season_status_info", map[string]any{
		"name":       active.Name,
		"status":     statusStr,
		"criteria":   criteriaDisplayName(event.Locale(), active.Criteria, cName),
		"start_time": discord.NewTimestamp(discord.TimestampStyleLongDateTime, active.StartTime).String(),
		"end_time":   discord.NewTimestamp(discord.TimestampStyleLongDateTime, active.EndTime).String(),
		"remaining":  discord.NewTimestamp(discord.TimestampStyleRelative, time.Now().Add(remaining)).String(),
		"ranking":    strings.Join(rankingLines, "\n"),
	})

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetEphemeral(true).
		SetAllowedMentions(&discord.AllowedMentions{}).
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay(msg),
			).WithAccentColor(0x9B59B6),
		),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func SeasonRankingHandler(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	data := event.SlashCommandInteractionData()
	seasonIDStr, hasID := data.OptString("season_id")

	guildID := *event.GuildID()

	var season models.CurrencySeason
	if hasID {
		sUUID, err := uuid.Parse(seasonIDStr)
		if err != nil {
			if errResp := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
				SetEphemeral(true).
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.currency.admin.season_not_found")),
					).WithAccentColor(0xE74C3C),
				),
			); errResp != nil {
				return errors.NewError(errResp)
			}
			return nil
		}
		if errLoad := c.GormDB().Where("id = ? AND guild_id = ?", sUUID, guildID).First(&season).Error; errLoad != nil {
			if errResp := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
				SetEphemeral(true).
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.currency.admin.season_not_found")),
					).WithAccentColor(0xE74C3C),
				),
			); errResp != nil {
				return errors.NewError(errResp)
			}
			return nil
		}
	} else {
		if errLoad := c.GormDB().Where("guild_id = ? AND is_active = ?", guildID, true).First(&season).Error; errLoad != nil {
			if errLatest := c.GormDB().Where("guild_id = ?", guildID).Order("end_time desc").First(&season).Error; errLatest != nil {
				if errResp := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
					SetEphemeral(true).
					SetIsComponentsV2(true).
					SetComponents(
						discord.NewContainer(
							discord.NewTextDisplay(i18n.TranslateText(event.Locale(), "components.currency.admin.season_err_no_active")),
						).WithAccentColor(0xE74C3C),
					),
				); errResp != nil {
					return errors.NewError(errResp)
				}
				return nil
			}
		}
	}

	var records []models.CurrencySeasonUser
	if season.Criteria == "final" {
		var gp []models.Currency
		errFind := c.GormDB().Where("guild_id = ?", guildID).Order("points desc").Limit(20).Find(&gp).Error
		if errFind != nil {
			return errors.NewError(errFind)
		}
		for _, p := range gp {
			records = append(records, models.CurrencySeasonUser{
				UserID:       p.UserID,
				PointsEarned: p.Points,
			})
		}
	} else {
		if err := c.GormDB().Where("season_id = ?", season.ID).Order("points_earned desc").Limit(20).Find(&records).Error; err != nil {
			return errors.NewError(err)
		}
	}

	cName := GetCurrencyName(c, guildID)

	var rankingLines []string
	if len(records) == 0 {
		rankingLines = append(rankingLines, i18n.TranslateText(event.Locale(), "components.currency.admin.season_ranking_no_data"))
	} else {
		for i, r := range records {
			medal := ""
			switch i {
			case 0:
				medal = "🥇 "
			case 1:
				medal = "🥈 "
			case 2:
				medal = "🥉 "
			default:
				medal = fmt.Sprintf("`#%d` ", i+1)
			}
			rankingLines = append(rankingLines, i18n.TranslateText(event.Locale(), "components.currency.admin.season_ranking_entry", map[string]any{
				"medal":         medal,
				"user_id":       r.UserID.String(),
				"points":        r.PointsEarned,
				"currency_name": cName,
			}))
		}
	}

	title := i18n.TranslateText(event.Locale(), "components.currency.admin.season_ranking_title", map[string]any{
		"name":     season.Name,
		"criteria": criteriaDisplayName(event.Locale(), season.Criteria, cName),
	})

	msg := title + strings.Join(rankingLines, "\n")

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetEphemeral(false).
		SetAllowedMentions(&discord.AllowedMentions{}).
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay(msg),
			).WithAccentColor(0x9B59B6),
		),
	); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func ProcessBackgroundTasks(c *components.Components, client *bot.Client) error {
	now := time.Now()

	// 1. Tax calculations (Determination Phase)
	var activeConfigs []models.CurrencyTaxConfig
	if err := c.GormDB().Where("enabled = ? AND next_tax_time <= ?", true, now).Find(&activeConfigs).Error; err != nil {
		return err
	}
	for _, cfg := range activeConfigs {
		if _, errTx := determineGuildTax(c, cfg.GuildID, now, false, false); errTx != nil {
			slog.Error("failed to process tax determination transaction", "guild_id", cfg.GuildID, "error", errTx)
			return errTx
		}
	}

	// 2. Tax executions (Collection Phase)
	if _, err := collectDuePendingTaxes(c, nil, now); err != nil {
		return err
	}

	// 3. Active seasons ending
	var activeSeasons []models.CurrencySeason
	if err := c.GormDB().Where("is_active = ? AND end_time <= ?", true, now).Find(&activeSeasons).Error; err != nil {
		return err
	}
	for _, s := range activeSeasons {
		errTx := c.GormDB().Transaction(func(tx *gorm.DB) error {
			return closeSeasonTx(tx, &s)
		})
		if errTx == nil {
			if s.ChannelID != 0 {
				go announceSeasonResults(c, client, s.ID)
			}
		} else {
			slog.Error("failed to close season transaction", "season_id", s.ID, "error", errTx)
			return errTx
		}
	}

	// 4. Scheduled seasons that expired before being activated
	var expiredScheduledSeasons []models.CurrencySeason
	if err := c.GormDB().Where("is_active = ? AND has_awarded = ? AND end_time <= ?", false, false, now).Find(&expiredScheduledSeasons).Error; err != nil {
		return err
	}
	for _, s := range expiredScheduledSeasons {
		errTx := c.GormDB().Transaction(func(tx *gorm.DB) error {
			return closeSeasonTx(tx, &s)
		})
		if errTx == nil {
			if s.ChannelID != 0 {
				go announceSeasonResults(c, client, s.ID)
			}
		} else {
			slog.Error("failed to close expired scheduled season transaction", "season_id", s.ID, "error", errTx)
			return errTx
		}
	}

	// 5. Starting scheduled seasons
	var scheduledSeasons []models.CurrencySeason
	if err := c.GormDB().Where("is_active = ? AND has_awarded = ? AND start_time <= ? AND end_time > ?", false, false, now, now).Find(&scheduledSeasons).Error; err != nil {
		return err
	}
	for _, s := range scheduledSeasons {
		var activeToClose []models.CurrencySeason
		errTx := c.GormDB().Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("guild_id = ? AND is_active = ?", s.GuildID, true).Find(&activeToClose).Error; err != nil {
				return err
			}
			for i := range activeToClose {
				if err := closeSeasonTx(tx, &activeToClose[i]); err != nil {
					return err
				}
			}
			s.IsActive = true
			return tx.Save(&s).Error
		})
		if errTx == nil {
			for _, oldSeason := range activeToClose {
				if oldSeason.ChannelID != 0 {
					go announceSeasonResults(c, client, oldSeason.ID)
				}
			}
			if s.ChannelID != 0 {
				cName := GetCurrencyName(c, s.GuildID)
				guildLoc := c.ResolveGuildLocale(c.Ctx(), client, s.GuildID, i18n.DefaultLocale())
				_, _ = client.Rest.CreateMessage(s.ChannelID, discordutil.NewMessageBuilder().
					SetAllowedMentions(&discord.AllowedMentions{}).
					SetContent(i18n.TranslateText(guildLoc, "components.currency.admin.season_start_announcement", map[string]any{
						"name":          s.Name,
						"criteria":      criteriaDisplayName(guildLoc, s.Criteria, cName),
						"end_time":      discord.NewTimestamp(discord.TimestampStyleLongDateTime, s.EndTime).String(),
						"currency_name": cName,
					})).
					BuildCreate())
			}
		} else {
			slog.Error("failed to start scheduled season transaction", "season_id", s.ID, "error", errTx)
			return errTx
		}
	}

	return nil
}

func announceSeasonResults(c *components.Components, client *bot.Client, seasonID uuid.UUID) {
	var season models.CurrencySeason
	if err := c.GormDB().Where("id = ?", seasonID).First(&season).Error; err != nil {
		return
	}

	var records []models.CurrencySeasonUser
	if err := c.GormDB().Where("season_id = ?", seasonID).Order("points_earned desc").Limit(10).Find(&records).Error; err != nil {
		return
	}

	cName := GetCurrencyName(c, season.GuildID)
	guildLoc := c.ResolveGuildLocale(c.Ctx(), client, season.GuildID, i18n.DefaultLocale())

	var sb strings.Builder
	sb.WriteString(i18n.TranslateText(guildLoc, "components.currency.admin.season_end_announcement_title", map[string]any{
		"name":          season.Name,
		"criteria":      criteriaDisplayName(guildLoc, season.Criteria, cName),
		"currency_name": cName,
	}))

	if len(records) == 0 {
		sb.WriteString(i18n.TranslateText(guildLoc, "components.currency.admin.season_end_announcement_no_data", map[string]any{
			"currency_name": cName,
		}))
	} else {
		userIDs := make([]snowflake.ID, len(records))
		for i, r := range records {
			userIDs[i] = r.UserID
		}
		members := resolveRankingMembers(client, season.GuildID, userIDs)

		for i, r := range records {
			medal := ""
			switch i {
			case 0:
				medal = "🥇 "
			case 1:
				medal = "🥈 "
			case 2:
				medal = "🥉 "
			default:
				medal = fmt.Sprintf("`#%d` ", i+1)
			}

			name := fmt.Sprintf("<@%d>", r.UserID)
			if members[i] != nil {
				name = fmt.Sprintf("**%s**", members[i].EffectiveName())
			}
			sb.WriteString(i18n.TranslateText(guildLoc, "components.currency.admin.season_end_announcement_entry", map[string]any{
				"medal":         medal,
				"name":          name,
				"points":        r.PointsEarned,
				"currency_name": cName,
			}))
		}
	}

	channelID := season.ChannelID
	if channelID != 0 {
		_, _ = client.Rest.CreateMessage(channelID, discordutil.NewMessageBuilder().
			SetAllowedMentions(&discord.AllowedMentions{}).
			SetContent(sb.String()).
			BuildCreate())
	}
}

func seasonAutocomplete(c *components.Components, event *events.AutocompleteInteractionCreate) errors.Error {
	query := event.Data.String("season_id")

	var seasons []models.CurrencySeason
	err := c.GormDB().
		Where("guild_id = ? AND (name LIKE ? OR id LIKE ?)", *event.GuildID(), "%"+escapeLike(query)+"%", "%"+escapeLike(query)+"%").
		Limit(25).
		Find(&seasons).Error
	if err != nil {
		return errors.NewError(err)
	}

	choices := make([]discord.AutocompleteChoice, len(seasons))
	for i, s := range seasons {
		choices[i] = discord.AutocompleteChoiceString{
			Name:  fmt.Sprintf("%s (%s)", s.Name, s.ID.String()),
			Value: s.ID.String(),
		}
	}
	if err := event.AutocompleteResult(choices); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "%", "\\%")
	s = strings.ReplaceAll(s, "_", "\\_")
	return s
}
