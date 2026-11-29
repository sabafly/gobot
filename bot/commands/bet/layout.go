package bet

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
)

const (
	// Discord API hard limits (https://docs.discord.com/developers/components/reference)
	discordMaxMessageContentChars = 2000
	discordMaxTextDisplayTotal    = 4000
	discordMaxComponentsTotal     = 40
	discordMaxModalTitleChars     = 45
	discordMaxLabelChars          = 45
	discordMaxButtonLabelChars    = 80
	discordMaxSelectLabelChars    = 100
	discordMaxAutocompleteName    = 100

	// Conservative budgets leaving margin for headers, separators, and extra info containers
	panelTextDisplayBudget = 3600
	listPageTextBudget     = 3500
	resultContentBudget    = 1950
)

var (
	statusEmoji = map[models.BetStatus]string{
		models.BetStatusEntry:     "📝",
		models.BetStatusVoting:    "🗳️",
		models.BetStatusClosed:    "🔒",
		models.BetStatusFinished:  "✅",
		models.BetStatusCancelled: "❌",
	}

	statusColor = map[models.BetStatus]int{
		models.BetStatusEntry:     0x3498DB, // Blue
		models.BetStatusVoting:    0xF1C40F, // Yellow
		models.BetStatusClosed:    0xE67E22, // Orange
		models.BetStatusFinished:  0x2ECC71, // Green
		models.BetStatusCancelled: 0xE74C3C, // Red
	}
)

func statusText(status models.BetStatus, locale discord.Locale) string {
	switch status {
	case models.BetStatusEntry:
		return i18n.TranslateText(locale, "command.bet.status.entry")
	case models.BetStatusVoting:
		return i18n.TranslateText(locale, "command.bet.status.voting")
	case models.BetStatusClosed:
		return i18n.TranslateText(locale, "command.bet.status.closed")
	case models.BetStatusFinished:
		return i18n.TranslateText(locale, "command.bet.status.finished")
	case models.BetStatusCancelled:
		return i18n.TranslateText(locale, "command.bet.status.cancelled")
	default:
		return string(status)
	}
}

func modeDisplayText(mode models.BetMode, locale discord.Locale) string {
	switch mode {
	case models.BetModePoll:
		return i18n.TranslateText(locale, "command.bet.mode.poll")
	case models.BetModeRace:
		return i18n.TranslateText(locale, "command.bet.mode.race")
	default:
		return string(mode)
	}
}

// buildSessionLayout builds the Discord Components V2 panel purely from a SessionView (no DB queries).
// Guarantees recursive component count <= 40 and total TextDisplay characters <= 4,000 even with 25 x 80-char options.
func buildSessionLayout(view *SessionView, currencyName string, locale discord.Locale) []discord.LayoutComponent {
	s := view.Session

	// 1. Header Container
	titleText := fmt.Sprintf("# %s", s.Title)
	statusMetaText := fmt.Sprintf(
		"%s %s %s\n%s <@%d> | %s %s",
		i18n.TranslateText(locale, "command.bet.layout.status_label"),
		statusEmoji[s.Status],
		statusText(s.Status, locale),
		i18n.TranslateText(locale, "command.bet.layout.organizer_label"),
		s.OwnerID,
		i18n.TranslateText(locale, "command.bet.layout.mode_label"),
		modeDisplayText(s.Mode, locale),
	)

	header := discord.NewContainer().WithAccentColor(statusColor[s.Status])
	header = header.AddComponents(
		discord.NewTextDisplay(titleText),
		discord.NewTextDisplay(statusMetaText),
	)

	usedChars := utf8.RuneCountInString(titleText) + utf8.RuneCountInString(statusMetaText)

	var metaLines []string
	if s.Mode == models.BetModeRace && s.EntryFee > 0 {
		metaLines = append(metaLines, fmt.Sprintf("%s %d %s",
			i18n.TranslateText(locale, "command.bet.layout.entry_fee_label"), s.EntryFee, currencyName))
	}
	if s.PrizePool > 0 {
		metaLines = append(metaLines, fmt.Sprintf("%s %d %s",
			i18n.TranslateText(locale, "command.bet.layout.prize_pool_label"), s.PrizePool, currencyName))
	}
	if s.AllowVoteChange {
		metaLines = append(metaLines, i18n.TranslateText(locale, "command.bet.layout.vote_change_allowed"))
	}
	if s.Mode == models.BetModeRace && s.EntryDeadline != nil && s.Status == models.BetStatusEntry {
		ts := s.EntryDeadline.Unix()
		metaLines = append(metaLines, fmt.Sprintf("%s %s (%s)",
			i18n.TranslateText(locale, "command.bet.layout.entry_deadline_label"),
			discord.FormattedTimestampMention(ts, discord.TimestampStyleShortDateShortTime),
			discord.FormattedTimestampMention(ts, discord.TimestampStyleRelative),
		))
	}
	if s.VoteDeadline != nil && (s.Status == models.BetStatusVoting || (s.Mode == models.BetModeRace && s.Status == models.BetStatusEntry)) {
		ts := s.VoteDeadline.Unix()
		metaLines = append(metaLines, fmt.Sprintf("%s %s (%s)",
			i18n.TranslateText(locale, "command.bet.layout.deadline_label"),
			discord.FormattedTimestampMention(ts, discord.TimestampStyleShortDateShortTime),
			discord.FormattedTimestampMention(ts, discord.TimestampStyleRelative),
		))
	}
	if len(metaLines) > 0 {
		metaText := strings.Join(metaLines, "\n")
		usedChars += utf8.RuneCountInString(metaText)
		header = header.AddComponents(
			discord.NewSmallSeparator(),
			discord.NewTextDisplay(metaText),
		)
	}

	// 2. Options / Entrants Container (strictly budgeted within panelTextDisplayBudget)
	body := discord.NewContainer().WithAccentColor(0x95A5A6)
	if s.Mode == models.BetModeRace && s.Status == models.BetStatusEntry {
		sectionTitle := i18n.TranslateText(locale, "command.bet.layout.entrants_title")
		usedChars += utf8.RuneCountInString(sectionTitle)
		body = body.AddComponents(
			discord.NewTextDisplay(sectionTitle),
			discord.NewSmallSeparator(),
		)
		if len(view.Options) == 0 {
			body = body.AddComponents(
				discord.NewTextDisplay(i18n.TranslateText(locale, "command.bet.layout.no_entrants")),
			)
		} else {
			summaryLines := []string{
				fmt.Sprintf("%s %d / %d",
					i18n.TranslateText(locale, "command.bet.layout.total_entrants_label"),
					view.EntrantCount, models.MaxBetOptions),
			}
			if view.EntryFeePool > 0 {
				summaryLines = append(summaryLines, fmt.Sprintf("%s %d %s",
					i18n.TranslateText(locale, "command.bet.layout.entry_pool_label"),
					view.EntryFeePool, currencyName))
			}
			summaryText := strings.Join(summaryLines, "\n")
			listBudget := max(panelTextDisplayBudget-usedChars-utf8.RuneCountInString(summaryText), 200)

			var lines []string
			for i, item := range view.Options {
				lines = append(lines, fmt.Sprintf("%d. %s", i+1, formatOptionDisplay(s.Mode, item.Option)))
			}
			body = body.AddComponents(
				discord.NewTextDisplay(truncateRunes(strings.Join(lines, "\n"), listBudget)),
				discord.NewSmallSeparator(),
				discord.NewTextDisplay(summaryText),
			)
		}
	} else {
		sectionTitle := i18n.TranslateText(locale, "command.bet.layout.options_title")
		usedChars += utf8.RuneCountInString(sectionTitle)
		body = body.AddComponents(
			discord.NewTextDisplay(sectionTitle),
			discord.NewSmallSeparator(),
		)
		if len(view.Options) == 0 {
			body = body.AddComponents(
				discord.NewTextDisplay(i18n.TranslateText(locale, "command.bet.layout.no_options")),
			)
		} else {
			summaryLines := []string{
				i18n.TranslateText(locale, "command.bet.layout.total_label") + " " +
					i18n.TranslateText(locale, "command.bet.layout.votes_points", map[string]any{
						"currency_name": currencyName,
						"votes":         view.TotalWagers,
						"points":        view.TotalBetPool,
					}),
			}
			if view.EntryFeePool > 0 {
				summaryLines = append(summaryLines, fmt.Sprintf("%s %d %s",
					i18n.TranslateText(locale, "command.bet.layout.entry_pool_label"),
					view.EntryFeePool, currencyName))
			}
			summaryText := strings.Join(summaryLines, "\n")
			listBudget := max(panelTextDisplayBudget-usedChars-utf8.RuneCountInString(summaryText), 200)

			linesText := renderBudgetedOptionLines(s.Mode, view.Options, currencyName, locale, listBudget)
			body = body.AddComponents(
				discord.NewTextDisplay(linesText),
				discord.NewSmallSeparator(),
				discord.NewTextDisplay(summaryText),
			)
		}
	}

	components := []discord.LayoutComponent{header, body}

	// 3. Action Buttons (independent Cancel button avoids SelectMenu 25-option overflow)
	actionRow := discord.NewActionRow()
	switch s.Status {
	case models.BetStatusEntry:
		actionRow = actionRow.AddComponents(
			discord.NewPrimaryButton(
				truncateRunes(i18n.TranslateText(locale, "command.bet.button.entry"), discordMaxButtonLabelChars),
				fmt.Sprintf("bet:entry_btn:%s", s.ID),
			),
			discord.NewSuccessButton(
				truncateRunes(i18n.TranslateText(locale, "command.bet.button.start_vote"), discordMaxButtonLabelChars),
				fmt.Sprintf("bet:start_vote_btn:%s", s.ID),
			),
			discord.NewDangerButton(
				truncateRunes(i18n.TranslateText(locale, "command.bet.button.cancel"), discordMaxButtonLabelChars),
				fmt.Sprintf("bet:cancel_btn:%s", s.ID),
			),
		)
	case models.BetStatusVoting:
		actionRow = actionRow.AddComponents(
			discord.NewPrimaryButton(
				truncateRunes(i18n.TranslateText(locale, "command.bet.button.vote"), discordMaxButtonLabelChars),
				fmt.Sprintf("bet:wager_btn:%s", s.ID),
			),
			discord.NewSecondaryButton(
				truncateRunes(i18n.TranslateText(locale, "command.bet.button.close_vote"), discordMaxButtonLabelChars),
				fmt.Sprintf("bet:close_vote_btn:%s", s.ID),
			),
			discord.NewDangerButton(
				truncateRunes(i18n.TranslateText(locale, "command.bet.button.cancel"), discordMaxButtonLabelChars),
				fmt.Sprintf("bet:cancel_btn:%s", s.ID),
			),
		)
	case models.BetStatusClosed:
		actionRow = actionRow.AddComponents(
			discord.NewSuccessButton(
				truncateRunes(i18n.TranslateText(locale, "command.bet.button.decide_result"), discordMaxButtonLabelChars),
				fmt.Sprintf("bet:decide_btn:%s", s.ID),
			),
			discord.NewDangerButton(
				truncateRunes(i18n.TranslateText(locale, "command.bet.button.cancel"), discordMaxButtonLabelChars),
				fmt.Sprintf("bet:cancel_btn:%s", s.ID),
			),
		)
	}
	if len(actionRow.Components) > 0 {
		components = append(components, actionRow)
	}

	return components
}

// renderBudgetedOptionLines renders all option lines while guaranteeing the joined text fits within budget.
// If full labels exceed budget, each label is proportionally shortened so all 25 options remain visible.
func renderBudgetedOptionLines(mode models.BetMode, items []OptionSummary, currencyName string, locale discord.Locale, budget int) string {
	render := func(maxLabelLen int) string {
		lines := make([]string, len(items))
		for i, item := range items {
			marker := fmt.Sprintf("%d.", i+1)
			if item.Option.IsWinner {
				marker = "🏆"
			}
			display := formatOptionDisplay(mode, item.Option)
			if maxLabelLen > 0 && mode == models.BetModePoll {
				display = truncateRunes(display, maxLabelLen)
			}
			stat := i18n.TranslateText(locale, "command.bet.layout.option_votes", map[string]any{
				"currency_name": currencyName,
				"votes":         item.WagerCount,
				"points":        item.TotalAmount,
			})
			lines[i] = fmt.Sprintf("%s %s — %s", marker, display, stat)
		}
		return strings.Join(lines, "\n")
	}

	full := render(0)
	if utf8.RuneCountInString(full) <= budget {
		return full
	}

	for _, capLen := range []int{50, 35, 25, 16, 10} {
		candidate := render(capLen)
		if utf8.RuneCountInString(candidate) <= budget {
			return candidate
		}
	}
	return truncateRunes(render(10), budget)
}

// buildListPages partitions active session lines into pages whose TextDisplay characters stay strictly <= listPageTextBudget.
func buildListPages(sessions []models.BetSession, locale discord.Locale) [][]string {
	if len(sessions) == 0 {
		return nil
	}
	title := i18n.TranslateText(locale, "command.bet.message.list_title")
	// Reserve room for title + page footer ("Page X / Y")
	bodyBudget := max(listPageTextBudget-utf8.RuneCountInString(title)-64, 500)

	var pages [][]string
	var current []string
	currentLen := 0

	for _, s := range sessions {
		link := ""
		if s.MessageID != 0 {
			link = fmt.Sprintf(" — [Jump](https://discord.com/channels/%d/%d/%d)", s.GuildID, s.ChannelID, s.MessageID)
		}
		line := fmt.Sprintf("%s **%s** (%s / %s)%s",
			statusEmoji[s.Status],
			s.Title,
			modeDisplayText(s.Mode, locale),
			statusText(s.Status, locale),
			link,
		)
		lineLen := utf8.RuneCountInString(line)
		addedLen := lineLen
		if len(current) > 0 {
			addedLen++ // newline
		}

		if len(current) > 0 && currentLen+addedLen > bodyBudget {
			pages = append(pages, current)
			current = []string{line}
			currentLen = lineLen
		} else {
			current = append(current, line)
			currentLen += addedLen
		}
	}
	if len(current) > 0 {
		pages = append(pages, current)
	}
	return pages
}

// buildListPageLayout builds the Components V2 layout for a single page of /bet list with Prev/Next buttons.
func buildListPageLayout(pages [][]string, pageIdx int, locale discord.Locale) []discord.LayoutComponent {
	if len(pages) == 0 {
		return []discord.LayoutComponent{
			discord.NewContainer(
				discord.NewTextDisplay(i18n.TranslateText(locale, "command.bet.message.list_empty")),
			).WithAccentColor(0x3498DB),
		}
	}
	if pageIdx < 0 {
		pageIdx = 0
	}
	if pageIdx >= len(pages) {
		pageIdx = len(pages) - 1
	}

	title := i18n.TranslateText(locale, "command.bet.message.list_title")
	if len(pages) > 1 {
		title = fmt.Sprintf("%s (%d/%d)", title, pageIdx+1, len(pages))
	}

	container := discord.NewContainer(
		discord.NewTextDisplay(title),
		discord.NewSmallSeparator(),
		discord.NewTextDisplay(strings.Join(pages[pageIdx], "\n")),
	).WithAccentColor(0x3498DB)

	layout := []discord.LayoutComponent{container}
	if len(pages) > 1 {
		prevBtn := discord.NewSecondaryButton(
			truncateRunes(i18n.TranslateText(locale, "command.bet.button.prev_page"), discordMaxButtonLabelChars),
			fmt.Sprintf("bet:list_page:%d", pageIdx-1),
		)
		if pageIdx == 0 {
			prevBtn = prevBtn.AsDisabled()
		}
		nextBtn := discord.NewSecondaryButton(
			truncateRunes(i18n.TranslateText(locale, "command.bet.button.next_page"), discordMaxButtonLabelChars),
			fmt.Sprintf("bet:list_page:%d", pageIdx+1),
		)
		if pageIdx >= len(pages)-1 {
			nextBtn = nextBtn.AsDisabled()
		}
		layout = append(layout, discord.NewActionRow(prevBtn, nextBtn))
	}
	return layout
}

// formatWinnerSummary joins winner labels within maxRunes, summarizing remaining count when overflowing.
func formatWinnerSummary(labels []string, maxRunes int, locale discord.Locale) string {
	if len(labels) == 0 {
		return ""
	}
	joined := strings.Join(labels, ", ")
	if utf8.RuneCountInString(joined) <= maxRunes {
		return joined
	}

	var kept []string
	used := 0
	for i, lbl := range labels {
		remaining := len(labels) - i
		suffix := i18n.TranslateText(locale, "command.bet.message.winners_more", map[string]any{
			"count": remaining,
		})
		sep := ""
		if len(kept) > 0 {
			sep = ", "
		}
		candidateLen := used + utf8.RuneCountInString(sep) + utf8.RuneCountInString(lbl) + utf8.RuneCountInString(suffix)
		if candidateLen > maxRunes {
			if len(kept) == 0 {
				return truncateRunes(lbl, max(maxRunes-utf8.RuneCountInString(suffix), 10)) + suffix
			}
			return strings.Join(kept, ", ") + suffix
		}
		kept = append(kept, lbl)
		used += utf8.RuneCountInString(sep) + utf8.RuneCountInString(lbl)
	}
	return strings.Join(kept, ", ")
}

func formatOptionDisplay(mode models.BetMode, opt models.BetSessionOption) string {
	if mode == models.BetModeRace && opt.EntrantUserID != nil {
		return fmt.Sprintf("<@%d>", *opt.EntrantUserID)
	}
	return opt.Label
}
