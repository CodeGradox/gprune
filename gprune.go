package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// ── Git helpers ───────────────────────────────────────────────────────────────

type Item struct {
	Branch     string
	Remote     string
	Worktree   string
	InWorktree bool
	Gone       bool
	Selected   bool
}

func gitCheck() error {
	if err := exec.Command("git", "rev-parse", "--show-toplevel").Run(); err != nil {
		return fmt.Errorf("not inside a git repository")
	}
	if out, err := exec.Command("git", "rev-parse", "--verify", "HEAD").CombinedOutput(); err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		if strings.Contains(detail, "Needed a single revision") ||
			strings.Contains(detail, "malformed object name") ||
			strings.Contains(detail, "unknown revision") {
			return fmt.Errorf("this repository has no commits yet; create an initial commit before running gprune")
		}
		return fmt.Errorf("could not inspect repository HEAD: %s", detail)
	}
	return nil
}

func gitOutput(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return out, nil
	}
	detail := strings.TrimSpace(string(out))
	if detail == "" {
		detail = err.Error()
	}
	return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), detail)
}

func worktreeBranches() map[string]string {
	result := map[string]string{}
	raw, err := gitOutput("worktree", "list", "--porcelain")
	if err != nil {
		return result
	}
	var path string
	first := true
	scanner := bufio.NewScanner(strings.NewReader(string(raw)))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "worktree ") {
			path = strings.TrimPrefix(line, "worktree ")
			if first {
				first = false
				path = "" // skip main worktree
			}
		} else if strings.HasPrefix(line, "branch ") {
			branch := strings.TrimPrefix(line, "branch ")
			branch = strings.TrimPrefix(branch, "refs/heads/")
			if path != "" {
				result[branch] = path
			}
		}
	}
	return result
}

func remoteForBranch(branch string) string {
	raw, err := exec.Command("git", "config", "--get", "branch."+branch+".remote").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func parseMergedBranchLine(line, head string, worktrees map[string]string) (Item, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return Item{}, false
	}

	marker := line[0]
	if marker == '*' {
		return Item{}, false
	}
	if marker == '+' {
		line = strings.TrimSpace(line[1:])
	}

	branch := line
	if branch == "" || branch == head {
		return Item{}, false
	}

	worktree := worktrees[branch]
	return Item{
		Branch:     branch,
		Remote:     remoteForBranch(branch),
		Worktree:   worktree,
		InWorktree: marker == '+' || worktree != "",
	}, true
}

// parseGoneRefs reads `git for-each-ref` output and returns the set of
// branches whose upstream tracking branch no longer exists ("gone").
func parseGoneRefs(raw string) map[string]bool {
	result := map[string]bool{}
	scanner := bufio.NewScanner(strings.NewReader(raw))
	for scanner.Scan() {
		parts := strings.SplitN(scanner.Text(), "\t", 2)
		if len(parts) == 2 && strings.TrimSpace(parts[1]) == "[gone]" {
			result[parts[0]] = true
		}
	}
	return result
}

func goneBranches() map[string]bool {
	raw, err := gitOutput("for-each-ref", "--format=%(refname:short)%09%(upstream:track)", "refs/heads")
	if err != nil {
		return map[string]bool{}
	}
	return parseGoneRefs(string(raw))
}

func loadBranches() ([]Item, error) {
	headRaw, _ := gitOutput("symbolic-ref", "--short", "HEAD")
	head := strings.TrimSpace(string(headRaw))

	raw, err := gitOutput("branch", "--merged")
	if err != nil {
		return nil, err
	}

	worktrees := worktreeBranches()
	gone := goneBranches()

	var items []Item
	seen := map[string]bool{}
	scanner := bufio.NewScanner(strings.NewReader(string(raw)))
	for scanner.Scan() {
		if item, ok := parseMergedBranchLine(scanner.Text(), head, worktrees); ok {
			if gone[item.Branch] {
				item.Gone = true
				item.Remote = "" // remote branch already deleted; nothing to push
			}
			items = append(items, item)
			seen[item.Branch] = true
		}
	}

	// Add upstream-gone branches that --merged does not report (e.g.
	// squash-merged branches whose tip is not reachable from HEAD).
	var goneOnly []string
	for branch := range gone {
		if seen[branch] || branch == head {
			continue
		}
		goneOnly = append(goneOnly, branch)
	}
	sort.Strings(goneOnly)
	for _, branch := range goneOnly {
		worktree := worktrees[branch]
		items = append(items, Item{
			Branch:     branch,
			Worktree:   worktree,
			InWorktree: worktree != "",
			Gone:       true,
		})
	}
	return items, nil
}

// ── Deletion ──────────────────────────────────────────────────────────────────

type delResultMsg struct {
	index int
	err   error
}

type tickMsg struct{}

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func tick() tea.Cmd {
	return tea.Tick(time.Millisecond*80, func(time.Time) tea.Msg {
		return tickMsg{}
	})
}

func deleteItem(item Item, index int) tea.Cmd {
	return func() tea.Msg {
		if item.Worktree != "" {
			if _, err := gitOutput("worktree", "remove", "--force", item.Worktree); err != nil {
				return delResultMsg{index, fmt.Errorf("worktree remove: %w", err)}
			}
			_ = exec.Command("git", "worktree", "prune").Run()
		}
		if _, err := gitOutput("branch", "-d", item.Branch); err != nil {
			if _, err2 := gitOutput("branch", "-D", item.Branch); err2 != nil {
				return delResultMsg{index, fmt.Errorf("branch delete: %w", err2)}
			}
		}
		if item.Remote != "" {
			if _, err := gitOutput("push", item.Remote, "--delete", item.Branch); err != nil {
				return delResultMsg{index, fmt.Errorf("remote delete: %w", err)}
			}
		}
		return delResultMsg{index, nil}
	}
}

// ── Fetch ───────────────────────────────────────────────────────────────────--

type fetchDoneMsg struct {
	items []Item
	err   error
}

func fetchPrune() tea.Cmd {
	return func() tea.Msg {
		if _, err := gitOutput("fetch", "--prune"); err != nil {
			return fetchDoneMsg{err: err}
		}
		items, err := loadBranches()
		return fetchDoneMsg{items: items, err: err}
	}
}

// ── Styles ────────────────────────────────────────────────────────────────────

var (
	styleBold      = lipgloss.NewStyle().Bold(true)
	styleDim       = lipgloss.NewStyle().Faint(true)
	styleSelected  = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))   // green
	styleHighlight = lipgloss.NewStyle().Background(lipgloss.Color("238")) // dark grey bg
	styleCyan      = lipgloss.NewStyle().Foreground(lipgloss.Color("6")).Bold(true)
	styleYellow    = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	styleRed       = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	styleGreen     = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
)

// ── Model ─────────────────────────────────────────────────────────────────────

type screen int

const (
	screenList screen = iota
	screenConfirm
	screenDelete
	screenDone
	screenHelp
)

type delState int

const (
	statePending delState = iota
	stateDone
	stateError
)

type model struct {
	screen screen
	items  []Item
	cursor int
	width  int
	height int
	prev   screen

	fetching bool
	status   string

	spinnerFrame int

	// deletion
	delItems  []Item
	delStates []delState
	delErrs   []string
	delNext   int // index of next item to kick off
}

func initialModel(items []Item) model {
	return model{items: items}
}

func (m model) selected() []Item {
	var out []Item
	for _, it := range m.items {
		if it.Selected {
			out = append(out, it)
		}
	}
	return out
}

func (m *model) toggleAll() {
	allSel := true
	for _, it := range m.items {
		if !it.Selected {
			allSel = false
			break
		}
	}
	for i := range m.items {
		m.items[i].Selected = !allSel
	}
}

// ── Init ──────────────────────────────────────────────────────────────────────

func (m model) Init() tea.Cmd {
	return nil
}

// ── Update ────────────────────────────────────────────────────────────────────

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height

	case tea.KeyMsg:
		if msg.String() == "?" && m.screen != screenDelete && m.screen != screenDone && m.screen != screenHelp {
			m.prev = m.screen
			m.screen = screenHelp
			return m, nil
		}

		switch m.screen {
		case screenList:
			return m.updateList(msg)
		case screenConfirm:
			return m.updateConfirm(msg)
		case screenHelp:
			return m.updateHelp(msg)
		case screenDone:
			return m.backToList()
		}

	case tickMsg:
		if m.screen == screenDelete {
			m.spinnerFrame++
			return m, tick()
		}

	case fetchDoneMsg:
		m.fetching = false
		if msg.err != nil {
			m.status = "fetch failed: " + msg.err.Error()
			return m, nil
		}
		selected := map[string]bool{}
		for _, it := range m.items {
			if it.Selected {
				selected[it.Branch] = true
			}
		}
		for i := range msg.items {
			if selected[msg.items[i].Branch] {
				msg.items[i].Selected = true
			}
		}
		m.items = msg.items
		if m.cursor >= len(m.items) {
			m.cursor = len(m.items) - 1
		}
		if m.cursor < 0 {
			m.cursor = 0
		}
		m.status = ""
		return m, nil

	case delResultMsg:
		if msg.err != nil {
			m.delStates[msg.index] = stateError
			m.delErrs[msg.index] = msg.err.Error()
		} else {
			m.delStates[msg.index] = stateDone
		}
		// kick off next deletion
		if m.delNext < len(m.delItems) {
			idx := m.delNext
			m.delNext++
			return m, deleteItem(m.delItems[idx], idx)
		}
		// check if all done
		allDone := true
		for _, s := range m.delStates {
			if s == statePending {
				allDone = false
				break
			}
		}
		if allDone {
			m.screen = screenDone
		}
	}

	return m, nil
}

func (m model) updateHelp(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "?", "esc", "enter", "q":
		if m.prev == screenConfirm {
			m.screen = screenConfirm
		} else {
			m.screen = screenList
		}
	}
	return m, nil
}

func (m model) updateList(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "j", "down":
		if m.cursor < len(m.items)-1 {
			m.cursor++
		}
	case "k", "up":
		if m.cursor > 0 {
			m.cursor--
		}
	case " ":
		m.items[m.cursor].Selected = !m.items[m.cursor].Selected
		if m.cursor < len(m.items)-1 {
			m.cursor++
		}
	case "a", "A":
		m.toggleAll()
	case "f":
		if !m.fetching {
			m.fetching = true
			m.status = ""
			return m, fetchPrune()
		}
	case "enter":
		if len(m.selected()) > 0 {
			m.screen = screenConfirm
		}
	}
	return m, nil
}

func (m model) updateConfirm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "y", "Y":
		m.delItems = m.selected()
		m.delStates = make([]delState, len(m.delItems))
		m.delErrs = make([]string, len(m.delItems))
		m.screen = screenDelete
		// kick off first deletion plus the spinner ticker
		m.delNext = 1
		return m, tea.Batch(deleteItem(m.delItems[0], 0), tick())
	case "n", "N", "esc", "q", "ctrl+c":
		m.screen = screenList
	}
	return m, nil
}

func (m model) backToList() (tea.Model, tea.Cmd) {
	if items, err := loadBranches(); err != nil {
		m.status = "reload failed: " + err.Error()
	} else {
		m.items = items
		m.status = ""
	}
	m.screen = screenList
	m.cursor = 0
	m.spinnerFrame = 0
	m.delItems = nil
	m.delStates = nil
	m.delErrs = nil
	m.delNext = 0
	return m, nil
}

// ── View ──────────────────────────────────────────────────────────────────────

func (m model) View() string {
	switch m.screen {
	case screenList:
		return m.viewList()
	case screenConfirm:
		return m.viewConfirm()
	case screenDelete:
		return m.viewDelete()
	case screenDone:
		return m.viewDone()
	case screenHelp:
		return m.viewHelp()
	}
	return ""
}

func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	if n == 1 {
		return "…"
	}
	return string(runes[:n-1]) + "…"
}

func (m model) listBranchWidth(tags string) int {
	width := m.width
	if width == 0 {
		width = 100
	}

	// left padding + checkbox + tags, with a small guard so highlight padding
	// and terminal edge wrapping do not hide the final tag.
	branchWidth := width - 2 - lipgloss.Width("[ ] ") - lipgloss.Width(tags) - 2
	if branchWidth < 20 {
		return 20
	}
	return branchWidth
}

func (m model) viewList() string {
	var b strings.Builder

	b.WriteString(styleCyan.Render("  gprune") + styleDim.Render("  merged & upstream-gone branches\n"))
	b.WriteString(styleDim.Render("  j/k ↑↓ · space select · a select all · f fetch --prune · enter confirm · ? help · q quit\n"))
	b.WriteString("\n")

	if len(m.items) == 0 {
		b.WriteString(styleGreen.Render("  No branches left to prune.") + "\n")
		if m.fetching {
			b.WriteString("\n  " + styleCyan.Render("fetching…"))
		} else if m.status != "" {
			b.WriteString("\n  " + styleRed.Render(m.status))
		}
		b.WriteString("\n" + styleDim.Render("  f fetch --prune · q quit"))
		return b.String()
	}

	const headerLines = 3
	maxVisible := m.height - headerLines - 2
	if maxVisible < 1 {
		maxVisible = 1
	}

	start := 0
	if m.cursor >= start+maxVisible {
		start = m.cursor - maxVisible + 1
	}

	for i, it := range m.items {
		if i < start || i >= start+maxVisible {
			continue
		}

		check := styleDim.Render("[ ] ")
		if it.Selected {
			check = styleSelected.Render("[✓] ")
		}

		tags := ""
		if it.InWorktree {
			tags += " " + styleYellow.Render("[worktree]")
		}
		if it.Gone {
			tags += " " + styleRed.Render("(upstream gone)")
		}
		if it.Remote != "" {
			tags += " " + styleDim.Render("→ "+it.Remote)
		}

		branch := styleBold.Render(truncate(it.Branch, m.listBranchWidth(tags)))
		line := "  " + check + branch + tags

		if i == m.cursor {
			line = styleHighlight.Render(line)
		}

		b.WriteString(line + "\n")
	}

	if len(m.items) > maxVisible {
		b.WriteString(styleDim.Render(fmt.Sprintf("  ↑↓ scroll (%d total)\n", len(m.items))))
	}

	b.WriteString("\n")
	b.WriteString(styleDim.Render(fmt.Sprintf("  %d/%d selected", len(m.selected()), len(m.items))))
	if m.fetching {
		b.WriteString("   " + styleCyan.Render("fetching…"))
	} else if m.status != "" {
		b.WriteString("   " + styleRed.Render(m.status))
	}

	return b.String()
}

func (m model) viewHelp() string {
	var b strings.Builder

	b.WriteString(styleCyan.Render("  gprune help") + "\n\n")
	b.WriteString(styleBold.Render("  Keys") + "\n")
	b.WriteString(styleDim.Render("  j/k, arrows") + "  move cursor\n")
	b.WriteString(styleDim.Render("  space") + "        select or unselect branch\n")
	b.WriteString(styleDim.Render("  a") + "            select or unselect all\n")
	b.WriteString(styleDim.Render("  f") + "            git fetch --prune, then reload the list\n")
	b.WriteString(styleDim.Render("  enter") + "        confirm selected branches\n")
	b.WriteString(styleDim.Render("  q") + "            quit\n\n")

	b.WriteString(styleBold.Render("  Marks") + "\n")
	b.WriteString(styleDim.Render("  [ ]") + "          not selected\n")
	b.WriteString(styleGreen.Render("  [✓]") + "          selected for deletion\n")
	b.WriteString(styleYellow.Render("  [worktree]") + "   branch is checked out in another worktree\n")
	b.WriteString(styleRed.Render("  (upstream gone)") + " remote tracking branch was deleted (e.g. PR merged)\n")
	b.WriteString(styleDim.Render("  → origin") + "     branch tracks a remote; deletion also removes the remote branch\n\n")

	b.WriteString(styleBold.Render("  Notes") + "\n")
	b.WriteString("  Git prints " + styleYellow.Render("+") + " next to branches checked out in another worktree.\n")
	b.WriteString("  gprune shows that as " + styleYellow.Render("[worktree]") + " and removes the worktree before deleting the branch.\n\n")

	b.WriteString(styleDim.Render("  press ? / esc / enter to go back"))

	return b.String()
}

func (m model) viewConfirm() string {
	var b strings.Builder
	sel := m.selected()

	b.WriteString(styleYellow.Bold(true).Render("  Confirm deletion") + "\n\n")

	for _, it := range sel {
		extra := ""
		if it.InWorktree {
			label := "worktree"
			if it.Worktree != "" {
				label += ": " + truncate(it.Worktree, 35)
			}
			extra += "  " + styleYellow.Render("["+label+"]")
		}
		if it.Remote != "" {
			extra += "  " + styleDim.Render("(+ remote: "+it.Remote+")")
		}
		b.WriteString(fmt.Sprintf("  %s  %s%s\n",
			styleRed.Render("✗"),
			styleBold.Render(truncate(it.Branch, 40)),
			extra))
	}

	b.WriteString(fmt.Sprintf("\n  Delete %d branch(es)?  %s = yes   %s = go back\n",
		len(sel),
		styleGreen.Bold(true).Render("y"),
		styleDim.Render("n / esc")))

	return b.String()
}

func (m model) viewDelete() string {
	var b strings.Builder
	b.WriteString(styleCyan.Render("  Deleting…") + "\n\n")

	for i, it := range m.delItems {
		switch m.delStates[i] {
		case statePending:
			frame := spinnerFrames[m.spinnerFrame%len(spinnerFrames)]
			b.WriteString(fmt.Sprintf("  %s  %s\n",
				styleCyan.Render(frame),
				styleDim.Render(it.Branch)))
		case stateDone:
			b.WriteString(fmt.Sprintf("  %s  %s\n",
				styleGreen.Render("✓"),
				it.Branch))
		case stateError:
			b.WriteString(fmt.Sprintf("  %s  %-40s  %s\n",
				styleRed.Render("✗"),
				it.Branch,
				styleRed.Faint(true).Render(truncate(m.delErrs[i], 50))))
		}
	}

	return b.String()
}

func (m model) viewDone() string {
	var b strings.Builder

	errCount := 0
	for _, e := range m.delErrs {
		if e != "" {
			errCount++
		}
	}

	if errCount == 0 {
		b.WriteString(styleGreen.Bold(true).Render("  All done!") + "\n\n")
	} else {
		b.WriteString(styleYellow.Bold(true).Render(fmt.Sprintf("  Done with %d error(s)", errCount)) + "\n\n")
	}

	for i, it := range m.delItems {
		if m.delErrs[i] != "" {
			b.WriteString(fmt.Sprintf("  %s  %-40s  %s\n",
				styleRed.Render("✗"),
				it.Branch,
				styleRed.Faint(true).Render(truncate(m.delErrs[i], 50))))
		} else {
			b.WriteString(fmt.Sprintf("  %s  %s\n",
				styleGreen.Render("✓"),
				it.Branch))
		}
	}

	b.WriteString("\n" + styleDim.Render("  press any key to return to the list"))
	return b.String()
}

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	if err := gitCheck(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}

	items, err := loadBranches()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if len(items) == 0 {
		fmt.Println("No prunable branches found.")
		return
	}

	p := tea.NewProgram(initialModel(items), tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
