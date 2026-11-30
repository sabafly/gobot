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

package bbs

import (
	"context"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/sabafly/gobot/internal/admin"
	"github.com/sabafly/gobot/internal/adminclient"
	"github.com/sabafly/gobot/tui/ui"
)

type threadsViewLevel int

const (
	threadsLevelList threadsViewLevel = iota
	threadsLevelPosts
)

type globalThreadsLoadedMsg struct {
	Gen  uint64
	Resp admin.BBSThreadsResponse
	Err  error
}

type globalThreadDetailLoadedMsg struct {
	ThreadID string
	Resp     admin.BBSThreadDetailResponse
	Err      error
}

type postInspectedMsg struct {
	FromThreadsTab bool
	PostID         string
	Resp           admin.BBSPostInspectResponse
	Err            error
}

// threadsTabState manages the board-wide Threads subtab, enabling arbitrary post inspection, abone, and archive.
type threadsTabState struct {
	level        threadsViewLevel
	items        []admin.BBSThreadDTO
	selectedIdx  int
	statusIdx    int
	searchInput  textinput.Model
	searching    bool
	appliedQuery string

	detail     *admin.BBSThreadDetailResponse
	postIdx    int
	inspect    *admin.BBSPostInspectResponse
	inspecting bool

	detailVP viewport.Model
	listGen  uint64
	loaded   bool
	loading  bool
	errMsg   string
}

func newThreadsTabState() threadsTabState {
	vp := viewport.New(viewport.WithWidth(40), viewport.WithHeight(16))
	vp.SoftWrap = false
	return threadsTabState{
		searchInput: ui.NewRealCursorInput("search threads across all boards", 32),
		detailVP:    vp,
	}
}

func (s *threadsTabState) currentStatus() string {
	return threadStatusCycle[s.statusIdx]
}

func (s *threadsTabState) selectedThread() (admin.BBSThreadDTO, bool) {
	if s.selectedIdx < 0 || s.selectedIdx >= len(s.items) {
		return admin.BBSThreadDTO{}, false
	}
	return s.items[s.selectedIdx], true
}

func (s *threadsTabState) selectedPost() (admin.BBSPostDTO, bool) {
	if s.detail == nil || s.postIdx < 0 || s.postIdx >= len(s.detail.Posts) {
		return admin.BBSPostDTO{}, false
	}
	return s.detail.Posts[s.postIdx], true
}

func (s *threadsTabState) rebuildDetail(theme ui.Theme) {
	s.rebuildDetailWithScroll(theme, true)
}

func (s *threadsTabState) rebuildDetailKeepScroll(theme ui.Theme) {
	s.rebuildDetailWithScroll(theme, false)
}

func (s *threadsTabState) rebuildDetailWithScroll(theme ui.Theme, resetScroll bool) {
	wrapW := max(s.detailVP.Width(), 1)
	if s.errMsg != "" && len(s.items) == 0 {
		s.detailVP.SetContent(ui.WrapViewportText(theme.BadgeErr.Render("Error: "+s.errMsg), wrapW))
		return
	}

	switch s.level {
	case threadsLevelList:
		th, ok := s.selectedThread()
		if !ok {
			msg := "No threads match filter."
			if s.loading {
				msg = "Loading threads..."
			}
			s.detailVP.SetContent(ui.WrapViewportText(theme.MutedText.Render(msg), wrapW))
			return
		}
		lines := []string{
			kvLine(theme, "Thread ID", th.ID),
			kvLine(theme, "Board ID", th.BoardID),
			kvLine(theme, "Title", th.Title),
			kvLine(theme, "Status", th.Status),
			kvLine(theme, "Posts", fmt.Sprintf("%d", th.ResCount)),
			kvLine(theme, "Bumped", th.BumpedAt.Local().Format("2006-01-02 15:04:05")),
			kvLine(theme, "Created", th.CreatedAt.Local().Format("2006-01-02 15:04:05")),
			"",
			theme.MutedText.Render("Press [Enter] to view posts and inspect authors ([i]), [x] to archive."),
		}
		s.detailVP.SetContent(ui.WrapViewportText(strings.Join(lines, "\n"), wrapW))
		if resetScroll {
			s.detailVP.GotoTop()
		}

	case threadsLevelPosts:
		post, ok := s.selectedPost()
		if !ok {
			msg := "No posts in thread."
			if s.loading {
				msg = "Loading thread posts..."
			}
			s.detailVP.SetContent(ui.WrapViewportText(theme.MutedText.Render(msg), wrapW))
			return
		}
		lines := []string{
			kvLine(theme, "Post ID", post.ID),
			kvLine(theme, "Res #", fmt.Sprintf("%d", post.ResNumber)),
			kvLine(theme, "Name", strings.TrimSpace(strings.Join([]string{post.Name, post.Trip, post.Cap}, " "))),
			kvLine(theme, "AnonID", post.AnonID),
			kvLine(theme, "SLIP", post.SlipText),
			kvLine(theme, "Poster Hash", post.PosterHash),
			kvLine(theme, "Aboned", fmt.Sprintf("%v (%s)", post.Abone, post.AboneReason)),
			kvLine(theme, "Created", post.CreatedAt.Local().Format("2006-01-02 15:04:05")),
			"",
			theme.CardTitle.Render("Body"),
			post.Body,
		}
		if s.inspecting {
			lines = append(lines, "", theme.BadgeInfo.Render("Inspecting post attribution..."))
		} else if s.inspect != nil && s.inspect.Post.ID == post.ID {
			ins := s.inspect
			lines = append(lines, "", theme.CardTitle.Render("Operator Inspection (Audited)"))
			if ins.AuthorUserID != "" {
				lines = append(lines, kvLine(theme, "Author", ui.FormatIDWithName(ins.AuthorUserName, ins.AuthorUserID)))
			}
			if ins.PosterHash != "" {
				lines = append(lines, kvLine(theme, "Poster Hash", ins.PosterHash))
			}
			if ins.PostGuildID != "" {
				lines = append(lines, kvLine(theme, "Origin Guild", ui.FormatIDWithName(ins.PostGuildName, ins.PostGuildID)))
			}
		} else {
			lines = append(lines, "", theme.MutedText.Render("Press [i] to inspect author attribution (PermBBSModerate, audited)."))
		}
		s.detailVP.SetContent(ui.WrapViewportText(strings.Join(lines, "\n"), wrapW))
		if resetScroll {
			s.detailVP.GotoTop()
		}
	}
}

func (p *Panel) fetchGlobalThreadsCmd(client *adminclient.Client) tea.Cmd {
	p.threads.listGen++
	gen := p.threads.listGen
	status := p.threads.currentStatus()
	query := p.threads.appliedQuery
	return func() tea.Msg {
		if client == nil {
			return globalThreadsLoadedMsg{Gen: gen, Err: fmt.Errorf("admin client not initialized")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := client.ListBBSThreads(ctx, admin.BBSThreadFilter{
			Status: status,
			Query:  query,
			Limit:  100,
		})
		return globalThreadsLoadedMsg{Gen: gen, Resp: resp, Err: err}
	}
}

func (p *Panel) fetchGlobalThreadDetailCmd(client *adminclient.Client, threadID string) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return globalThreadDetailLoadedMsg{ThreadID: threadID, Err: fmt.Errorf("admin client not initialized")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := client.GetBBSThreadDetail(ctx, threadID, 0, 200)
		return globalThreadDetailLoadedMsg{ThreadID: threadID, Resp: resp, Err: err}
	}
}

func (p *Panel) inspectPostCmd(client *adminclient.Client, postID string, fromThreadsTab bool) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return postInspectedMsg{FromThreadsTab: fromThreadsTab, PostID: postID, Err: fmt.Errorf("admin client not initialized")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := client.InspectBBSPost(ctx, postID)
		return postInspectedMsg{FromThreadsTab: fromThreadsTab, PostID: postID, Resp: resp, Err: err}
	}
}

func (p *Panel) handleThreadsKey(m tea.KeyPressMsg, ctx ui.PanelContext) (tea.Cmd, bool) {
	st := &p.threads
	if st.searching {
		switch m.String() {
		case "esc":
			st.searching = false
			st.searchInput.Blur()
			return nil, true
		case "enter":
			st.searching = false
			st.searchInput.Blur()
			st.appliedQuery = strings.TrimSpace(st.searchInput.Value())
			st.loading = true
			return p.fetchGlobalThreadsCmd(ctx.Client), true
		}
		var cmd tea.Cmd
		st.searchInput, cmd = st.searchInput.Update(m)
		return cmd, true
	}

	switch m.String() {
	case "/":
		if st.level == threadsLevelList {
			st.searching = true
			return st.searchInput.Focus(), true
		}
	case "c":
		if st.level == threadsLevelList && (st.appliedQuery != "" || st.searchInput.Value() != "") {
			st.appliedQuery = ""
			st.searchInput.SetValue("")
			st.loading = true
			return p.fetchGlobalThreadsCmd(ctx.Client), true
		}
	case "f":
		if st.level == threadsLevelList {
			st.statusIdx = (st.statusIdx + 1) % len(threadStatusCycle)
			st.loading = true
			return p.fetchGlobalThreadsCmd(ctx.Client), true
		}
	case "r":
		st.loading = true
		if st.level == threadsLevelPosts && st.detail != nil {
			return p.fetchGlobalThreadDetailCmd(ctx.Client, st.detail.Thread.ID), true
		}
		return p.fetchGlobalThreadsCmd(ctx.Client), true
	case "j", "down":
		if st.level == threadsLevelList && st.selectedIdx < len(st.items)-1 {
			st.selectedIdx++
			st.rebuildDetail(p.theme)
			return nil, true
		}
		if st.level == threadsLevelPosts && st.detail != nil && st.postIdx < len(st.detail.Posts)-1 {
			st.postIdx++
			st.inspect = nil
			st.rebuildDetail(p.theme)
			return nil, true
		}
	case "k", "up":
		if st.level == threadsLevelList && st.selectedIdx > 0 {
			st.selectedIdx--
			st.rebuildDetail(p.theme)
			return nil, true
		}
		if st.level == threadsLevelPosts && st.postIdx > 0 {
			st.postIdx--
			st.inspect = nil
			st.rebuildDetail(p.theme)
			return nil, true
		}
	case "J", "pgdown":
		st.detailVP.PageDown()
		return nil, true
	case "K", "pgup":
		st.detailVP.PageUp()
		return nil, true
	case "enter":
		if st.level == threadsLevelList {
			if th, ok := st.selectedThread(); ok {
				st.level = threadsLevelPosts
				st.postIdx = 0
				st.detail = nil
				st.inspect = nil
				st.loading = true
				st.rebuildDetail(p.theme)
				return p.fetchGlobalThreadDetailCmd(ctx.Client, th.ID), true
			}
		}
	case "esc", "backspace":
		if st.level == threadsLevelPosts {
			st.level = threadsLevelList
			st.inspect = nil
			st.rebuildDetail(p.theme)
			return nil, true
		}
	case "i":
		if st.level == threadsLevelPosts {
			post, ok := st.selectedPost()
			if !ok {
				return nil, true
			}
			if !ctx.HasPerm(admin.PermBBSModerate) {
				return ui.ShowToastCmd(ui.ToastWarn, "Permission bbs.moderate required"), true
			}
			st.inspecting = true
			st.rebuildDetail(p.theme)
			return p.inspectPostCmd(ctx.Client, post.ID, true), true
		}
	case "a":
		if st.level == threadsLevelPosts {
			post, ok := st.selectedPost()
			if !ok {
				return nil, true
			}
			if !ctx.HasPerm(admin.PermBBSModerate) {
				return ui.ShowToastCmd(ui.ToastWarn, "Permission bbs.moderate required"), true
			}
			return p.openForm(
				"post.abone",
				fmt.Sprintf("Abone Post #%d", post.ResNumber),
				fmt.Sprintf("Post ID: %s", post.ID),
				[]ui.FormField{
					{Key: "reason", Label: "Abone Reason", Kind: ui.FieldText, Value: "moderator action", Placeholder: "reason"},
				},
				post,
			), true
		}
	case "x":
		var target admin.BBSThreadDTO
		var hasTarget bool
		if st.level == threadsLevelList {
			target, hasTarget = st.selectedThread()
		} else if st.detail != nil {
			target, hasTarget = st.detail.Thread, true
		}
		if hasTarget && target.ID != "" {
			if !ctx.HasPerm(admin.PermBBSModerate) {
				return ui.ShowToastCmd(ui.ToastWarn, "Permission bbs.moderate required"), true
			}
			p.confirmModal.Open(
				"thread.archive",
				"Archive Thread",
				fmt.Sprintf("Thread: %s (%s)\nThis marks the thread as archived (dat-ochi).", target.Title, target.ID),
				"Archive",
				true,
				target,
			)
			return nil, true
		}
	}
	return nil, false
}

func (p *Panel) renderThreadsTab(width, bodyH int) string {
	st := &p.threads
	split := width >= 84
	listW := width - 2
	detailW := width - 2
	listInnerH := max(bodyH-4, 4)
	detailInnerH := max(bodyH-4, 4)
	if split {
		listW = max(width*46/100, 32)
		detailW = max(width-listW-1, 30)
	} else {
		listInnerH = max((bodyH/2)-3, 3)
		detailInnerH = max(bodyH-listInnerH-6, 4)
	}
	vpW := max(detailW-4, 20)
	vpH := max(detailInnerH-1, 1)
	if st.detailVP.Width() != vpW || st.detailVP.Height() != vpH {
		st.detailVP.SetWidth(vpW)
		st.detailVP.SetHeight(vpH)
		st.rebuildDetailKeepScroll(p.theme)
	}

	var topBar string
	if st.level == threadsLevelList {
		statusLabel := st.currentStatus()
		if statusLabel == "" {
			statusLabel = "all"
		}
		filterInfo := p.theme.MutedText.Render(fmt.Sprintf("Status: %s [f] | %d threads", statusLabel, len(st.items)))
		if st.searching {
			topBar = p.theme.InputPrompt.Render(threadSearchPrompt) + st.searchInput.View() + "  " + p.theme.MutedText.Render("(Enter apply, Esc cancel)")
		} else {
			topBar = filterInfo
			if st.appliedQuery != "" {
				topBar += "  " + p.theme.BadgeInfo.Render("q="+st.appliedQuery) + " " + p.theme.MutedText.Render("[c] clear")
			}
		}
	} else {
		title := "(loading)"
		if st.detail != nil {
			title = fmt.Sprintf("%s (%d posts)", st.detail.Thread.Title, len(st.detail.Posts))
		}
		topBar = p.theme.CardTitle.Render("Posts: "+ui.TruncateWidth(title, max(width-24, 10))) + "  " + p.theme.MutedText.Render("[Esc] back")
	}

	listInnerW := max(listW-4, 20)
	var rows []string
	if st.level == threadsLevelList {
		if len(st.items) == 0 {
			msg := "No threads found."
			if st.loading {
				msg = "Loading threads..."
			}
			rows = append(rows, p.theme.MutedText.Render(ui.TruncateWidth(msg, listInnerW)))
		} else {
			start := 0
			if st.selectedIdx >= listInnerH {
				start = st.selectedIdx - listInnerH + 1
			}
			end := min(start+listInnerH, len(st.items))
			for i := start; i < end; i++ {
				th := st.items[i]
				line := ui.TruncateWidth(fmt.Sprintf("[%s] %s (%d)", th.Status, th.Title, th.ResCount), listInnerW)
				if i == st.selectedIdx {
					rows = append(rows, p.theme.TableSelected.Width(listInnerW).Render(line))
				} else {
					rows = append(rows, p.theme.TableRow.Width(listInnerW).Render(line))
				}
			}
		}
	} else {
		if st.detail == nil || len(st.detail.Posts) == 0 {
			msg := "No posts."
			if st.loading {
				msg = "Loading posts..."
			}
			rows = append(rows, p.theme.MutedText.Render(ui.TruncateWidth(msg, listInnerW)))
		} else {
			posts := st.detail.Posts
			start := 0
			if st.postIdx >= listInnerH {
				start = st.postIdx - listInnerH + 1
			}
			end := min(start+listInnerH, len(posts))
			for i := start; i < end; i++ {
				post := posts[i]
				bodyPreview := strings.ReplaceAll(post.Body, "\n", " ")
				aboneMark := ""
				if post.Abone {
					aboneMark = "[ABONE] "
				}
				line := ui.TruncateWidth(fmt.Sprintf("#%d %s%s: %s", post.ResNumber, aboneMark, post.Name, bodyPreview), listInnerW)
				if i == st.postIdx {
					rows = append(rows, p.theme.TableSelected.Width(listInnerW).Render(line))
				} else {
					rows = append(rows, p.theme.TableRow.Width(listInnerW).Render(line))
				}
			}
		}
	}

	listBox := p.theme.Card.Width(listW).Height(listInnerH + 2).Render(strings.Join(rows, "\n"))
	detailBox := p.theme.Card.Width(detailW).Height(detailInnerH + 2).Render(st.detailVP.View())

	var panes string
	if split {
		panes = lipgloss.JoinHorizontal(lipgloss.Top, listBox, " ", detailBox)
	} else {
		panes = lipgloss.JoinVertical(lipgloss.Left, listBox, detailBox)
	}
	return lipgloss.JoinVertical(lipgloss.Left, ui.TruncateWidth(topBar, width), panes)
}

func (p *Panel) updateThreads(msg tea.Msg, ctx ui.PanelContext) tea.Cmd {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		if cmd, handled := p.handleThreadsKey(k, ctx); handled {
			return cmd
		}
	}
	var cmd tea.Cmd
	p.threads.detailVP, cmd = p.threads.detailVP.Update(msg)
	return cmd
}
