package ui

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/brittonhayes/vala/internal/auth"
	"github.com/brittonhayes/vala/internal/config"
	"github.com/brittonhayes/vala/internal/llm"
	"github.com/brittonhayes/vala/internal/mode"
	"github.com/brittonhayes/vala/internal/tools"
	tea "github.com/charmbracelet/bubbletea"
)

type modeChoiceMsg struct {
	ans tools.ChoiceResponse
}

type connectProviderChoiceMsg struct {
	ans tools.ChoiceResponse
}

type connectModelsMsg struct {
	provider llm.ProviderInfo
	cred     auth.Credential
	models   []string
	err      error
}

type connectModelChoiceMsg struct {
	provider llm.ProviderInfo
	cred     auth.Credential
	ans      tools.ChoiceResponse
}

type connectDoneMsg struct {
	provider llm.Provider
	err      error
}

// slashCommand is one operator command invoked with a leading slash. Handlers
// mutate and return the model like any other Bubble Tea update.
type slashCommand struct {
	name    string // without the slash, e.g. "compact"
	desc    string // one-line help text
	handler func(m chatModel, args string) (tea.Model, tea.Cmd)
}

// commands is the ordered registry rendered by /help and dispatched by submit.
func (m chatModel) commands() []slashCommand {
	return []slashCommand{
		{"help", "list available commands", chatModel.cmdHelp},
		{"connect", "choose or switch the LLM provider", chatModel.cmdConnect},
		{"mode", "choose a specialization; /mode <name> switches the active mode live", chatModel.cmdMode},
		{"clear", "clear the conversation and transcript (keep the banner)", chatModel.cmdClear},
		{"compact", "summarize the conversation to reclaim context; optional focus text", chatModel.cmdCompact},
	}
}

// dispatchSlash parses input (which begins with '/') and runs the matching
// command. The bool reports whether input was handled as a slash command; when
// false, the caller treats input as a normal turn. Any '/'-prefixed input is
// handled here — an unknown command reports an error rather than reaching the
// agent.
func (m chatModel) dispatchSlash(input string) (tea.Model, tea.Cmd, bool) {
	if !strings.HasPrefix(input, "/") {
		return m, nil, false
	}
	name, args := splitCommand(input[1:])
	for _, c := range m.commands() {
		if c.name == name {
			m.commandPanel = ""
			model, cmd := c.handler(m, args)
			return model, cmd, true
		}
	}
	m.showCommandPanel(uiGutter + m.styles.Error.Render("unknown command: /"+name) + "  " + m.styles.Hint.Render("try /help"))
	return m, nil, true
}

// matchCommands fuzzy-filters the command registry against a query typed after
// the leading slash, ranking matches so the most relevant command sorts first.
// Name matches outrank description matches, and exact/prefix hits outrank looser
// subsequence ones. An empty query returns every command in registry order so the
// menu doubles as a full command list the moment "/" is typed.
func matchCommands(cmds []slashCommand, query string) []slashCommand {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return cmds
	}
	type scored struct {
		cmd   slashCommand
		score int
	}
	var matched []scored
	for _, c := range cmds {
		if s, ok := scoreCommand(c, query); ok {
			matched = append(matched, scored{c, s})
		}
	}
	// Stable so commands with equal scores keep their registry order.
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].score > matched[j].score })
	out := make([]slashCommand, len(matched))
	for i, mm := range matched {
		out[i] = mm.cmd
	}
	return out
}

// scoreCommand ranks one command against a lowercased query, reporting whether it
// matches at all. Higher is better: an exact name beats a name prefix beats a name
// subsequence beats a description substring beats a description subsequence.
func scoreCommand(c slashCommand, query string) (int, bool) {
	name := strings.ToLower(c.name)
	desc := strings.ToLower(c.desc)
	switch {
	case name == query:
		return 100, true
	case strings.HasPrefix(name, query):
		return 80, true
	case subsequence(query, name):
		return 60, true
	case strings.Contains(desc, query):
		return 40, true
	case subsequence(query, desc):
		return 20, true
	}
	return 0, false
}

// subsequence reports whether every byte of query appears in target in order
// (not necessarily contiguously) — the classic fuzzy-find test, so typing "cmt"
// still finds "compact".
func subsequence(query, target string) bool {
	qi := 0
	for i := 0; i < len(target) && qi < len(query); i++ {
		if target[i] == query[qi] {
			qi++
		}
	}
	return qi == len(query)
}

// splitCommand separates the first whitespace-delimited token (the command name)
// from the remaining arguments.
func splitCommand(s string) (name, args string) {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i], strings.TrimSpace(s[i+1:])
	}
	return s, ""
}

func (m chatModel) cmdHelp(_ string) (tea.Model, tea.Cmd) {
	var b strings.Builder
	b.WriteString(uiGutter + m.styles.BannerTag.Render("commands") + "\n")
	for _, c := range m.commands() {
		b.WriteString(uiGutter + m.styles.ToolCall.Render("/"+c.name) + "  " + m.styles.Hint.Render(c.desc) + "\n")
	}
	m.showCommandPanel(strings.TrimRight(b.String(), "\n"))
	return m, nil
}

// cmdConnect chooses or switches the active LLM provider mid-session. With no
// arguments it opens a provider picker; with a provider id it jumps straight to
// model selection. An inline secret stores an API key (remote) or base URL
// (local), but secrets typed inline are visible in shell history, so the guided
// `vala connect` command is the safer first-time setup path.
func (m chatModel) cmdConnect(args string) (tea.Model, tea.Cmd) {
	if m.running {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("busy") + "  " + m.styles.Hint.Render("wait for the current turn before switching providers"))
		return m, nil
	}
	if m.repl.Agent == nil {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("no agent in this session"))
		return m, nil
	}
	if m.repl.Connect == nil {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("live connect unavailable in this session"))
		return m, nil
	}

	fields := strings.Fields(args)
	if len(fields) == 0 {
		return m.startConnectProviderChoice()
	}

	id := fields[0]
	info, ok := llm.Builtin(id)
	if !ok {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("unknown provider: "+id) + "  " + m.styles.Hint.Render("run /connect to list providers"))
		return m, nil
	}

	// An inline secret stores a credential before switching: an API key for a
	// remote provider, or a base URL for a local server.
	if len(fields) >= 2 {
		if err := storeInlineCredential(info, fields[1]); err != nil {
			m.showCommandPanel(uiGutter + m.styles.Error.Render("could not save credential: "+err.Error()))
			return m, nil
		}
	}
	return m.startConnectModelChoice(info, connectCredential(info))
}

func (m chatModel) startConnectProviderChoice() (tea.Model, tea.Cmd) {
	req := tools.ChoiceRequest{
		Question: "Connect provider",
		Mode:     tools.ChoiceSingle,
		Options:  connectProviderOptions(),
	}
	reply := make(chan tools.ChoiceResponse, 1)
	m.choice = newChoicePrompt(choiceMsg{req: req, reply: reply})
	m.commandPanel = ""
	m.ta.Blur()
	m.relayout()
	return m, func() tea.Msg {
		return connectProviderChoiceMsg{ans: <-reply}
	}
}

func connectProviderOptions() []tools.ChoiceOption {
	store, _ := auth.Load()
	options := make([]tools.ChoiceOption, 0, len(llm.Providers()))
	for _, p := range llm.Providers() {
		detail := connectProviderHint(p)
		if store != nil {
			if _, ok := store.Get(p.ID); ok {
				detail += " · configured"
			}
		}
		if p.APIKeyEnv != "" && os.Getenv(p.APIKeyEnv) != "" {
			detail += " · " + p.APIKeyEnv
		}
		options = append(options, tools.ChoiceOption{ID: p.ID, Label: p.Name, Detail: detail})
	}
	return options
}

func connectProviderHint(p llm.ProviderInfo) string {
	switch {
	case p.Local:
		return "local server, no key"
	case p.OAuth:
		return "subscription login or API key"
	case p.APIKeyEnv != "":
		return "API key or " + p.APIKeyEnv
	default:
		return "API key"
	}
}

func (m chatModel) onConnectProviderChoice(ans tools.ChoiceResponse) (tea.Model, tea.Cmd) {
	if ans.Canceled || len(ans.Selected) == 0 {
		return m, nil
	}
	info, ok := llm.Builtin(ans.Selected[0])
	if !ok {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("unknown provider: "+ans.Selected[0]))
		return m, nil
	}
	return m.startConnectModelChoice(info, connectCredential(info))
}

func (m chatModel) startConnectModelChoice(info llm.ProviderInfo, cred auth.Credential) (tea.Model, tea.Cmd) {
	m.showCommandPanel(uiGutter + m.styles.ToolMeta.Render("finding models for "+info.ID+"…"))
	return m, discoverConnectModelsCmd(m.connectContext(), m.repl.Config, info, cred)
}

func discoverConnectModelsCmd(ctx context.Context, cfg config.Config, info llm.ProviderInfo, cred auth.Credential) tea.Cmd {
	return func() tea.Msg {
		models, err := llm.DiscoverModels(ctx, cfg, info.ID, cred)
		if err != nil {
			return connectModelsMsg{provider: info, cred: cred, err: err}
		}
		if info.Local {
			models = llm.ToolCompatibleModels(ctx, cfg, info.ID, cred, models)
			if len(models) == 0 {
				return connectModelsMsg{provider: info, cred: cred, err: fmt.Errorf("no installed %s models accept Vala's tools", info.Name)}
			}
		}
		return connectModelsMsg{provider: info, cred: cred, models: models}
	}
}

func (m chatModel) onConnectModels(msg connectModelsMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("not connected: "+msg.err.Error()) + "\n" +
			uiGutter + m.styles.Hint.Render(connectHint(msg.provider)))
		return m, nil
	}

	req := tools.ChoiceRequest{
		Question:  "Choose " + msg.provider.ID + " model",
		Mode:      tools.ChoiceSingle,
		Options:   connectModelOptions(msg.provider, msg.models),
		AllowChat: true,
	}
	reply := make(chan tools.ChoiceResponse, 1)
	m.choice = newChoicePrompt(choiceMsg{req: req, reply: reply})
	m.commandPanel = ""
	m.ta.Blur()
	m.relayout()
	return m, func() tea.Msg {
		return connectModelChoiceMsg{provider: msg.provider, cred: msg.cred, ans: <-reply}
	}
}

func connectModelOptions(info llm.ProviderInfo, models []string) []tools.ChoiceOption {
	models = orderedConnectModels(models, info.DefaultModel)
	options := make([]tools.ChoiceOption, 0, len(models))
	for _, model := range models {
		detail := "provider-listed"
		if model == info.DefaultModel {
			detail = "default"
		}
		options = append(options, tools.ChoiceOption{ID: model, Label: model, Detail: detail, Default: model == info.DefaultModel})
	}
	return options
}

func orderedConnectModels(models []string, def string) []string {
	out := make([]string, 0, len(models))
	seen := map[string]bool{}
	if def != "" {
		for _, model := range models {
			if model == def {
				out = append(out, model)
				seen[model] = true
				break
			}
		}
	}
	for _, model := range models {
		if model != "" && !seen[model] {
			out = append(out, model)
			seen[model] = true
		}
	}
	return out
}

func (m chatModel) onConnectModelChoice(msg connectModelChoiceMsg) (tea.Model, tea.Cmd) {
	if msg.ans.Canceled {
		return m, nil
	}
	model := ""
	if len(msg.ans.Selected) > 0 {
		model = msg.ans.Selected[0]
	} else {
		model = strings.TrimSpace(msg.ans.Message)
	}
	if model == "" {
		return m, nil
	}
	msg.cred.Model = model
	m.showCommandPanel(uiGutter + m.styles.ToolMeta.Render("checking tool support for "+model+"…"))
	return m, connectDoneCmd(m.connectContext(), msg.provider, msg.cred, m.repl.Connect)
}

func connectDoneCmd(ctx context.Context, info llm.ProviderInfo, cred auth.Credential, connect func(provider, model string) (llm.Provider, error)) tea.Cmd {
	return func() tea.Msg {
		provider, err := connect(info.ID, cred.Model)
		if err != nil {
			return connectDoneMsg{err: err}
		}
		if err := validateProviderTools(ctx, provider); err != nil {
			return connectDoneMsg{err: err}
		}
		if err := persistConnectChoice(info, cred); err != nil {
			return connectDoneMsg{err: err}
		}
		return connectDoneMsg{provider: provider}
	}
}

func validateProviderTools(ctx context.Context, provider llm.Provider) error {
	_, err := provider.Complete(ctx,
		"Validate that this model accepts tool definitions.",
		[]llm.Message{llm.UserText("Reply with ok.")},
		[]llm.ToolDef{{
			Name:        "noop",
			Description: "A no-op tool used only to validate tool-call support.",
			Properties:  map[string]any{},
		}},
	)
	if err != nil {
		return fmt.Errorf("model %q does not support Vala tools: %w", provider.Model(), err)
	}
	return nil
}

func persistConnectChoice(info llm.ProviderInfo, cred auth.Credential) error {
	store, err := auth.Load()
	if err != nil {
		return err
	}
	if existing, ok := store.Get(info.ID); ok {
		if cred.Type == "" {
			cred.Type = existing.Type
		}
		if cred.Key == "" {
			cred.Key = existing.Key
		}
		if cred.BaseURL == "" {
			cred.BaseURL = existing.BaseURL
		}
		if cred.Access == "" {
			cred.Access, cred.Refresh, cred.Expiry = existing.Access, existing.Refresh, existing.Expiry
		}
	}
	if cred.Type == "" {
		cred.Type = "api"
	}
	return store.Set(info.ID, cred)
}

func (m chatModel) onConnectDone(msg connectDoneMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("not connected: "+msg.err.Error()) + "\n" +
			uiGutter + m.styles.Hint.Render("run `vala connect` for guided setup"))
		return m, nil
	}
	provider := msg.provider
	if m.repl.Cwd != "" {
		_ = config.SaveProvider(m.repl.Cwd, provider.Provider(), provider.Model())
	}
	m.repl.Agent.SetProvider(provider)
	m.repl.Model = provider.Provider() + " · " + provider.Model()
	m.showCommandPanel(uiGutter + m.styles.BannerTag.Render("connected") + "  " +
		m.styles.ToolCall.Render(provider.Provider()) + "  " + m.styles.Hint.Render(provider.Model()))
	return m, nil
}

func connectCredential(info llm.ProviderInfo) auth.Credential {
	cred := auth.Credential{Type: "api"}
	if store, err := auth.Load(); err == nil {
		if existing, ok := store.Get(info.ID); ok {
			cred = existing
		}
	}
	if cred.Type == "" {
		cred.Type = "api"
	}
	if info.Local && cred.BaseURL == "" {
		cred.BaseURL = info.BaseURL
	}
	return cred
}

func connectHint(info llm.ProviderInfo) string {
	if info.Local {
		return "start the local server or pass a base URL: /connect " + info.ID + " <base-url>"
	}
	if info.APIKeyEnv != "" {
		return "add a key with `vala connect " + info.ID + "` or set " + info.APIKeyEnv
	}
	return "run `vala connect " + info.ID + "` for guided setup"
}

func (m chatModel) connectContext() context.Context {
	ctx, _ := context.WithTimeout(context.Background(), 30*time.Second)
	return ctx
}

// storeInlineCredential persists a secret passed to /connect: a base URL for a
// local provider, otherwise an API key. It preserves any existing model choice.
func storeInlineCredential(info llm.ProviderInfo, secret string) error {
	store, err := auth.Load()
	if err != nil {
		return err
	}
	cred := auth.Credential{Type: "api"}
	if existing, ok := store.Get(info.ID); ok {
		cred = existing
	}
	if info.Local {
		cred.BaseURL = secret
	} else {
		// An inline secret is an API key, so drop any prior OAuth tokens: the
		// operator is switching this provider back to key auth.
		cred.Type = "api"
		cred.Key = secret
		cred.Access, cred.Refresh, cred.Expiry = "", "", 0
	}
	return store.Set(info.ID, cred)
}

// cmdMode switches the active specialization live. With no arguments it opens an
// interactive picker; with a mode id it swaps directly — recomputing the system
// prompt and exposed tool set — without losing the conversation. The switch is
// blocked mid-turn so the running loop's tool set stays consistent.
func (m chatModel) cmdMode(args string) (tea.Model, tea.Cmd) {
	if m.repl.Agent == nil {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("no agent in this session"))
		return m, nil
	}
	if m.running {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("busy") + "  " + m.styles.Hint.Render("wait for the current turn before switching modes"))
		return m, nil
	}
	name := strings.TrimSpace(args)
	if name == "" {
		return m.startModeChoice()
	}
	return m.switchMode(name)
}

func (m chatModel) startModeChoice() (tea.Model, tea.Cmd) {
	req := tools.ChoiceRequest{
		Question: "Switch mode",
		Mode:     tools.ChoiceSingle,
		Options:  modeChoiceOptions(m.repl.Agent.Mode().ID),
	}
	reply := make(chan tools.ChoiceResponse, 1)
	m.choice = newChoicePrompt(choiceMsg{req: req, reply: reply})
	m.commandPanel = ""
	m.ta.Blur()
	m.relayout()
	return m, func() tea.Msg {
		return modeChoiceMsg{ans: <-reply}
	}
}

func modeChoiceOptions(active string) []tools.ChoiceOption {
	modes := mode.All()
	options := make([]tools.ChoiceOption, 0, len(modes))
	for _, md := range modes {
		options = append(options, tools.ChoiceOption{
			ID:      md.ID,
			Label:   md.Title,
			Detail:  md.Description,
			Default: md.ID == active,
		})
	}
	return options
}

func (m chatModel) onModeChoice(ans tools.ChoiceResponse) (tea.Model, tea.Cmd) {
	if ans.Canceled || len(ans.Selected) == 0 {
		return m, nil
	}
	return m.switchMode(ans.Selected[0])
}

func (m chatModel) switchMode(name string) (tea.Model, tea.Cmd) {
	mm, ok := mode.Get(name)
	if !ok {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("unknown mode: "+name) + "  " + m.styles.Hint.Render("valid: "+mode.IDs()))
		return m, nil
	}
	m.repl.Agent.SetMode(mm)
	m.commandPanel = ""
	m.relayout()
	return m, nil
}

func (m chatModel) cmdClear(_ string) (tea.Model, tea.Cmd) {
	if m.running {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("busy") + "  " + m.styles.Hint.Render("wait for the current turn before clearing"))
		return m, nil
	}
	m.history = nil
	m.blocks = []string{m.banner()} // keep only the banner
	m.lastInputTokens = 0
	m.commandPanel = ""
	m.refreshViewport()
	return m, nil
}

func (m chatModel) cmdCompact(args string) (tea.Model, tea.Cmd) {
	if m.running {
		m.showCommandPanel(uiGutter + m.styles.Error.Render("busy") + "  " + m.styles.Hint.Render("wait for the current turn before compacting"))
		return m, nil
	}
	if len(m.history) == 0 {
		m.showCommandPanel(uiGutter + m.styles.Hint.Render("nothing to compact yet"))
		return m, nil
	}
	return m.startCompaction(args, false)
}

func (m *chatModel) showCommandPanel(panel string) {
	m.commandPanel = panel
	m.relayout()
}
