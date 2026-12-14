/*
 * gobot -- a useful discord bot
 *
 * Copyright (C) 2024 Sabafly Developers
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package panels

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/sabafly/gobot/internal/admin"
	"github.com/sabafly/gobot/internal/adminclient"
	"github.com/sabafly/gobot/tui/ui"
)

const (
	maxLogsRetained      = 2000
	logsReconnectDelay   = 3 * time.Second
	logsFilterPromptText = "Filter: "
)

var logLevelCycle = []string{"", "DEBUG", "INFO", "WARN", "ERROR"}
var captureLevelCycle = []string{"auto", "debug", "info", "warn", "error"}

type logsInitialLoadedMsg struct {
	Gen          uint64
	Resp         admin.LogsResponse
	CaptureLevel *admin.LogLevelResponse
	Err          error
}

type logCaptureLevelUpdatedMsg struct {
	Resp admin.LogLevelResponse
	Err  error
}

type logStreamEvent struct {
	Entry *admin.LogEntry
	Err   error
}

type logStreamMsg struct {
	Gen uint64
	Ev  logStreamEvent
}

type logReconnectTickMsg struct {
	Gen uint64
}

type ringBuffer[T any] struct {
	buf   []T
	head  int
	count int
	cap   int
}

func newRingBuffer[T any](capacity int) ringBuffer[T] {
	return ringBuffer[T]{cap: capacity}
}

func (r *ringBuffer[T]) len() int {
	return r.count
}

func (r *ringBuffer[T]) at(i int) *T {
	return &r.buf[(r.head+i)%len(r.buf)]
}

func (r *ringBuffer[T]) push(item T) (T, bool) {
	var zero T
	if r.cap <= 0 {
		return zero, false
	}
	if len(r.buf) < r.cap {
		r.buf = append(r.buf, item)
		r.count = len(r.buf)
		return zero, false
	}
	evicted := r.buf[r.head]
	r.buf[r.head] = item
	r.head = (r.head + 1) % r.cap
	return evicted, true
}

func (r *ringBuffer[T]) clear() {
	clear(r.buf)
	r.buf = r.buf[:0]
	r.head = 0
	r.count = 0
}

type cachedLogEntry struct {
	formatted string
	wrapped   []string
}

// LogsPanel renders buffered and live SSE slog streams with filtering and auto-follow scrolling.
type LogsPanel struct {
	theme        ui.Theme
	vp           viewport.Model
	searchInput  textinput.Model
	searching    bool
	paused       bool
	follow       bool
	loading      bool
	streaming    bool
	reconnecting bool
	streamErr    string

	levelIdx          int
	captureMode       string
	captureEffective  string
	captureUpdating   bool
	appliedQuery      string
	lastSeq           uint64
	entries           ringBuffer[cachedLogEntry]
	pausedBuf         ringBuffer[admin.LogEntry]
	totalWrappedLines int
	wrapWidth         int

	streamGen    uint64
	streamCancel context.CancelFunc
	streamCh     chan logStreamEvent
	streamWG     sync.WaitGroup

	width  int
	height int
}

// NewLogsPanel constructs the real-time slog viewer panel.
func NewLogsPanel(theme ui.Theme) *LogsPanel {
	vp := viewport.New(viewport.WithWidth(76), viewport.WithHeight(20))
	vp.SoftWrap = false
	si := ui.NewRealCursorInput("keyword (Enter apply, Esc cancel)", 36)
	return &LogsPanel{
		theme:       theme,
		vp:          vp,
		searchInput: si,
		follow:      true,
		entries:     newRingBuffer[cachedLogEntry](maxLogsRetained),
		pausedBuf:   newRingBuffer[admin.LogEntry](maxLogsRetained),
		wrapWidth:   max(vp.Width(), 1),
	}
}

func (p *LogsPanel) ID() string                           { return "logs" }
func (p *LogsPanel) Title() string                        { return "Logs" }
func (p *LogsPanel) RequiredPermission() admin.Permission { return admin.PermLogsRead }
func (p *LogsPanel) CapturingInput() bool                 { return p.searching }

func (p *LogsPanel) Close() {
	p.stopStream()
}

func (p *LogsPanel) Cursor() *tea.Cursor {
	if !p.searching || !p.searchInput.Focused() {
		return nil
	}
	c := p.searchInput.Cursor()
	if c == nil {
		return nil
	}
	cur := *c
	cur.X += lipgloss.Width(logsFilterPromptText)
	cur.Y += 1
	return &cur
}

func (p *LogsPanel) ShortHelp(ctx ui.PanelContext) []key.Binding {
	bindings := []key.Binding{
		key.NewBinding(key.WithKeys("l"), key.WithHelp("l", "level")),
	}
	if ctx.HasPerm(admin.PermOpsExecute) {
		bindings = append(bindings, key.NewBinding(key.WithKeys("C"), key.WithHelp("C", "capture")))
	}
	bindings = append(bindings,
		key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "search")),
		key.NewBinding(key.WithKeys("space"), key.WithHelp("space", "pause/resume")),
		key.NewBinding(key.WithKeys("G"), key.WithHelp("G", "follow")),
		key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "reload")),
	)
	return bindings
}

func (p *LogsPanel) Init(ctx ui.PanelContext) tea.Cmd {
	return p.reloadAndStream(ctx)
}

func (p *LogsPanel) Update(msg tea.Msg, ctx ui.PanelContext) (ui.Panel, tea.Cmd) {
	switch m := msg.(type) {
	case ui.PanelActivatedMsg:
		if m.ID == p.ID() && !p.streaming && !p.loading {
			return p, p.reloadAndStream(ctx)
		}
	case ui.PanelDeactivatedMsg:
		if m.ID == p.ID() {
			p.loading = false
			p.stopStream()
			return p, nil
		}
	case logsInitialLoadedMsg:
		if m.Gen != p.streamGen {
			return p, nil
		}
		p.loading = false
		if m.Err != nil {
			if adminclient.IsUnauthorized(m.Err) {
				p.stopStream()
				return p, func() tea.Msg { return ui.UnauthorizedMsg{Err: m.Err} }
			}
			p.streamErr = m.Err.Error()
			p.syncViewportContent()
			return p, nil
		}
		p.entries.clear()
		p.totalWrappedLines = 0
		p.pausedBuf.clear()
		p.lastSeq = 0
		startIdx := 0
		if len(m.Resp.Entries) > maxLogsRetained {
			startIdx = len(m.Resp.Entries) - maxLogsRetained
		}
		for i, e := range m.Resp.Entries {
			if e.Seq > p.lastSeq {
				p.lastSeq = e.Seq
			}
			if i >= startIdx {
				p.appendCachedEntry(e)
			}
		}
		if m.Resp.NextSeq > 1 && m.Resp.NextSeq-1 > p.lastSeq {
			p.lastSeq = m.Resp.NextSeq - 1
		}
		if m.CaptureLevel != nil {
			p.captureMode = m.CaptureLevel.Mode
			p.captureEffective = m.CaptureLevel.EffectiveLevel
		}
		p.streamErr = ""
		p.syncViewportContent()
		return p, p.startStreamCmd(ctx.Client, m.Gen)

	case logCaptureLevelUpdatedMsg:
		p.captureUpdating = false
		if m.Err != nil {
			if adminclient.IsUnauthorized(m.Err) {
				p.stopStream()
				return p, func() tea.Msg { return ui.UnauthorizedMsg{Err: m.Err} }
			}
			p.streamErr = m.Err.Error()
			p.syncViewportContent()
			return p, nil
		}
		p.captureMode = m.Resp.Mode
		p.captureEffective = m.Resp.EffectiveLevel
		p.streamErr = ""
		return p, p.reloadAndStream(ctx)

	case logStreamMsg:
		if m.Gen != p.streamGen {
			return p, nil
		}
		if m.Ev.Err != nil {
			p.streaming = false
			if adminclient.IsUnauthorized(m.Ev.Err) {
				p.stopStream()
				return p, func() tea.Msg { return ui.UnauthorizedMsg{Err: m.Ev.Err} }
			}
			p.reconnecting = true
			p.streamErr = m.Ev.Err.Error()
			return p, tea.Tick(logsReconnectDelay, func(time.Time) tea.Msg {
				return logReconnectTickMsg{Gen: m.Gen}
			})
		}
		if m.Ev.Entry != nil {
			entry := *m.Ev.Entry
			if entry.Seq == 0 || entry.Seq > p.lastSeq {
				if entry.Seq > p.lastSeq {
					p.lastSeq = entry.Seq
				}
				if p.paused {
					p.pausedBuf.push(entry)
				} else {
					p.appendCachedEntry(entry)
					p.syncViewportContent()
				}
			}
		}
		return p, p.waitStreamCmd(m.Gen, p.streamCh)

	case logReconnectTickMsg:
		if m.Gen != p.streamGen || !p.reconnecting {
			return p, nil
		}
		p.reconnecting = false
		return p, p.startStreamCmd(ctx.Client, m.Gen)

	case tea.KeyPressMsg:
		if p.searching {
			switch m.String() {
			case "esc":
				p.searching = false
				p.searchInput.Blur()
				return p, nil
			case "enter":
				p.searching = false
				p.searchInput.Blur()
				p.appliedQuery = strings.TrimSpace(p.searchInput.Value())
				return p, p.reloadAndStream(ctx)
			}
			var cmd tea.Cmd
			p.searchInput, cmd = p.searchInput.Update(msg)
			return p, cmd
		}

		switch m.String() {
		case "/":
			p.searching = true
			return p, p.searchInput.Focus()
		case "c":
			if p.appliedQuery != "" || p.searchInput.Value() != "" {
				p.appliedQuery = ""
				p.searchInput.SetValue("")
				return p, p.reloadAndStream(ctx)
			}
			return p, nil
		case "l":
			p.levelIdx = (p.levelIdx + 1) % len(logLevelCycle)
			return p, p.reloadAndStream(ctx)
		case "C":
			if !ctx.HasPerm(admin.PermOpsExecute) || p.captureUpdating || ctx.Client == nil {
				return p, nil
			}
			nextMode := nextCaptureLevelMode(p.captureMode)
			p.captureUpdating = true
			client := ctx.Client
			return p, func() tea.Msg {
				reqCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				resp, err := client.SetLogLevel(reqCtx, nextMode)
				return logCaptureLevelUpdatedMsg{Resp: resp, Err: err}
			}
		case "space":
			p.paused = !p.paused
			if !p.paused && p.pausedBuf.len() > 0 {
				for i := range p.pausedBuf.len() {
					p.appendCachedEntry(*p.pausedBuf.at(i))
				}
				p.pausedBuf.clear()
				p.syncViewportContent()
			}
			return p, nil
		case "r":
			return p, p.reloadAndStream(ctx)
		case "j", "down":
			p.vp.ScrollDown(1)
			p.follow = p.vp.AtBottom()
			return p, nil
		case "k", "up":
			p.vp.ScrollUp(1)
			p.follow = p.vp.AtBottom()
			return p, nil
		case "pgdown":
			p.vp.PageDown()
			p.follow = p.vp.AtBottom()
			return p, nil
		case "pgup":
			p.vp.PageUp()
			p.follow = false
			return p, nil
		case "g":
			p.vp.GotoTop()
			p.follow = false
			return p, nil
		case "G":
			p.follow = true
			p.vp.GotoBottom()
			return p, nil
		}
	}

	var cmd tea.Cmd
	p.vp, cmd = p.vp.Update(msg)
	return p, cmd
}

func (p *LogsPanel) View(width, height int) string {
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	if p.width != width || p.height != height {
		prevWidth := p.width
		p.width = width
		p.height = height
		p.vp.SetWidth(width)
		p.vp.SetHeight(max(height-2, 1))
		ui.SetInputWidth(&p.searchInput, max(width-lipgloss.Width(logsFilterPromptText)-22, 16))
		newWrapW := max(p.vp.Width(), 1)
		if prevWidth == 0 || newWrapW != p.wrapWidth {
			p.syncViewportContent()
		} else if p.follow {
			p.vp.GotoBottom()
		}
	}

	lvlLabel := logLevelCycle[p.levelIdx]
	if lvlLabel == "" {
		lvlLabel = "ALL"
	}

	streamBadge := p.theme.MutedText.Render("IDLE")
	switch {
	case p.loading:
		streamBadge = p.theme.BadgeInfo.Render("LOADING")
	case p.paused:
		streamBadge = p.theme.BadgeWarn.Render(fmt.Sprintf("PAUSED (+%d)", p.pausedBuf.len()))
	case p.reconnecting:
		streamBadge = p.theme.BadgeWarn.Render("RECONNECTING")
	case p.streaming:
		streamBadge = p.theme.BadgeOK.Render("LIVE")
	case p.streamErr != "":
		streamBadge = p.theme.BadgeErr.Render("ERROR")
	}

	followLabel := "follow:off"
	if p.follow {
		followLabel = "follow:on"
	}
	capBadge := ""
	if p.captureEffective != "" {
		capText := strings.ToUpper(p.captureMode)
		if capText == "" || capText == "AUTO" {
			capBadge = "  " + p.theme.BadgeInfo.Render("Cap:AUTO("+p.captureEffective+")")
		} else {
			capBadge = "  " + p.theme.BadgeInfo.Render("Cap:"+capText)
		}
	}
	header := ui.TruncateWidth(
		p.theme.CardTitle.Render("Live Logs")+"  "+
			streamBadge+"  "+
			p.theme.BadgeInfo.Render("Level:"+lvlLabel)+
			capBadge+"  "+
			p.theme.MutedText.Render(fmt.Sprintf("entries:%d  %s  [l] filter [C] capture [space] pause [G] bottom", p.entries.len(), followLabel)),
		width,
	)

	prompt := p.theme.InputPrompt.Render(logsFilterPromptText)
	searchSuffix := ""
	if p.searching {
		searchSuffix = "  " + p.theme.MutedText.Render("(Enter apply, Esc cancel)")
	} else if p.appliedQuery != "" {
		searchSuffix = "  " + p.theme.MutedText.Render("(active; [c] clear)")
	}
	filterLine := prompt + p.searchInput.View() + searchSuffix
	if lipgloss.Width(filterLine) > width {
		// Keep cursor position exact while preventing line wrapping on narrow widths.
		maxRest := max(width-lipgloss.Width(prompt), 1)
		filterLine = prompt + ui.TruncateWidth(p.searchInput.View(), maxRest)
	}

	return lipgloss.JoinVertical(
		lipgloss.Left,
		header,
		filterLine,
		p.vp.View(),
	)
}

func (p *LogsPanel) currentFilter() admin.LogFilter {
	return admin.LogFilter{
		MinLevel: logLevelCycle[p.levelIdx],
		Query:    p.appliedQuery,
		Limit:    300,
	}
}

func (p *LogsPanel) reloadAndStream(ctx ui.PanelContext) tea.Cmd {
	p.stopStream()
	p.loading = true
	p.reconnecting = false
	p.streamErr = ""
	gen := p.streamGen
	filter := p.currentFilter()
	client := ctx.Client
	return func() tea.Msg {
		if client == nil {
			return logsInitialLoadedMsg{Gen: gen, Err: fmt.Errorf("admin client not initialized")}
		}
		reqCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := client.ListLogs(reqCtx, filter)
		var capPtr *admin.LogLevelResponse
		if err == nil {
			if capResp, capErr := client.GetLogLevel(reqCtx); capErr == nil {
				capPtr = &capResp
			} else if adminclient.IsUnauthorized(capErr) {
				err = capErr
			}
		}
		return logsInitialLoadedMsg{Gen: gen, Resp: resp, CaptureLevel: capPtr, Err: err}
	}
}

func nextCaptureLevelMode(cur string) string {
	norm := strings.ToLower(strings.TrimSpace(cur))
	for i, m := range captureLevelCycle {
		if m == norm {
			return captureLevelCycle[(i+1)%len(captureLevelCycle)]
		}
	}
	return captureLevelCycle[1] // "debug"
}

func (p *LogsPanel) stopStream() {
	p.streamGen++
	p.streaming = false
	p.reconnecting = false
	if p.streamCancel != nil {
		p.streamCancel()
		p.streamCancel = nil
	}
	p.streamWG.Wait()
	p.streamCh = nil
}

func (p *LogsPanel) startStreamCmd(client *adminclient.Client, gen uint64) tea.Cmd {
	if client == nil || gen != p.streamGen {
		return nil
	}
	if p.streamCancel != nil {
		p.streamCancel()
		p.streamCancel = nil
	}
	p.streamWG.Wait()
	streamCtx, cancel := context.WithCancel(context.Background())
	ch := make(chan logStreamEvent, 64)
	p.streamCancel = cancel
	p.streamCh = ch
	p.streaming = true

	filter := p.currentFilter()
	filter.AfterSeq = p.lastSeq

	p.streamWG.Add(1)
	go func() {
		defer p.streamWG.Done()
		defer close(ch)
		err := client.StreamLogs(streamCtx, filter, func(entry admin.LogEntry) error {
			eCopy := entry
			if entry.Attrs != nil {
				eCopy.Attrs = maps.Clone(entry.Attrs)
			}
			select {
			case ch <- logStreamEvent{Entry: &eCopy}:
				return nil
			case <-streamCtx.Done():
				return streamCtx.Err()
			}
		})
		if streamCtx.Err() != nil {
			return
		}
		if err == nil {
			err = fmt.Errorf("log stream closed by server")
		}
		select {
		case ch <- logStreamEvent{Err: err}:
		case <-streamCtx.Done():
		}
	}()

	return p.waitStreamCmd(gen, ch)
}

func (p *LogsPanel) waitStreamCmd(gen uint64, ch <-chan logStreamEvent) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return nil
		}
		return logStreamMsg{Gen: gen, Ev: ev}
	}
}

func wrapEntryLines(text string, width int) []string {
	return strings.Split(ui.WrapViewportText(text, width), "\n")
}

func (p *LogsPanel) appendCachedEntry(e admin.LogEntry) {
	wrapW := max(p.vp.Width(), 1)
	if p.wrapWidth != wrapW {
		p.rewrapEntries(wrapW)
	}
	formatted := p.formatEntry(e)
	wrapped := wrapEntryLines(formatted, wrapW)
	evicted, hadEvicted := p.entries.push(cachedLogEntry{
		formatted: formatted,
		wrapped:   wrapped,
	})
	if hadEvicted {
		p.totalWrappedLines -= len(evicted.wrapped)
	}
	p.totalWrappedLines += len(wrapped)
}

func (p *LogsPanel) rewrapEntries(wrapW int) {
	p.wrapWidth = wrapW
	total := 0
	for i := range p.entries.len() {
		item := p.entries.at(i)
		item.wrapped = wrapEntryLines(item.formatted, wrapW)
		total += len(item.wrapped)
	}
	p.totalWrappedLines = total
}

func (p *LogsPanel) syncViewportContent() {
	wrapW := max(p.vp.Width(), 1)
	if p.wrapWidth != wrapW {
		p.rewrapEntries(wrapW)
	}
	if p.entries.len() == 0 {
		var text string
		if p.streamErr != "" {
			text = p.theme.BadgeErr.Render("Failed to load logs: " + ui.SanitizeLogText(p.streamErr))
		} else if p.loading {
			text = p.theme.MutedText.Render("Loading log buffer...")
		} else {
			text = p.theme.MutedText.Render("No log entries match current filter.")
		}
		p.vp.SetContentLines(wrapEntryLines(text, wrapW))
		return
	}

	var errLines []string
	if p.streamErr != "" {
		errLines = wrapEntryLines(p.theme.BadgeWarn.Render("Stream notice: "+ui.SanitizeLogText(p.streamErr)), wrapW)
	}

	lines := make([]string, 0, len(errLines)+p.totalWrappedLines)
	lines = append(lines, errLines...)
	for i := range p.entries.len() {
		lines = append(lines, p.entries.at(i).wrapped...)
	}
	p.vp.SetContentLines(lines)
	if p.follow {
		p.vp.GotoBottom()
	}
}

func (p *LogsPanel) formatEntry(e admin.LogEntry) string {
	ts := e.Time.Local().Format("15:04:05.000")
	lvl := strings.ToUpper(e.Level)
	var lvlRendered string
	switch lvl {
	case "ERROR":
		lvlRendered = p.theme.BadgeErr.Render("ERROR")
	case "WARN":
		lvlRendered = p.theme.BadgeWarn.Render("WARN ")
	case "DEBUG":
		lvlRendered = p.theme.MutedText.Render("DEBUG")
	default:
		lvlRendered = p.theme.BadgeInfo.Render(ui.PadRightWidth(ui.SanitizeLogText(lvl), 5))
	}

	var attrStr strings.Builder
	if len(e.Attrs) > 0 {
		keys := make([]string, 0, len(e.Attrs))
		for k := range e.Attrs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fmt.Fprintf(&attrStr, " %s=%s", ui.SanitizeLogText(k), ui.SanitizeLogText(fmt.Sprint(e.Attrs[k])))
		}
	}
	if e.Source != "" {
		fmt.Fprintf(&attrStr, " src=%s", ui.SanitizeLogText(e.Source))
	}
	return fmt.Sprintf("%s [%s] %s%s",
		p.theme.MutedText.Render(ts),
		lvlRendered,
		p.theme.Value.Render(ui.SanitizeLogText(e.Message)),
		p.theme.MutedText.Render(attrStr.String()),
	)
}
