package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/capture"
	"github.com/lcommit/codeshow/internal/cliauth"
	"github.com/lcommit/codeshow/internal/userconfig"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
	"golang.org/x/term"
)

// Options select the entry point.
type Options struct {
	Start    string // "setup" (everything), "share" (projects), "login" (key)
	Theme    string // --theme
	Cwd      string
	FromNvim bool
	// Detect replaces capture detection (tests).
	Detect func() ([]capture.Finding, error)
}

type screenID int

const (
	scWelcome screenID = iota
	scNvim
	scServer
	scKey
	scKeep // "Keep a snapshot after the stream?"
	scShare
	scSummary
)

// ErrNotInteractive: setup needs a terminal.
var ErrNotInteractive = errors.New("codeshow setup needs an interactive terminal (or run it from Neovim: :Codeshow setup)")

// Run runs the TUI.
func Run(o Options) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return ErrNotInteractive
	}
	cfg, _, err := userconfig.Load()
	if err != nil {
		return err
	}
	theme := Theme(o.Theme, cfg.Theme)
	Pin(theme)
	w := newWizard(o, cfg, theme)
	if o.Start == "login" && cfg.Server == "" {
		return errors.New("no server configured yet: run `codeshow setup` first")
	}
	p := tea.NewProgram(w, tea.WithAltScreen())
	w.send = p.Send
	m, err := p.Run()
	if err != nil {
		return err
	}
	if fw, ok := m.(*wizard); ok {
		fw.key = ""
		if fw.loginCancel != nil {
			fw.loginCancel()
		}
		if fw.exitMsg != "" {
			fmt.Println(fw.exitMsg)
		}
	}
	return nil
}

type wizard struct {
	o       Options
	cfg     *userconfig.Config
	theme   string
	pal     palette
	width   int
	height  int
	screens []screenID
	idx     int
	send    func(tea.Msg)
	exitMsg string
	flash   string // one-line result shown on the next screen
	errLine string

	// capture gate (welcome and key screens)
	checking bool
	findings []capture.Finding
	gateOK   bool // they have stopped sharing / chose to continue

	menu menu

	// nvim
	nvim    *NvimState
	nvimMsg string

	// server
	srvForm    *huh.Form
	srvKind    string
	srvURL     string
	srvBusy    string
	srvInfo    *ServerInfo
	svcPlan    *ServiceInfo
	svcAsk     bool
	svcStarted bool
	anonAsk    bool // the server allows sessions without a key: asking "key or no key?"
	noKey      bool // chose "No key — throwaway sessions only": the key and snapshot screens are skipped
	discord    bool // chose "Discord": the relay is saved as discord_server; no key, always throwaway
	discordURL string

	// key
	keyPhase    string // "gate" | "methods" | "paste" | "browser" | "busy" | "done"
	key         string // only while being checked; never rendered
	paste       []rune
	keyHint     string
	keyOK       bool
	loginURL    string
	loginCancel context.CancelFunc

	// share
	sharePhase string // "list" | "project" | "tree" | "add" | "auto"
	shareSel   int
	tree       *tree
	addForm    *huh.Form
	addPath    string
	autoForm   *huh.Form
	autoVal    bool
	listing    bool

	// summary
	tryBusy bool
	tryMsg  string
}

func newWizard(o Options, cfg *userconfig.Config, theme string) *wizard {
	w := &wizard{o: o, cfg: cfg, theme: theme, pal: newPalette(theme), width: 100, height: 40}
	w.discordURL = cfg.Discord()
	switch o.Start {
	case "share":
		w.screens = []screenID{scShare, scSummary}
	case "login":
		w.screens = []screenID{scKey, scSummary}
	default:
		w.screens = []screenID{scWelcome, scNvim, scServer, scKey, scKeep, scShare, scSummary}
	}
	if o.Detect == nil {
		w.o.Detect = capture.Detect
	}
	if o.Cwd == "" {
		w.o.Cwd, _ = os.Getwd()
	}
	return w
}

func (w *wizard) cur() screenID { return w.screens[w.idx] }

// skipped: screens left out by an earlier choice. Without a key there is nothing to enter, and
// nothing to keep (anonymous sessions are always throwaway).
func (w *wizard) skipped(s screenID) bool {
	return (w.noKey || w.discord) && (s == scKey || s == scKeep)
}

// ---- messages --------------------------------------------------------------------------------------

type captureMsg struct {
	f   []capture.Finding
	err error
}
type nvimMsg struct{ st NvimState }
type probeMsg struct {
	info *ServerInfo
	err  error
}
type serviceMsg struct{ err error }
type discordProbeMsg struct {
	url string
	err error
}
type keyMsg struct {
	who    *WhoAmI
	err    error
	source string
}
type loginReadyMsg struct{ url string }
type loginMsg struct {
	res *cliauth.Result
	err error
}
type tryMsg struct {
	text string
	err  error
}
type existingKeyMsg struct{ who *WhoAmI }

func (w *wizard) detect() tea.Cmd {
	w.checking = true
	d := w.o.Detect
	return func() tea.Msg {
		f, err := d()
		return captureMsg{f, err}
	}
}

// ---- navigation ------------------------------------------------------------------------------------

func (w *wizard) Init() tea.Cmd { return w.enter() }

// enter initialises the current screen.
func (w *wizard) enter() tea.Cmd {
	w.errLine = ""
	switch w.cur() {
	case scWelcome:
		w.gateOK = false
		return w.detect()
	case scNvim:
		w.nvim, w.nvimMsg = nil, ""
		return func() tea.Msg { return nvimMsg{ProbeNvim(context.Background())} }
	case scServer:
		w.srvBusy, w.svcAsk, w.anonAsk = "", false, false
		return w.serverForm()
	case scKey:
		w.keyPhase, w.paste, w.key = "gate", nil, ""
		w.gateOK = false
		cmds := []tea.Cmd{w.detect()}
		if k := userconfig.ReadKey(); k != "" && w.cfg.Server != "" {
			srv := w.cfg.Server
			cmds = append(cmds, func() tea.Msg {
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				who, err := CheckKey(ctx, srv, k)
				if err != nil {
					return existingKeyMsg{}
				}
				return existingKeyMsg{who}
			})
		}
		if w.srvInfo == nil && w.cfg.Server != "" {
			srv := w.cfg.Server
			cmds = append(cmds, func() tea.Msg {
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				info, err := Probe(ctx, srv)
				return probeMsg{info, err}
			})
		}
		return tea.Batch(cmds...)
	case scKeep:
		w.keepMenu()
	case scShare:
		w.sharePhase, w.shareSel = "list", 0
		w.shareMenu()
	case scSummary:
		w.tryMsg = ""
		w.menu = newMenu("Try it: push a test session (deleted right after)", "Finish")
		if (w.noKey || w.discord) && userconfig.ReadKey() == "" {
			// No key: a test push would need an anonymous session, which would use up the
			// per-address allowance the streamer needs for the real one.
			w.menu = newMenu("Finish")
		} else if w.o.Start == "login" || w.o.Start == "share" {
			w.menu = newMenu("Finish", "Try it: push a test session (deleted right after)")
		}
		if w.srvInfo == nil && w.cfg.Server != "" && userconfig.ReadKey() == "" {
			// Whether "no key" means "throwaway sessions only" depends on the server.
			srv := w.cfg.Server
			return func() tea.Msg {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				info, err := Probe(ctx, srv)
				return probeMsg{info, err}
			}
		}
	}
	return nil
}

func (w *wizard) next() tea.Cmd {
	i := w.idx + 1
	for i < len(w.screens) && w.skipped(w.screens[i]) {
		i++
	}
	if i >= len(w.screens) {
		return w.finish()
	}
	w.idx = i
	return w.enter()
}

func (w *wizard) back() tea.Cmd {
	i := w.idx - 1
	for i >= 0 && w.skipped(w.screens[i]) {
		i--
	}
	if i < 0 {
		return nil
	}
	w.idx = i
	return w.enter()
}

func (w *wizard) finish() tea.Cmd {
	w.exitMsg = "codeshow: settings saved in " + Short(userconfig.Path()) + ". In Neovim: :Codeshow start"
	if w.discord {
		w.exitMsg = "codeshow: settings saved in " + Short(userconfig.Path()) + ". In Neovim: :Codeshow discord"
	}
	return tea.Quit
}

func (w *wizard) quit() tea.Cmd {
	if w.loginCancel != nil {
		w.loginCancel()
	}
	w.key = ""
	w.exitMsg = "codeshow setup: stopped. What was already saved stays; run it again any time."
	return tea.Quit
}

func (w *wizard) save() {
	if err := userconfig.Save(w.cfg); err != nil {
		w.errLine = "could not save " + userconfig.Path() + ": " + err.Error()
	}
}

// ---- update ----------------------------------------------------------------------------------------

func (w *wizard) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		w.width, w.height = m.Width, m.Height
		if w.tree != nil {
			w.tree.height = max(5, m.Height-12)
		}
		return w, nil
	case tea.KeyMsg:
		if m.Type == tea.KeyCtrlC {
			return w, w.quit()
		}
	case captureMsg:
		w.checking = false
		w.findings = m.f
		w.gateMenu()
		return w, nil
	}
	var cmd tea.Cmd
	switch w.cur() {
	case scWelcome:
		cmd = w.updateWelcome(msg)
	case scNvim:
		cmd = w.updateNvim(msg)
	case scServer:
		cmd = w.updateServer(msg)
	case scKey:
		cmd = w.updateKey(msg)
	case scKeep:
		cmd = w.updateKeep(msg)
	case scShare:
		cmd = w.updateShare(msg)
	case scSummary:
		cmd = w.updateSummary(msg)
	}
	return w, cmd
}

func isKey(msg tea.Msg, keys ...string) bool {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return false
	}
	for _, s := range keys {
		if k.String() == s {
			return true
		}
	}
	return false
}

// gate: the screen-sharing check before anything key-related.

func (w *wizard) activeFindings() []capture.Finding {
	var out []capture.Finding
	for _, f := range w.findings {
		if f.Active {
			out = append(out, f)
		}
	}
	return out
}

func (w *wizard) gateMenu() {
	if len(w.activeFindings()) > 0 && !w.gateOK {
		w.menu = newMenu("I've stopped sharing: check again", "Continue anyway", "Quit")
		return
	}
	switch w.cur() {
	case scWelcome:
		w.menu = newMenu("Continue", "Quit")
	case scKey:
		w.keyMethods()
	}
}

// updateGate handles the red-warning menu. Returns true when it consumed the message.
func (w *wizard) updateGate(msg tea.Msg) (bool, tea.Cmd) {
	if w.checking || len(w.activeFindings()) == 0 || w.gateOK {
		return false, nil
	}
	switch w.menu.update(msg) {
	case 0:
		return true, w.detect()
	case 1:
		w.gateOK = true
		w.gateMenu()
		return true, nil
	case 2:
		return true, w.quit()
	}
	return true, nil
}

func (w *wizard) updateWelcome(msg tea.Msg) tea.Cmd {
	if w.checking {
		return nil
	}
	if done, cmd := w.updateGate(msg); done {
		return cmd
	}
	switch w.menu.update(msg) {
	case 0:
		return w.next()
	case 1:
		return w.quit()
	}
	return nil
}

// ---- nvim ----------------------------------------------------------------------------------------

func (w *wizard) updateNvim(msg tea.Msg) tea.Cmd {
	if m, ok := msg.(nvimMsg); ok {
		st := m.st
		w.nvim = &st
		if !st.Loaded && st.Nvim != "" && st.SiteDir != "" && st.Manager == "" && !st.Added {
			w.menu = newMenu("Add the line ("+backupLabel(&st)+")", "Skip: I'll set it up myself")
		} else {
			w.menu = newMenu("Continue")
		}
		return nil
	}
	if w.nvim == nil {
		return nil
	}
	if isKey(msg, "esc") {
		return w.back()
	}
	choice := w.menu.update(msg)
	if choice < 0 {
		return nil
	}
	if len(w.menu.items) == 2 && choice == 0 {
		backup, err := AddHook(w.nvim)
		if err != nil {
			w.nvimMsg = "Not changed: " + err.Error()
			w.menu = newMenu("Continue")
			return nil
		}
		w.nvimMsg = "Added the line to " + Short(w.nvim.InitFile) + "."
		if backup != "" {
			w.nvimMsg += " Backup: " + backup
		}
		w.nvim = nil
		return func() tea.Msg { return nvimMsg{ProbeNvim(context.Background())} }
	}
	return w.next()
}

func backupLabel(st *NvimState) string {
	if st.InitExists {
		return "a backup of " + filepath.Base(st.InitFile) + " is kept"
	}
	return "creates " + filepath.Base(st.InitFile)
}

// ---- server --------------------------------------------------------------------------------------

func (w *wizard) serverForm() tea.Cmd {
	opts := []huh.Option[string]{}
	if w.cfg.Server != "" {
		opts = append(opts, huh.NewOption("Keep "+w.cfg.Server, "keep"))
	}
	opts = append(opts,
		// One choice for any address: setup asks the server what it is (/site.json) and offers browser
		// sign-in when it is a hosted one. Two choices ("hosted" / "your own") made streamers who
		// were handed an address and a key pick the wrong one (owner's test, 2026-12-15).
		huh.NewOption("Use a server address (someone gave you one, or you run your own)", "own"),
		huh.NewOption("Run one on this computer (only you can open the links)", "local"),
		huh.NewOption("Discord — show your code in a Discord Activity (sign in with Discord; always throwaway)", "discord"))
	w.srvKind = opts[0].Value
	w.srvURL = w.cfg.Server
	if w.discord {
		w.srvKind = "discord"
	}
	w.srvForm = huh.NewForm(
		huh.NewGroup(huh.NewSelect[string]().Title("Where is your server?").
			Description("It serves the code to your viewers.").Options(opts...).Value(&w.srvKind)),
		huh.NewGroup(huh.NewInput().Title("Server address").Placeholder("https://codeshow.example.com").
			Value(&w.srvURL).Validate(func(s string) error { _, err := NormalizeURL(s); return err })).
			WithHideFunc(func() bool { return w.srvKind == "keep" || w.srvKind == "local" || w.srvKind == "discord" }),
		huh.NewGroup(huh.NewInput().Title("Discord relay address").
			Description("The codeshow server that runs the Discord Activity (its operator gives you this).").
			Placeholder("https://codeshow.example.com").
			Value(&w.discordURL).Validate(func(s string) error { _, err := NormalizeURL(s); return err })).
			WithHideFunc(func() bool { return w.srvKind != "discord" }),
	).WithTheme(HuhTheme()).WithShowHelp(true).WithWidth(min(w.width, 90))
	return w.srvForm.Init()
}

func (w *wizard) probe(u string) tea.Cmd {
	w.srvBusy = "Checking " + u + " …"
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		info, err := Probe(ctx, u)
		return probeMsg{info, err}
	}
}

func (w *wizard) updateServer(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case discordProbeMsg:
		w.srvBusy = ""
		if m.err != nil {
			w.errLine = m.err.Error()
			return w.serverForm()
		}
		w.discord, w.noKey = true, false
		if w.cfg.DiscordServer != m.url {
			w.cfg.DiscordServer = m.url
			w.save()
		}
		w.flash = "✓ " + m.url + " runs the codeshow Discord Activity. In Neovim, :Codeshow discord signs you in with Discord (first time) and goes live."
		return w.next()
	case probeMsg:
		w.srvBusy = ""
		if m.err != nil {
			w.errLine = m.err.Error()
			return w.serverForm()
		}
		w.srvInfo = m.info
		if w.cfg.Server != m.info.URL {
			w.cfg.Server = m.info.URL
			w.save()
		}
		w.flash = fmt.Sprintf("✓ %s is a codeshow server (%s mode, version %s)", m.info.URL, m.info.Mode, m.info.Version)
		if m.info.Anonymous() {
			w.anonAsk = true
			w.menu = newMenu(withKeyLabel, noKeyLabel)
			if w.noKey && userconfig.ReadKey() == "" {
				w.menu.cur = 1
			}
			return nil
		}
		w.noKey = false
		return w.next()
	case serviceMsg:
		w.srvBusy = ""
		if m.err != nil {
			w.errLine = m.err.Error()
			return w.serverForm()
		}
		w.svcStarted = true
		return w.probe(LocalURL)
	}
	if w.srvBusy != "" {
		return nil
	}
	if w.anonAsk {
		if isKey(msg, "esc") {
			w.anonAsk = false
			return w.serverForm()
		}
		switch w.menu.update(msg) {
		case 0:
			w.anonAsk, w.noKey = false, false
			return w.next()
		case 1:
			w.anonAsk, w.noKey = false, true
			// Anonymous sessions are always throwaway. Recording it keeps config.toml truthful,
			// and a key that is (or later gets) configured streams throwaway sessions too, so
			// "throwaway sessions only" holds until setup is run again and says otherwise.
			w.cfg.KeepSnapshot = userconfig.Bool(false)
			w.save()
			w.flash = "✓ No key: every session is a throwaway session, deleted from " + w.cfg.Server +
				" when you stop. No key is stored; config.toml records the server."
			return w.next()
		}
		return nil
	}
	if w.svcAsk {
		switch w.menu.update(msg) {
		case 0:
			w.svcAsk = false
			w.srvBusy = "Installing and starting the service …"
			plan := w.svcPlan
			return func() tea.Msg {
				return serviceMsg{InstallService(context.Background(), plan)}
			}
		case 1:
			w.svcAsk = false
			return w.serverForm()
		}
		return nil
	}
	if isKey(msg, "esc") {
		return w.back()
	}
	fm, cmd := w.srvForm.Update(msg)
	w.srvForm = fm.(*huh.Form)
	switch w.srvForm.State {
	case huh.StateAborted:
		return w.quit()
	case huh.StateCompleted:
		w.errLine = ""
		w.discord = false
		switch w.srvKind {
		case "discord":
			u, _ := NormalizeURL(w.discordURL)
			w.srvBusy = "Checking " + u + " …"
			return func() tea.Msg {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, err := ProbeDiscord(ctx, u)
				return discordProbeMsg{u, err}
			}
		case "keep":
			return w.probe(w.cfg.Server)
		case "local":
			// Already running here (perhaps set up before)? Use it.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := Probe(ctx, LocalURL); err == nil {
				return w.probe(LocalURL)
			}
			plan, err := PlanService()
			if err != nil {
				w.errLine = err.Error()
				return w.serverForm()
			}
			w.svcPlan, w.svcAsk = plan, true
			w.menu = newMenu("Install and start it", "Back")
			return nil
		default:
			u, _ := NormalizeURL(w.srvURL)
			return w.probe(u)
		}
	}
	return cmd
}

// ---- key -----------------------------------------------------------------------------------------

func (w *wizard) keyMethods() {
	w.keyPhase = "methods"
	var items []string
	if w.keyOK && w.keyHint != "" {
		items = append(items, "Keep the current key ("+w.keyHint+")")
	}
	if w.srvInfo != nil && w.srvInfo.CLILogin {
		items = append(items, "Sign in with your browser (recommended)")
	}
	if w.svcStarted {
		items = append(items, "Use the key of the server on this computer")
	}
	items = append(items, "Paste the key (nothing is shown while you paste)", "Read it from the clipboard (the clipboard is cleared after)", "Skip for now")
	w.menu = newMenu(items...)
}

func (w *wizard) checkKey(key, source string) tea.Cmd {
	w.keyPhase = "busy"
	w.key = key
	srv := w.cfg.Server
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		who, err := CheckKey(ctx, srv, key)
		if err == nil && source == "checked" {
			// Pasted: the key is usually still in the clipboard, one stray paste away from
			// the stream. Clear it if (and only if) it still holds exactly this key.
			if s, rerr := ReadClipboard(); rerr == nil && s == key {
				if how, cerr := ClearClipboard(); cerr == nil {
					source = "checked (it was still in your clipboard, which was cleared with " + how + ")"
				} else {
					source = "checked (it is still in your clipboard: CLEAR YOUR CLIPBOARD, copy something else)"
				}
			}
		}
		return keyMsg{who: who, err: err, source: source}
	}
}

func (w *wizard) updateKey(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case existingKeyMsg:
		if m.who != nil {
			w.keyOK, w.keyHint = true, userconfig.KeyHint(m.who.Prefix)
			if w.keyPhase == "methods" {
				w.keyMethods()
			}
		}
		return nil
	case probeMsg:
		if m.err == nil {
			w.srvInfo = m.info
			if w.keyPhase == "methods" {
				w.keyMethods()
			}
		}
		return nil
	case keyMsg:
		key := w.key
		w.key = ""
		if m.err != nil {
			w.errLine = m.err.Error()
			w.keyMethods()
			return nil
		}
		if err := userconfig.WriteKey(key); err != nil {
			w.errLine = "could not save the key: " + err.Error()
			w.keyMethods()
			return nil
		}
		w.keyOK, w.keyHint = true, userconfig.KeyHint(m.who.Prefix)
		w.flash = fmt.Sprintf("✓ Key %s %s and saved in %s (only you can read it).", w.keyHint, m.source, Short(userconfig.KeyFile()))
		w.keyPhase = "done"
		w.menu = newMenu("Continue")
		return nil
	case loginReadyMsg:
		w.loginURL = m.url
		return nil
	case loginMsg:
		w.loginCancel = nil
		if m.err != nil {
			w.errLine = m.err.Error()
			w.keyMethods()
			return nil
		}
		return w.checkKey(m.res.Key, "created by signing in with your browser,")
	}
	if w.checking {
		return nil
	}
	if done, cmd := w.updateGate(msg); done {
		return cmd
	}
	switch w.keyPhase {
	case "paste":
		k, ok := msg.(tea.KeyMsg)
		if !ok {
			return nil
		}
		switch k.Type {
		case tea.KeyEsc:
			w.paste = nil
			w.keyMethods()
		case tea.KeyEnter:
			s := strings.TrimSpace(string(w.paste))
			w.paste = nil
			if !LooksLikeKey(s) {
				w.errLine = "That does not look like a codeshow key (they start with cs_live_). Nothing was sent."
				w.keyMethods()
				return nil
			}
			return w.checkKey(s, "checked")
		case tea.KeyBackspace:
			if len(w.paste) > 0 {
				w.paste = w.paste[:len(w.paste)-1]
			}
		case tea.KeyRunes, tea.KeySpace:
			if len(w.paste) < 400 {
				w.paste = append(w.paste, k.Runes...)
			}
		}
		return nil
	case "browser":
		if isKey(msg, "esc") && w.loginCancel != nil {
			w.loginCancel()
		}
		return nil
	case "busy":
		return nil
	case "done":
		if isKey(msg, "esc") {
			return w.back()
		}
		if w.menu.update(msg) == 0 {
			return w.next()
		}
		return nil
	}
	if isKey(msg, "esc") {
		return w.back()
	}
	choice := w.menu.update(msg)
	if choice < 0 {
		return nil
	}
	w.errLine = ""
	label := w.menu.items[choice]
	switch {
	case strings.HasPrefix(label, "Keep"):
		w.flash = "✓ Keeping key " + w.keyHint
		return w.next()
	case strings.HasPrefix(label, "Sign in"):
		w.keyPhase, w.loginURL = "browser", ""
		ctx, cancel := context.WithCancel(context.Background())
		w.loginCancel = cancel
		srv, send := w.cfg.Server+"/", w.send
		return func() tea.Msg {
			res, err := cliauth.Login(ctx, cliauth.Options{Server: srv, Ready: func(u string) {
				if send != nil {
					send(loginReadyMsg{u})
				}
			}})
			if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
				err = errors.New("sign-in cancelled")
			}
			return loginMsg{res, err}
		}
	case strings.HasPrefix(label, "Use the key of the server"):
		k, err := TakeInitialKey(w.svcPlan)
		if err != nil {
			w.errLine = err.Error()
			return nil
		}
		return w.checkKey(k, "taken from the new server,")
	case strings.HasPrefix(label, "Paste"):
		w.keyPhase, w.paste = "paste", nil
	case strings.HasPrefix(label, "Read it from the clipboard"):
		s, err := ReadClipboard()
		if err != nil {
			w.errLine = "could not read the clipboard: " + err.Error()
			return nil
		}
		if !LooksLikeKey(s) {
			w.errLine = "The clipboard does not hold a codeshow key (cs_live_…); it was left as it is."
			return nil
		}
		how, cerr := ClearClipboard()
		src := "read from the clipboard (the clipboard was cleared with " + how + "),"
		if cerr != nil {
			src = "read from the clipboard (CLEAR YOUR CLIPBOARD: " + cerr.Error() + "),"
		}
		return w.checkKey(s, src)
	case strings.HasPrefix(label, "Skip"):
		return w.next()
	}
	return nil
}

// ---- keep a snapshot? ----------------------------------------------------------------------------

const (
	withKeyLabel = "Use a key (sessions can be kept as snapshots)"
	noKeyLabel   = "No key — throwaway sessions only (deleted when you stop; nothing is kept)"
	keepYesLabel = "Yes: when I stop, the session becomes a frozen snapshot whose link keeps working"
	keepNoLabel  = "No: always throwaway (deleted from the server when I stop; nothing is kept)"
)

func (w *wizard) keepMenu() {
	w.menu = newMenu(keepYesLabel, keepNoLabel)
	if !w.cfg.Keep() {
		w.menu.cur = 1
	}
}

func (w *wizard) updateKeep(msg tea.Msg) tea.Cmd {
	if isKey(msg, "esc") {
		return w.back()
	}
	choice := w.menu.update(msg)
	if choice < 0 {
		return nil
	}
	keep := choice == 0
	if w.cfg.KeepSnapshot == nil || *w.cfg.KeepSnapshot != keep {
		w.cfg.KeepSnapshot = userconfig.Bool(keep)
		w.save()
	}
	w.flash = "✓ " + keepText(keep)
	return w.next()
}

// keepText is the one-line description of the global keep_snapshot.
func keepText(keep bool) string {
	if keep {
		return "Keep a snapshot after the stream: yes (a frozen snapshot link when you stop)"
	}
	return "Keep a snapshot after the stream: no (always throwaway: deleted when you stop)"
}

// projectKeepText describes a project's effective keep_snapshot and where it comes from.
func projectKeepText(c *userconfig.Config, p *userconfig.Project) string {
	switch {
	case p.KeepSnapshot == nil && c.Keep():
		return "keeps a snapshot (the global setting)"
	case p.KeepSnapshot == nil:
		return "throwaway (the global setting)"
	case *p.KeepSnapshot:
		return "keeps a snapshot (this project's own setting)"
	default:
		return "throwaway (this project's own setting)"
	}
}

func keepWord(keep bool) string {
	if keep {
		return "keep a snapshot"
	}
	return "throwaway"
}

// ---- share -------------------------------------------------------------------------------------

func (w *wizard) currentProject() string {
	root := userconfig.GitRoot(w.o.Cwd)
	if root == "" || userconfig.UnsafeRoot(root) != "" {
		return ""
	}
	for _, p := range w.cfg.Projects {
		if userconfig.SamePath(p.Path, root) {
			return ""
		}
	}
	return root
}

func (w *wizard) shareMenu() {
	var items []string
	for _, p := range w.cfg.Projects {
		items = append(items, projectLine(&p))
	}
	if cp := w.currentProject(); cp != "" {
		items = append(items, "+ Add this project ("+cp+")")
	}
	items = append(items, "+ Add another project folder…", "Continue")
	w.menu = newMenu(items...)
	if w.shareSel < len(items) {
		w.menu.cur = w.shareSel
	}
}

func projectLine(p *userconfig.Project) string {
	what := "everything (except secrets and .gitignored files)"
	switch {
	case len(p.Only) > 0:
		what = "only " + listNames(p.Only)
	case len(p.Exclude) > 0:
		what = "everything except " + listNames(p.Exclude)
	}
	auto := ""
	if p.AutoStart {
		auto = " · auto-start when live"
	}
	if p.KeepSnapshot != nil {
		if *p.KeepSnapshot {
			auto += " · keeps a snapshot"
		} else {
			auto += " · throwaway"
		}
	}
	return Short(p.Path) + " — " + what + auto
}

// listNames is "src/, docs/api.md and 3 more" for the project lines.
func listNames(paths []string) string {
	const show = 3
	var names []string
	for i, p := range paths {
		if i == show {
			names = append(names, fmt.Sprintf("%d more", len(paths)-show))
			break
		}
		names = append(names, p)
	}
	if len(names) == 1 {
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

func (w *wizard) openTree(i int) tea.Cmd {
	p := w.cfg.Projects[i]
	w.listing = true
	w.shareSel = i
	return func() tea.Msg {
		entries, err := ListProject(p.Path)
		return listMsg{i, entries, err}
	}
}

type listMsg struct {
	i       int
	entries []Entry
	err     error
}

func (w *wizard) addProject(root string) (int, error) {
	abs, err := filepath.Abs(userconfig.ExpandHome(strings.TrimSpace(root)))
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return 0, fmt.Errorf("%s is not a folder", abs)
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		abs = r
	}
	if g := userconfig.GitRoot(abs); g != "" {
		abs = g
	}
	if why := userconfig.UnsafeRoot(abs); why != "" {
		return 0, fmt.Errorf("refusing %s: %s", abs, why)
	}
	w.cfg.AddProject(abs)
	w.save()
	for i, p := range w.cfg.Projects {
		if userconfig.SamePath(p.Path, abs) {
			return i, nil
		}
	}
	return len(w.cfg.Projects) - 1, nil
}

func (w *wizard) autoStartForm(i int) tea.Cmd {
	w.sharePhase = "auto"
	w.shareSel = i
	w.autoVal = w.cfg.Projects[i].AutoStart
	w.autoForm = huh.NewForm(huh.NewGroup(huh.NewConfirm().
		Title("Start sharing automatically when I go live?").
		Description("When screen capture starts (OBS, a screen recorder, Zoom sharing…) while Neovim is in\n" +
			w.cfg.Projects[i].Path + ", sharing starts. It never stops by itself mid-stream:\n" +
			":Codeshow stop, or the capture ending, stops it.").
		Affirmative("Yes").Negative("No").Value(&w.autoVal))).WithTheme(HuhTheme()).WithShowHelp(true)
	return w.autoForm.Init()
}

// projectMenu is the menu for one project of the list (w.shareSel).
func (w *wizard) projectMenu() {
	w.sharePhase = "project"
	p := &w.cfg.Projects[w.shareSel]
	auto := "off → turn on"
	if p.AutoStart {
		auto = "on → turn off"
	}
	keep := "as the global setting: " + keepWord(w.cfg.Keep())
	if p.KeepSnapshot != nil {
		keep = "this project: " + keepWord(*p.KeepSnapshot)
	}
	w.menu = newMenu("Choose files and folders", "Start automatically when I go live ("+auto+")",
		"Keep a snapshot after the stream? ("+keep+")", "Remove from the list (its files stop being shared)", "Back")
}

// projectKeepMenu: this project's keep_snapshot (use the global setting / keep / throwaway).
func (w *wizard) projectKeepMenu() {
	w.sharePhase = "keep"
	p := &w.cfg.Projects[w.shareSel]
	w.menu = newMenu("Use the global setting (now: "+keepWord(w.cfg.Keep())+")",
		"Keep a snapshot: a frozen snapshot link when I stop",
		"Throwaway: deleted from the server when I stop; nothing is kept")
	switch {
	case p.KeepSnapshot == nil:
		w.menu.cur = 0
	case *p.KeepSnapshot:
		w.menu.cur = 1
	default:
		w.menu.cur = 2
	}
}

func (w *wizard) updateShare(msg tea.Msg) tea.Cmd {
	if m, ok := msg.(listMsg); ok {
		w.listing = false
		if m.err != nil {
			w.errLine = m.err.Error()
			return nil
		}
		w.tree = newTree(w.cfg.Projects[m.i].Path, m.entries, &w.cfg.Projects[m.i], w.pal)
		w.tree.height = max(5, w.height-12)
		w.sharePhase = "tree"
		return nil
	}
	if w.listing {
		return nil
	}
	switch w.sharePhase {
	case "tree":
		w.tree.Update(msg)
		if w.tree.finished {
			i := w.shareSel
			if w.tree.saved {
				w.tree.apply(&w.cfg.Projects[i])
				w.save()
				sel, tot := counts(w.tree.root)
				w.flash = fmt.Sprintf("✓ Saved: %d of %d files in %s are shared.", sel, tot, Short(w.cfg.Projects[i].Path))
				if sf := secretFiles(w.tree.root); len(sf) > 0 {
					w.flash += fmt.Sprintf(" ⚠ %d of them look like they contain secrets (%s:%d %s…); codeshow asks before they go live.",
						len(sf), sf[0].rel, sf[0].hits[0].Line, sf[0].hits[0].Name)
				}
			}
			w.tree = nil
			if w.addPath == "just-added" {
				w.addPath = ""
				return w.autoStartForm(i)
			}
			w.sharePhase = "list"
			w.shareMenu()
		}
		return nil
	case "auto":
		if isKey(msg, "esc") {
			w.sharePhase = "list"
			w.shareMenu()
			return nil
		}
		fm, cmd := w.autoForm.Update(msg)
		w.autoForm = fm.(*huh.Form)
		if w.autoForm.State == huh.StateAborted {
			return w.quit()
		}
		if w.autoForm.State == huh.StateCompleted {
			w.cfg.Projects[w.shareSel].AutoStart = w.autoVal
			w.save()
			w.sharePhase = "list"
			w.shareMenu()
			return nil
		}
		return cmd
	case "add":
		if isKey(msg, "esc") {
			w.sharePhase = "list"
			w.shareMenu()
			return nil
		}
		fm, cmd := w.addForm.Update(msg)
		w.addForm = fm.(*huh.Form)
		if w.addForm.State == huh.StateAborted {
			return w.quit()
		}
		if w.addForm.State == huh.StateCompleted {
			i, err := w.addProject(w.addPath)
			if err != nil {
				w.errLine = err.Error()
				w.sharePhase = "list"
				w.shareMenu()
				return nil
			}
			w.addPath = "just-added"
			return w.openTree(i)
		}
		return cmd
	case "keep":
		if isKey(msg, "esc") {
			w.projectMenu()
			return nil
		}
		choice := w.menu.update(msg)
		if choice < 0 {
			return nil
		}
		p := &w.cfg.Projects[w.shareSel]
		switch choice {
		case 0:
			p.KeepSnapshot = nil
		case 1:
			p.KeepSnapshot = userconfig.Bool(true)
		case 2:
			p.KeepSnapshot = userconfig.Bool(false)
		}
		w.save()
		w.flash = "✓ " + Short(p.Path) + ": " + projectKeepText(w.cfg, p)
		w.sharePhase = "list"
		w.shareMenu()
		return nil
	case "project":
		if isKey(msg, "esc") {
			w.sharePhase = "list"
			w.shareMenu()
			return nil
		}
		switch w.menu.update(msg) {
		case 0:
			return w.openTree(w.shareSel)
		case 1:
			return w.autoStartForm(w.shareSel)
		case 2:
			w.projectKeepMenu()
		case 3:
			w.cfg.RemoveProject(w.cfg.Projects[w.shareSel].Path)
			w.save()
			w.shareSel = 0
			w.sharePhase = "list"
			w.shareMenu()
		case 4:
			w.sharePhase = "list"
			w.shareMenu()
		}
		return nil
	}
	if isKey(msg, "esc") {
		return w.back()
	}
	choice := w.menu.update(msg)
	if choice < 0 {
		return nil
	}
	w.errLine = ""
	label := w.menu.items[choice]
	switch {
	case choice < len(w.cfg.Projects):
		w.shareSel = choice
		w.projectMenu()
	case strings.HasPrefix(label, "+ Add this project"):
		i, err := w.addProject(w.currentProject())
		if err != nil {
			w.errLine = err.Error()
			return nil
		}
		w.addPath = "just-added"
		return w.openTree(i)
	case strings.HasPrefix(label, "+ Add another"):
		w.sharePhase = "add"
		w.addPath = ""
		w.addForm = huh.NewForm(huh.NewGroup(huh.NewInput().Title("Project folder").
			Description("A project folder (its git root is used). Never your home folder or a filesystem root.\n"+
				"tab completes a folder name · ↓/↑ (ctrl+n/ctrl+p) pick another match").
			Placeholder("~/src/my-project").Value(&w.addPath).
			SuggestionsFunc(func() []string { return FolderCompletions(w.addPath) }, &w.addPath).
			Validate(func(s string) error {
				abs, err := filepath.Abs(userconfig.ExpandHome(strings.TrimSpace(s)))
				if err != nil {
					return err
				}
				if st, err := os.Stat(abs); err != nil || !st.IsDir() {
					return fmt.Errorf("not a folder")
				}
				if g := userconfig.GitRoot(abs); g != "" {
					abs = g
				}
				if why := userconfig.UnsafeRoot(abs); why != "" {
					return errors.New(why)
				}
				return nil
			}))).WithTheme(HuhTheme()).WithKeyMap(FolderKeyMap()).WithShowHelp(true).WithWidth(min(w.width, 90))
		return w.addForm.Init()
	case label == "Continue":
		return w.next()
	}
	return nil
}

// ---- summary -----------------------------------------------------------------------------------

func (w *wizard) updateSummary(msg tea.Msg) tea.Cmd {
	if m, ok := msg.(probeMsg); ok {
		if m.err == nil {
			w.srvInfo = m.info
		}
		return nil
	}
	if m, ok := msg.(tryMsg); ok {
		w.tryBusy = false
		if m.err != nil {
			w.tryMsg = w.pal.danger.Render("✗ Test push failed: " + m.err.Error())
		} else {
			w.tryMsg = w.pal.ok.Render("✓ " + m.text)
		}
		w.menu = newMenu("Finish")
		return nil
	}
	if w.tryBusy {
		return nil
	}
	if isKey(msg, "esc") {
		return w.back()
	}
	choice := w.menu.update(msg)
	if choice < 0 {
		return nil
	}
	if strings.HasPrefix(w.menu.items[choice], "Try it") {
		key := userconfig.ReadKey()
		if w.cfg.Server == "" || key == "" {
			w.tryMsg = w.pal.warn.Render("Set a server and a key first.")
			return nil
		}
		w.tryBusy = true
		srv := w.cfg.Server
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			text, err := TryPush(ctx, srv, key)
			return tryMsg{text, err}
		}
	}
	return w.finish()
}
