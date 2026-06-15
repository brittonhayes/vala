package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/brittonhayes/vala/internal/llm"
	"github.com/brittonhayes/vala/internal/session"
	"github.com/brittonhayes/vala/internal/tool"
	"github.com/brittonhayes/vala/internal/tools"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// spinnerFrames is a smooth braille cycle that reads as continuous motion.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// maxInputLines caps how tall the composer grows as text wraps before it
// starts to scroll internally, mirroring Claude Code's expanding composer.
const maxInputLines = 10

const (
	inputPlaceholder          = "Ask vala to investigate, write a detection, or run a command…"
	choicePlaceholder         = "Type a reply or adjustment for vala…"
	brandGlyph                = "◇"
	uiGutter                  = "  "
	topPaddingRows            = 1
	composerFooterPaddingRows = 1
	bottomPaddingRows         = 1
)

// --- messages forwarded from the agent goroutine into the event loop ---

type assistantMsg string
type toolCallMsg struct{ name, summary string }
type toolResultMsg struct {
	name   string
	result tool.Result
}
type deniedMsg struct{ name string }
type turnDoneMsg struct {
	history []llm.Message
	err     error
}

// usageMsg carries token counts reported by the agent after each model response.
type usageMsg struct{ input, output int64 }

// compactDoneMsg reports the result of a /compact or auto-compaction run.
type compactDoneMsg struct {
	history []llm.Message
	summary string
	auto    bool // true when triggered by auto-compaction rather than /compact
	err     error
}

// permMsg asks the operator to approve a tool call. The agent goroutine blocks
// on reply until the UI answers.
type permMsg struct {
	name, summary string
	reply         chan bool
}

// chatModel is the Bubble Tea model: a scrolling transcript with an always-on
// composer at the bottom that accepts new messages even while the agent runs.
type chatModel struct {
	repl   *REPL
	styles Styles
	md     *markdownRenderer

	vp viewport.Model
	ta textarea.Model
	sp spinner.Model

	width, height int
	ready         bool

	blocks  []string      // rendered transcript blocks, top to bottom
	history []llm.Message // conversation carried across turns
	queue   []string      // messages typed while a turn is running

	running    bool
	compacting bool // a compaction LLM call is in flight
	phase      string
	started    time.Time
	cancel     context.CancelFunc

	lastInputTokens   int64 // most recent prompt token count, for auto-compaction
	compactedLen      int   // history length right after the last compaction (its seed)
	warnedTightBudget bool  // true once we've warned that overhead alone fills the window

	perm *permMsg // pending permission request, nil when none

	choice *choicePrompt // pending operator choice request, nil when none

	// Slash-command autocomplete: when the input is a bare "/foo" (no args yet),
	// compMatches holds the fuzzy-ranked commands and compIdx the highlighted row.
	compActive   bool
	compMatches  []slashCommand
	compIdx      int
	commandPanel string // transient slash-command output, kept out of transcript
}

// maxCompletionRows caps how many command suggestions show at once so the menu
// never crowds out the transcript.
const maxCompletionRows = 8

func newChatModel(r *REPL) chatModel {
	ta := textarea.New()
	ta.Placeholder = inputPlaceholder
	ta.Prompt = "› "
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	ta.MaxHeight = maxInputLines
	ta.SetHeight(1)
	// Keep the composer visually flat; spacing is handled by the shared gutter.
	ta.FocusedStyle.Base = lipgloss.NewStyle()
	ta.BlurredStyle.Base = lipgloss.NewStyle()
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.FocusedStyle.Prompt = r.styles.Prompt
	ta.BlurredStyle.Prompt = r.styles.Hint
	ta.FocusedStyle.Placeholder = r.styles.Hint
	ta.BlurredStyle.Placeholder = r.styles.Hint
	// Enter submits; explicit newlines come from ctrl+j or alt+enter.
	ta.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("ctrl+j", "alt+enter"))
	ta.Focus()

	sp := spinner.New()
	sp.Spinner = spinner.Spinner{Frames: spinnerFrames, FPS: time.Second / 10}
	sp.Style = r.styles.Spinner

	m := chatModel{
		repl:   r,
		styles: r.styles,
		md:     newMarkdownRenderer(80),
		ta:     ta,
		sp:     sp,
		phase:  phaseThinking,
	}
	m.blocks = append(m.blocks, m.banner())
	return m
}

func (m chatModel) Init() tea.Cmd {
	return textarea.Blink
}

func (m chatModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		return m.resize(msg.Width, msg.Height)

	case tea.KeyMsg:
		return m.onKey(msg)

	case tea.MouseMsg:
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		return m, cmd

	case assistantMsg:
		m.phase = phaseThinking
		m.repl.Session.Add(session.Entry{Kind: session.KindAssistant, Content: string(msg)})
		m.append("\n" + indentBlock(m.md.render(string(msg)), uiGutter))
		return m, nil

	case toolCallMsg:
		m.phase = phaseFor(msg.name, msg.summary)
		m.repl.Session.Add(session.Entry{Kind: session.KindToolCall, Tool: msg.name, Content: msg.summary})
		// Routine tool activity stays grayscale and terse, like Claude Code: a dim
		// bullet, a muted name, and a clean argument only when there is one worth
		// showing. Raw JSON blobs are suppressed inline (they live in the
		// transcript); only the agent's own text earns color.
		line := uiGutter + m.styles.ToolMeta.Render("⏺") + " " + m.styles.Result.Render(msg.name)
		if s := oneLine(msg.summary, 64); s != "" {
			line += "  " + m.styles.Hint.Render(s)
		}
		// Lead with a blank line so each tool group is set off from the surrounding
		// text and from the prior group; the result line stays tucked beneath.
		m.append("\n" + line)
		return m, nil

	case toolResultMsg:
		m.phase = phaseThinking
		m.repl.Session.Add(session.Entry{Kind: session.KindToolResult, Tool: msg.name, Content: msg.result.Content, IsError: msg.result.IsError})
		m.append(m.renderResult(msg.result))
		return m, nil

	case deniedMsg:
		m.append(uiGutter + m.styles.Denied.Render("✗ denied") + "  " + m.styles.ToolMeta.Render(msg.name))
		return m, nil

	case permMsg:
		m.perm = &msg
		m.ta.Blur()
		return m, nil

	case choiceMsg:
		m.choice = newChoicePrompt(msg)
		m.ta.Reset()
		m.ta.Placeholder = inputPlaceholder
		m.ta.Blur()
		m.relayout()
		return m, nil

	case turnDoneMsg:
		return m.onTurnDone(msg)

	case usageMsg:
		m.lastInputTokens = msg.input
		return m, nil

	case compactDoneMsg:
		return m.onCompactDone(msg)

	case modeChoiceMsg:
		return m.onModeChoice(msg.ans)

	case connectProviderChoiceMsg:
		return m.onConnectProviderChoice(msg.ans)

	case connectModelsMsg:
		return m.onConnectModels(msg)

	case connectModelChoiceMsg:
		return m.onConnectModelChoice(msg)

	case connectDoneMsg:
		return m.onConnectDone(msg)

	case spinner.TickMsg:
		if !m.running {
			return m, nil
		}
		var cmd tea.Cmd
		m.sp, cmd = m.sp.Update(msg)
		return m, cmd
	}

	// Default: feed the composer (typing, cursor blink, etc.).
	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	return m, cmd
}

// onKey routes key presses, accounting for the permission modal and the
// running/idle distinction.
func (m chatModel) onKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Operator choices capture the keyboard until answered. The choice UI has its
	// own chat mode for free-form replies.
	if m.choice != nil {
		return m.onChoiceKey(msg)
	}

	// Permission modal captures the keyboard until answered.
	if m.perm != nil {
		switch strings.ToLower(msg.String()) {
		case "y", "enter":
			m.answerPerm(true)
		case "n", "esc", "ctrl+c":
			m.answerPerm(false)
		}
		return m, nil
	}

	// The autocomplete menu captures navigation and selection keys while it is
	// open; everything else (typing, backspace) falls through to the textarea and
	// re-filters the menu below.
	if m.compActive {
		switch msg.String() {
		case "up", "ctrl+p":
			if m.compIdx > 0 {
				m.compIdx--
			}
			return m, nil
		case "down", "ctrl+n":
			if m.compIdx < len(m.compMatches)-1 {
				m.compIdx++
			}
			return m, nil
		case "tab":
			// Fill in the highlighted command and keep editing so args can follow.
			m.acceptCompletion()
			m.relayout()
			return m, nil
		case "enter":
			// Run the highlighted command immediately.
			m.acceptCompletion()
			return m.submit()
		case "esc":
			m.compActive = false
			m.relayout()
			return m, nil
		}
	}

	switch msg.String() {
	case "ctrl+c":
		if m.running {
			m.interrupt()
			return m, nil
		}
		return m, tea.Quit
	case "esc":
		if m.commandPanel != "" {
			m.commandPanel = ""
			m.relayout()
			return m, nil
		}
		if m.running {
			m.interrupt()
		}
		return m, nil
	case "enter":
		return m.submit()
	case "shift+tab":
		// Toggle the interactivity profile without leaving the session. The banner
		// and next model turn both reflect the new profile.
		m.repl.Gate.CycleMode()
		if m.repl.Agent != nil {
			m.repl.Agent.RefreshPrompt()
		}
		m.refreshViewport()
		return m, nil
	case "pgup", "pgdown", "ctrl+u", "ctrl+d":
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		return m, cmd
	}

	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	m.commandPanel = ""
	m.updateCompletion()
	m.relayout()
	return m, cmd
}

// updateCompletion recomputes the autocomplete menu from the current input. The
// menu is shown only while the operator is typing a bare slash-command name —
// input that starts with "/" and has no whitespace yet — so it disappears the
// moment they start typing arguments or anything that is not a command.
func (m *chatModel) updateCompletion() {
	val := m.ta.Value()
	if !strings.HasPrefix(val, "/") || strings.ContainsAny(val, " \t\n") {
		m.compActive = false
		m.compMatches = nil
		m.compIdx = 0
		return
	}
	matches := matchCommands(m.commands(), val[1:])
	if len(matches) == 0 {
		m.compActive = false
		m.compMatches = nil
		m.compIdx = 0
		return
	}
	m.compMatches = matches
	m.compActive = true
	if m.compIdx >= len(matches) {
		m.compIdx = len(matches) - 1
	}
	if m.compIdx < 0 {
		m.compIdx = 0
	}
}

// acceptCompletion replaces the input with the highlighted command, leaving a
// trailing space so arguments can follow, and closes the menu.
func (m *chatModel) acceptCompletion() {
	if !m.compActive || len(m.compMatches) == 0 {
		return
	}
	c := m.compMatches[m.compIdx]
	m.ta.SetValue("/" + c.name + " ")
	m.ta.CursorEnd()
	m.compActive = false
	m.compMatches = nil
	m.compIdx = 0
	m.commandPanel = ""
}

// submit sends the current input: starting a turn when idle, or queueing it when
// the agent is busy.
func (m chatModel) submit() (tea.Model, tea.Cmd) {
	input := strings.TrimSpace(m.ta.Value())
	if input == "" {
		if m.commandPanel != "" {
			m.commandPanel = ""
			m.relayout()
		}
		return m, nil
	}
	if input == "exit" || input == "quit" {
		return m, tea.Quit
	}
	m.ta.Reset()
	m.commandPanel = ""
	m.relayout()

	// Slash commands are handled by the UI and never recorded as user turns or
	// sent to the agent.
	if strings.HasPrefix(input, "/") {
		if model, cmd, handled := m.dispatchSlash(input); handled {
			return model, cmd
		}
	}

	m.repl.Session.Add(session.Entry{Kind: session.KindUser, Content: input})

	if m.running {
		m.queue = append(m.queue, input)
		m.append(uiGutter + m.styles.User.Render("› "+oneLine(input, 96)) + "  " + m.styles.Queued.Render("(queued)"))
		return m, nil
	}
	m.append(uiGutter + m.styles.User.Render("› "+input))
	return m.startTurn(input)
}

// startTurn launches the agent for one user message in a goroutine, forwarding
// events back as messages and reporting completion via turnDoneMsg.
func (m chatModel) startTurn(input string) (tea.Model, tea.Cmd) {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.running = true
	m.phase = phaseThinking
	m.started = time.Now()

	p := m.repl.program
	history := m.history
	ev := m.repl.events(p)
	go func() {
		updated, err := m.repl.Agent.Run(ctx, history, input, ev)
		p.Send(turnDoneMsg{history: updated, err: err})
	}()
	return m, m.sp.Tick
}

// onTurnDone records the result and either starts the next queued message or
// returns to idle.
func (m chatModel) onTurnDone(msg turnDoneMsg) (tea.Model, tea.Cmd) {
	m.running = false
	m.cancel = nil
	m.history = msg.history
	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			m.append(uiGutter + m.styles.Denied.Render("⊘ interrupted"))
		} else {
			m.append(uiGutter + m.styles.Error.Render("error: "+msg.err.Error()))
		}
		return m, nil // do not auto-compact on a failed turn
	}
	// Optimistically compact early when the prompt is approaching the window.
	// Queued messages drain after the compaction completes, against the smaller
	// history.
	if m.shouldAutoCompact() {
		m.warnedTightBudget = false
		return m.startCompaction("", true)
	}
	// Over the budget but shouldAutoCompact declined: the load is fixed overhead
	// (system prompt + connected tools), not summarizable conversation, so
	// compacting again would only reproduce a similar seed — the must-compact
	// loop. Warn once instead of looping silently; re-arm once we drop back under.
	if m.overBudget() {
		if !m.warnedTightBudget {
			m.warnedTightBudget = true
			m.append(uiGutter + m.styles.Denied.Render("⚠ near the context window limit, but the load is mostly fixed overhead "+
				"(system prompt + connected tools) rather than conversation — compaction can't reclaim it. "+
				"Switch to a larger-window model with /connect or disable unused MCP tools."))
		}
	} else {
		m.warnedTightBudget = false
	}
	if len(m.queue) > 0 {
		next := m.queue[0]
		m.queue = m.queue[1:]
		m.append(uiGutter + m.styles.User.Render("› "+next))
		return m.startTurn(next)
	}
	return m, nil
}

// startCompaction launches a conversation summary in a goroutine, mirroring
// startTurn. It works for both manual /compact (auto=false) and optimistic
// auto-compaction (auto=true).
func (m chatModel) startCompaction(focus string, auto bool) (tea.Model, tea.Cmd) {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.running = true
	m.compacting = true
	m.phase = "Compacting conversation"
	m.started = time.Now()
	if auto {
		m.append(uiGutter + m.styles.Hint.Render("● auto-compacting context (approaching window limit)…"))
	} else {
		m.append(uiGutter + m.styles.Hint.Render("● compacting conversation…"))
	}

	p := m.repl.program
	history := m.history
	go func() {
		newHist, summary, err := m.repl.Agent.Compact(ctx, history, focus)
		p.Send(compactDoneMsg{history: newHist, summary: summary, auto: auto, err: err})
	}()
	return m, m.sp.Tick
}

// onCompactDone records the compaction result, swaps in the summarized history,
// and drains any messages queued while it ran.
func (m chatModel) onCompactDone(msg compactDoneMsg) (tea.Model, tea.Cmd) {
	m.running = false
	m.compacting = false
	m.cancel = nil
	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			m.append(uiGutter + m.styles.Denied.Render("⊘ compaction interrupted"))
		} else {
			m.append(uiGutter + m.styles.Error.Render("compaction failed: "+msg.err.Error()))
		}
		return m, nil
	}
	priorMsgs := len(m.history)
	priorTokens := m.lastInputTokens
	m.history = msg.history
	m.compactedLen = len(msg.history) // baseline so we don't re-compact the bare seed
	m.lastInputTokens = 0             // next turn re-measures the smaller prompt
	m.warnedTightBudget = false
	// The recap is context for the model, not the operator: seed it into the new
	// history (already done via msg.history) and keep the full text in the session
	// log for the record, but show only a one-line confirmation in the transcript.
	m.repl.Session.Add(session.Entry{Kind: session.KindAssistant, Content: "[context compacted]\n\n" + msg.summary})
	m.append(uiGutter + m.styles.Hint.Render(compactNotice(priorMsgs, priorTokens)))
	if len(m.queue) > 0 {
		next := m.queue[0]
		m.queue = m.queue[1:]
		m.append(uiGutter + m.styles.User.Render("› "+next))
		return m.startTurn(next)
	}
	return m, nil
}

// minCompactGain is how many messages must accumulate beyond the last
// compaction's seed before another auto-compaction is worthwhile. Re-summarizing
// a history that has barely grown only reproduces a similar-size seed — the
// must-compact loop the operator hits when fixed overhead dominates the window.
const minCompactGain = 2

// shouldAutoCompact reports whether the latest prompt has crossed the configured
// fraction of the context window AND enough conversation has accrued since the
// last compaction to make summarizing it worthwhile. Disabled when either
// threshold is non-positive or when there is no history to compact.
func (m chatModel) shouldAutoCompact() bool {
	if !m.overBudget() || len(m.history) == 0 {
		return false
	}
	// Nothing meaningful has accumulated since the last compaction (or session
	// start): compacting again cannot shrink the prompt, so don't.
	return len(m.history) > m.compactedLen+minCompactGain
}

// overBudget reports whether the latest prompt size has crossed the configured
// fraction of the context window, regardless of whether compaction can help.
func (m chatModel) overBudget() bool {
	win := m.repl.ContextWindow
	frac := m.repl.AutoCompactThreshold
	if win <= 0 || frac <= 0 {
		return false
	}
	return m.lastInputTokens >= int64(float64(win)*frac)
}

// compactNotice is the one-line transcript confirmation shown after compaction.
// The full recap stays hidden — it is fed to the model, not pasted for the
// operator to scroll past.
func compactNotice(msgs int, tokens int64) string {
	s := "● context compacted — prior conversation summarized"
	if msgs > 0 {
		s += fmt.Sprintf(" (%d messages", msgs)
		if tokens > 0 {
			s += fmt.Sprintf(", ~%s tokens", humanCount(tokens))
		}
		s += " folded into a recap)"
	}
	return s
}

// humanCount renders a token count compactly: 1500 -> "2k", 1_200_000 -> "1.2M".
func humanCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.0fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// interrupt cancels the in-flight turn and resolves any pending permission
// request so the agent goroutine cannot deadlock.
func (m *chatModel) interrupt() {
	if m.perm != nil {
		m.perm.reply <- false
		m.perm = nil
		m.ta.Focus()
	}
	if m.choice != nil {
		m.choice.reply <- tools.ChoiceResponse{Canceled: true}
		m.choice = nil
		m.ta.Placeholder = inputPlaceholder
		m.ta.Focus()
	}
	if m.cancel != nil {
		m.cancel()
	}
}

// answerPerm replies to the pending permission request.
func (m *chatModel) answerPerm(allow bool) {
	if m.perm == nil {
		return
	}
	m.perm.reply <- allow
	if !allow {
		m.append(uiGutter + m.styles.Denied.Render("✗ denied") + "  " + m.styles.ToolMeta.Render(m.perm.name))
	}
	m.perm = nil
	m.ta.Focus()
}

// --- rendering ---

func (m chatModel) View() string {
	if !m.ready {
		return "starting vala…"
	}
	box := m.styles.InputBox
	if m.running {
		box = m.styles.InputBoxBusy
	}
	parts := []string{}
	for range topPaddingRows {
		parts = append(parts, "")
	}
	parts = append(parts, m.vp.View())
	if menu := m.completionView(); menu != "" {
		parts = append(parts, menu)
	}
	if panel := m.commandPanelView(); panel != "" {
		parts = append(parts, panel)
	}
	if choice := m.choiceView(); choice != "" {
		parts = append(parts, choice)
	}
	parts = append(parts,
		m.statusLine(),
		box.Width(max(1, m.width)).Render(indentBlock(m.ta.View(), uiGutter)),
	)
	for range composerFooterPaddingRows {
		parts = append(parts, "")
	}
	if footer := m.footer(); footer != "" {
		parts = append(parts, footer)
	}
	for range bottomPaddingRows {
		parts = append(parts, "")
	}
	return lipgloss.JoinVertical(lipgloss.Left, parts...)
}

// completionView renders the slash-command autocomplete menu shown just above the
// input box, with the highlighted row reversed out so the selection is obvious.
func (m chatModel) completionView() string {
	if !m.compActive {
		return ""
	}
	items := m.compMatches
	if len(items) > maxCompletionRows {
		items = items[:maxCompletionRows]
	}
	var b strings.Builder
	for i, c := range items {
		name := "/" + c.name
		if i == m.compIdx {
			b.WriteString(uiGutter + m.styles.CompletionSel.Render(" "+name+" ") + "  " + m.styles.Hint.Render(c.desc))
		} else {
			b.WriteString(uiGutter + m.styles.CompletionName.Render(name) + "  " + m.styles.ToolMeta.Render(c.desc))
		}
		if i < len(items)-1 {
			b.WriteString("\n")
		}
	}
	return b.String()
}

// commandPanelView renders slash-command output outside the transcript. It is
// cleared on the next edit or command, so command pickers do not linger in
// scrollback after the operator has acted on them.
func (m chatModel) commandPanelView() string {
	if strings.TrimSpace(m.commandPanel) == "" {
		return ""
	}
	return m.commandPanel
}

// completionHeight is the on-screen row count of the autocomplete menu, used to
// reserve space when sizing the viewport. Zero when the menu is hidden.
func (m chatModel) completionHeight() int {
	if !m.compActive {
		return 0
	}
	n := len(m.compMatches)
	if n > maxCompletionRows {
		n = maxCompletionRows
	}
	return n
}

// commandPanelHeight is the row count reserved for transient slash-command
// output above the input.
func (m chatModel) commandPanelHeight() int {
	if strings.TrimSpace(m.commandPanel) == "" {
		return 0
	}
	return strings.Count(m.commandPanel, "\n") + 1
}

// statusLine sits just above the input: the activity spinner while running, the
// permission request when one is pending, or a blank spacer when idle.
func (m chatModel) statusLine() string {
	if m.choice != nil {
		return uiGutter + m.styles.SpinnerLabel.Render("waiting for your choice")
	}
	if m.perm != nil {
		return m.permissionLine()
	}
	if !m.running {
		return ""
	}
	line := uiGutter + m.sp.View() + " " + m.styles.SpinnerLabel.Render(m.phase)
	if e := time.Since(m.started).Round(time.Second); e >= time.Second {
		line += " " + m.styles.Hint.Render("· "+e.String())
	}
	line += "  " + m.styles.Hint.Render("esc to interrupt")
	if n := len(m.queue); n > 0 {
		line += "  " + m.styles.Queued.Render(fmt.Sprintf("· %d queued", n))
	}
	return line
}

func (m chatModel) permissionLine() string {
	width := max(24, m.width-4)
	lines := []string{
		uiGutter + m.styles.Permission.Render("approve") + " " + m.styles.ToolCall.Render(m.perm.name) + m.styles.Permission.Render("?"),
	}
	if summary := strings.TrimSpace(m.perm.summary); summary != "" {
		for _, line := range wrapChoiceText(summary, width-2) {
			lines = append(lines, uiGutter+uiGutter+m.styles.ToolMeta.Render(line))
		}
	}
	lines = append(lines, uiGutter+
		m.styles.PermissionKey.Render("Y")+m.styles.Hint.Render(" approve")+
		m.styles.Hint.Render(" · ")+
		m.styles.PermissionKey.Render("N")+m.styles.Hint.Render(" deny"))
	return strings.Join(lines, "\n")
}

func (m chatModel) statusHeight() int {
	line := m.statusLine()
	if line == "" {
		return 1
	}
	return strings.Count(line, "\n") + 1
}

func (m chatModel) footer() string {
	if m.choice != nil {
		return m.choiceFooter()
	}
	if m.perm != nil {
		return ""
	}
	parts := []string{}
	if permissions := m.permissionStatusLine(); permissions != "" {
		parts = append(parts, permissions)
	}
	if active := m.activeModeLabel(); active != "" {
		parts = append(parts, m.styles.Hint.Render("mode: "+active))
	}
	if len(parts) == 0 {
		return ""
	}
	return m.inputTextGutter() + strings.Join(parts, "   ")
}

func (m chatModel) inputTextGutter() string {
	return uiGutter + strings.Repeat(" ", lipgloss.Width(m.ta.Prompt))
}

// banner is the curated session header, rendered as the first transcript block.
func (m chatModel) banner() string {
	return uiGutter + m.styles.Banner.Render(brandGlyph+" vala") + "  " + m.styles.Hint.Render(displayModel(m.repl.Model))
}

func displayModel(model string) string {
	parts := strings.Split(model, " · ")
	return strings.TrimSpace(parts[len(parts)-1])
}

func (m chatModel) permissionStatusLine() string {
	if m.repl == nil || m.repl.Gate == nil {
		return ""
	}
	if string(m.repl.Gate.Mode) == "auto" {
		return m.styles.Mode.Render("permissions: auto") + " " +
			m.styles.Hint.Render("(shift+tab to cycle permissions)")
	}
	return m.styles.Hint.Render("shift+tab to cycle permissions")
}

func (m chatModel) activeModeLabel() string {
	if m.repl == nil || m.repl.Agent == nil {
		return ""
	}
	return m.repl.Agent.Mode().ID
}

// evidenceLine renders the connected-evidence summary for the banner, e.g.
// "evidence · scanner ✓ 4 tools · wiz ✗ command not found". When no sources are
// configured it nudges the operator toward connecting one rather than leaving a
// silent gap. Failures are shown inline so a non-connecting source is never
// swallowed behind the alt-screen.
func (m chatModel) evidenceLine() string {
	if len(m.repl.Evidence) == 0 {
		return m.styles.Hint.Render("evidence · none connected · ") +
			m.styles.ToolMeta.Render("run `vala setup` to add a source")
	}
	parts := make([]string, 0, len(m.repl.Evidence))
	for _, e := range m.repl.Evidence {
		if e.OK() {
			parts = append(parts, m.styles.ToolCall.Render(e.Name)+" "+
				m.styles.Prompt.Render("✓")+" "+m.styles.ToolMeta.Render(fmt.Sprintf("%d tools", e.Tools)))
			continue
		}
		parts = append(parts, m.styles.ToolMeta.Render(e.Name)+" "+
			m.styles.Error.Render("✗")+" "+m.styles.ResultErr.Render(oneLine(e.Err.Error(), 60)))
	}
	return m.styles.Hint.Render("evidence · ") + strings.Join(parts, m.styles.Hint.Render(" · "))
}

// renderResult shows rich operator-facing metadata when a tool returns a card,
// otherwise it falls back to a compact one-line snippet with a "(+N lines)"
// marker when there is more. The full content is preserved in the session
// transcript on disk, so nothing is lost. Errors always keep the compact error
// style so failures are never mistaken for successful state changes.
func (m chatModel) renderResult(result tool.Result) string {
	if !result.IsError && result.Card != nil {
		return m.renderCard(*result.Card)
	}
	return m.renderResultLine(result.Content, result.IsError)
}

func (m chatModel) renderResultLine(content string, isErr bool) string {
	trimmed := strings.TrimRight(content, "\n")
	if isErr {
		return m.styles.Error.Render(uiGutter+"⎿ ") + m.styles.ResultErr.Render(oneLine(trimmed, 80))
	}
	connector := m.styles.ToolMeta.Render(uiGutter + "⎿ ")
	if trimmed == "" {
		return connector + m.styles.Hint.Render("done")
	}
	first := trimmed
	if i := strings.IndexByte(trimmed, '\n'); i >= 0 {
		first = trimmed[:i]
	}
	out := connector + m.styles.Hint.Render(oneLine(first, 64))
	if extra := strings.Count(trimmed, "\n"); extra > 0 {
		out += m.styles.ToolMeta.Render(fmt.Sprintf("  (+%d lines)", extra))
	}
	return out
}

func (m chatModel) renderCard(card tool.Card) string {
	var lines []string
	title := strings.TrimSpace(card.Title)
	if title == "" {
		title = "Tool result"
	}
	head := m.styles.ToolMeta.Render(uiGutter+"⎿ ") + m.styles.CardTitle.Render(title)
	if summary := strings.TrimSpace(card.Summary); summary != "" {
		head += m.styles.ToolMeta.Render(" · ") + m.styles.CardSummary.Render(oneLine(summary, 72))
	}
	lines = append(lines, head)
	bodyWidth := max(24, min(88, m.width-7))
	prefix := "     "
	if len(card.Changes) > 0 {
		for _, change := range card.Changes {
			if line := m.renderCardChange(change, bodyWidth); line != "" {
				lines = append(lines, prefix+line)
			}
		}
	}
	if len(card.Fields) > 0 {
		for _, field := range firstFields(card.Fields, 3) {
			if line := m.renderCardField(field, bodyWidth); line != "" {
				lines = append(lines, prefix+line)
			}
		}
	}
	if card.Link != "" {
		if line := m.renderCardField(tool.Field{Label: "link", Value: card.Link}, bodyWidth); line != "" {
			lines = append(lines, prefix+line)
		}
	}
	if len(card.Suggestions) > 0 {
		lines = append(lines, prefix+m.renderSuggestion(card.Suggestions[0], bodyWidth))
	}
	return strings.Join(lines, "\n")
}

func (m chatModel) renderCardField(field tool.Field, bodyWidth int) string {
	label := strings.TrimSpace(field.Label)
	value := strings.TrimSpace(field.Value)
	if label == "" || value == "" {
		return ""
	}
	text := label + ": " + value
	return m.styles.CardLabel.Render(oneLine(text, bodyWidth))
}

func (m chatModel) renderCardChange(change tool.Change, bodyWidth int) string {
	label := strings.TrimSpace(change.Label)
	after := strings.TrimSpace(change.After)
	before := strings.TrimSpace(change.Before)
	if label == "" || after == "" {
		return ""
	}
	text := label + " added: " + after
	if before != "" {
		text = label + " updated: " + before + " -> " + after
	}
	return m.styles.CardChange.Render(oneLine(text, bodyWidth))
}

func (m chatModel) renderSuggestion(s tool.Suggestion, bodyWidth int) string {
	title := strings.TrimSpace(s.Title)
	if title == "" {
		title = "Follow-up hunt"
	}
	return m.styles.CardSuggest.Render(oneLine("queue next: "+title, bodyWidth))
}

func firstFields(fields []tool.Field, n int) []tool.Field {
	if len(fields) <= n {
		return fields
	}
	return fields[:n]
}

// append adds a rendered block to the transcript and scrolls to it.
func (m *chatModel) append(block string) {
	m.blocks = append(m.blocks, block)
	m.refreshViewport()
}

func (m *chatModel) refreshViewport() {
	if !m.ready {
		return
	}
	if len(m.blocks) > 0 {
		m.blocks[0] = m.banner()
	}
	m.vp.SetContent(strings.Join(m.blocks, "\n"))
	m.vp.GotoBottom()
}

// resize recomputes the layout for a new terminal size.
func (m chatModel) resize(w, h int) (tea.Model, tea.Cmd) {
	m.width, m.height = w, h
	m.md = newMarkdownRenderer(w - lipgloss.Width(uiGutter))
	m.ta.SetWidth(max(1, w-lipgloss.Width(uiGutter)))
	if !m.ready {
		m.vp = viewport.New(w, m.viewportHeight())
		m.ready = true
	}
	m.relayout()
	return m, nil
}

// relayout adjusts the input height to its content and resizes the viewport to
// fill the remaining space.
func (m *chatModel) relayout() {
	if !m.ready {
		return
	}
	m.ta.SetHeight(m.inputLines())
	m.vp.Width = m.width
	m.vp.Height = m.viewportHeight()
	m.refreshViewport()
}

// inputLines is the on-screen height of the composer: the number of rows the
// current value wraps to, clamped to maxInputLines. It counts soft-wrapped rows
// (not just hard newlines) so long text expands the composer like Claude Code.
func (m chatModel) inputLines() int {
	lines := inputRows(m.ta.Value(), m.ta.Width())
	if lines > maxInputLines {
		lines = maxInputLines
	}
	return lines
}

// viewportHeight returns the rows available for the transcript after reserving
// space for the top breathing room, status line, flat composer, footer, and
// bottom breathing room.
func (m chatModel) viewportHeight() int {
	lines := 1
	if m.ready {
		lines = m.inputLines()
	}
	footer := m.footerHeight()
	h := m.height - topPaddingRows - lines - m.statusHeight() - footer - composerFooterPaddingRows - bottomPaddingRows - m.completionHeight() - m.commandPanelHeight() - m.choiceHeight()
	if h < 3 {
		h = 3
	}
	return h
}

func (m chatModel) footerHeight() int {
	if m.footer() == "" {
		return 0
	}
	return 1
}

func indentBlock(s, indent string) string {
	if s == "" {
		return indent
	}
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = indent + lines[i]
	}
	return strings.Join(lines, "\n")
}
