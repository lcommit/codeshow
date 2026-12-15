package setup

import (
	"fmt"
	"strings"

	"github.com/lcommit/codeshow/internal/userconfig"
	tea "github.com/charmbracelet/bubbletea"
)

// menu is a vertical list of choices (↑/↓ or j/k, enter; or the item's number).
type menu struct {
	items []string
	cur   int
}

func newMenu(items ...string) menu { return menu{items: items} }

// update returns the chosen index, or -1.
func (m *menu) update(msg tea.Msg) int {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return -1
	}
	switch s := k.String(); s {
	case "up", "k", "shift+tab":
		if m.cur > 0 {
			m.cur--
		}
	case "down", "j", "tab":
		if m.cur < len(m.items)-1 {
			m.cur++
		}
	case "enter":
		return m.cur
	default:
		if len(s) == 1 && s[0] >= '1' && s[0] <= '9' && int(s[0]-'1') < len(m.items) {
			m.cur = int(s[0] - '1')
			return m.cur
		}
	}
	return -1
}

func (m menu) view(p palette) string {
	var b strings.Builder
	for i, it := range m.items {
		if i == m.cur {
			b.WriteString(p.sel.Render(fmt.Sprintf(" › %d. %s ", i+1, it)))
		} else {
			b.WriteString(fmt.Sprintf("   %d. %s", i+1, it))
		}
		b.WriteString("\n")
	}
	return b.String()
}

const welcomeText = `# codeshow setup

codeshow lets the people watching your stream **browse the code you have open in Neovim**:
read-only, in their browser, following your cursor. When you stop, the session becomes a
frozen snapshot whose link keeps working, or, if you choose throwaway sessions, is deleted.

About a minute: **Neovim**, your **server**, your **key**, and **what to share**. Run
` + "`codeshow setup`" + ` again any time to change something (` + "`codeshow share`" + ` for projects,
` + "`codeshow login`" + ` for the key).`

const cautionText = "Screen-sharing caution: if you are live, recording or sharing your screen, stop before you go on.\n" +
	"Setup handles your access key. It is never displayed, but your screen should not be on air while you set up."

func (w *wizard) captureBox() string {
	if w.checking {
		return w.pal.mut.Render("Checking whether your screen is being captured …")
	}
	act := w.activeFindings()
	if len(act) > 0 && !w.gateOK {
		var b strings.Builder
		b.WriteString(w.pal.danger.Render("⚠ YOUR SCREEN MAY BE ON AIR") + "\n")
		for _, f := range act {
			b.WriteString("  • " + f.What + "\n")
		}
		b.WriteString("\nStop streaming, recording or sharing before you continue.\n")
		b.WriteString("Setup handles your access key; it is never displayed, but don't do this on air.")
		return w.pal.redBox.Width(min(w.width-2, 96)).Render(b.String())
	}
	text := "⚠ " + cautionText
	var weak []string
	for _, f := range w.findings {
		if !f.Active {
			weak = append(weak, f.What)
		}
	}
	if len(weak) > 0 {
		text += "\n\nAlso noticed: " + strings.Join(weak, "; ") + "."
	}
	if len(act) > 0 {
		text += "\n\nStill detected (you chose to continue): " + act[0].What + "."
	}
	return w.pal.box.Width(min(w.width-2, 96)).Render(w.pal.warn.Render(text))
}

// wrapWidth is the width long messages wrap at (they would be cut at the edge otherwise).
func (w *wizard) wrapWidth() int {
	if w.width <= 0 {
		return 96
	}
	return min(w.width-2, 96)
}

func (w *wizard) View() string {
	var b strings.Builder
	steps := map[screenID]string{scWelcome: "Welcome", scNvim: "Neovim", scServer: "Server", scKey: "Key", scKeep: "Snapshots", scShare: "What to share", scSummary: "Done"}
	var crumbs []string
	for i, s := range w.screens {
		if w.skipped(s) {
			continue
		}
		name := steps[s]
		if i == w.idx {
			name = w.pal.title.Render(name)
		} else {
			name = w.pal.mut.Render(name)
		}
		crumbs = append(crumbs, name)
	}
	b.WriteString(w.pal.title.Render("codeshow") + "  " + strings.Join(crumbs, w.pal.mut.Render(" › ")) + "\n\n")
	if w.flash != "" && w.cur() != scWelcome {
		b.WriteString(w.pal.ok.Width(w.wrapWidth()).Render(w.flash) + "\n\n")
	}
	switch w.cur() {
	case scWelcome:
		b.WriteString(Prose(w.pal, welcomeText, w.width) + "\n\n")
		b.WriteString(w.captureBox() + "\n\n")
		if !w.checking {
			b.WriteString(w.menu.view(w.pal))
		}
	case scNvim:
		b.WriteString(w.viewNvim())
	case scServer:
		b.WriteString(w.viewServer())
	case scKey:
		b.WriteString(w.viewKey())
	case scKeep:
		b.WriteString(w.viewKeep())
	case scShare:
		b.WriteString(w.viewShare())
	case scSummary:
		b.WriteString(Prose(w.pal, w.summaryText(), w.width) + "\n\n")
		if w.tryBusy {
			b.WriteString(w.pal.mut.Render("Pushing a test session …") + "\n")
		} else {
			if w.tryMsg != "" {
				b.WriteString(w.tryMsg + "\n\n")
			}
			b.WriteString(w.menu.view(w.pal))
		}
	}
	if w.errLine != "" {
		b.WriteString("\n" + w.pal.danger.Render("✗ "+w.errLine) + "\n")
	}
	b.WriteString("\n" + w.pal.mut.Render("enter choose · esc back · ctrl+c quit"))
	return b.String()
}

func (w *wizard) viewNvim() string {
	var b strings.Builder
	b.WriteString(w.pal.title.Render("Hook codeshow into Neovim") + "\n\n")
	if w.nvimMsg != "" {
		b.WriteString(w.pal.ok.Width(w.wrapWidth()).Render(w.nvimMsg) + "\n\n")
	}
	st := w.nvim
	if st == nil {
		b.WriteString(w.pal.mut.Render("Starting Neovim in the background with your config to see whether it loads codeshow …") + "\n")
		return b.String()
	}
	switch {
	case st.Nvim == "":
		b.WriteString(w.pal.warn.Render("Neovim (nvim) is not on your PATH.") + " Install Neovim 0.10 or newer, then run `codeshow setup` again.\n\n")
	case st.Loaded:
		from := st.LoadedFrom
		if from == "" {
			from = "your plugin manager"
		}
		b.WriteString(w.pal.ok.Render("✓ Neovim loads codeshow") + w.pal.mut.Render(" ("+Short(from)+")") + "\n")
		b.WriteString(fmt.Sprintf("  config: %s\n\n", Short(st.ConfigDir)))
	case st.ProbeErr != "":
		b.WriteString(w.pal.warn.Render("Could not check: "+st.ProbeErr) + "\n\n")
	case st.Manager != "":
		b.WriteString(fmt.Sprintf("Your Neovim config uses %s, so setup leaves it alone.\n", w.pal.key.Render(st.Manager)))
		if st.SiteDir != "" {
			b.WriteString("Add codeshow to it, for example with lazy.nvim:\n\n")
			b.WriteString(w.pal.key.Render(fmt.Sprintf("  { dir = %q, lazy = false },", st.PluginDir())) + "\n\n")
		} else {
			b.WriteString("Add the codeshow plugin there (see :help codeshow-install).\n\n")
		}
	case st.SiteDir == "":
		b.WriteString(w.pal.warn.Render("Neovim does not load codeshow, and its plugin files were not found next to this program.") + "\n")
		b.WriteString("If you installed the plugin with a plugin manager, add it there; see :help codeshow-install.\n\n")
	case st.Added:
		b.WriteString(w.pal.warn.Render("The codeshow line is already in "+Short(st.InitFile)+", but Neovim still does not load codeshow.") + "\n")
		b.WriteString("Something later in your config may reset 'packpath'. Look at that file.\n\n")
	default:
		b.WriteString("Neovim does not load codeshow yet. The plugin is installed in\n  " + Short(st.PluginDir()) + "\n")
		b.WriteString("which is not on Neovim's 'packpath'. Setup can add this ONE line to the top of your config:\n\n")
		b.WriteString(w.diffView(Diff(st)) + "\n")
	}
	b.WriteString(w.menu.view(w.pal))
	return b.String()
}

func (w *wizard) diffView(d string) string {
	var out []string
	for _, l := range strings.Split(strings.TrimRight(d, "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"), strings.HasPrefix(l, "@@"):
			out = append(out, w.pal.mut.Render(l))
		case strings.HasPrefix(l, "+"):
			out = append(out, w.pal.ok.Render(l))
		default:
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func (w *wizard) viewServer() string {
	var b strings.Builder
	if w.srvBusy != "" {
		b.WriteString(w.pal.mut.Render(w.srvBusy) + "\n")
		return b.String()
	}
	if w.anonAsk {
		b.WriteString(w.pal.title.Render("Stream with a key, or without one?") + "\n\n")
		b.WriteString(w.cfg.Server + " allows throwaway sessions without a key: no account, no sign-up.\n")
		b.WriteString("A throwaway session is live while you stream and deleted from the server when you stop\n")
		b.WriteString("(or after a while without changes); no snapshot link is kept. The server sets tighter limits\n")
		b.WriteString("for them (project size, one session at a time).\n\n")
		b.WriteString(w.menu.view(w.pal))
		return b.String()
	}
	if w.svcAsk {
		p := w.svcPlan
		b.WriteString(w.pal.title.Render("Run a codeshow server on this computer") + "\n\n")
		b.WriteString(fmt.Sprintf("This installs a %s user service that runs\n  codeshow serve --listen 127.0.0.1:7773\n", p.Kind))
		b.WriteString(fmt.Sprintf("  service: %s\n  data:    %s\n\n", p.File, p.DataDir))
		b.WriteString(w.pal.warn.Render("It listens on this computer only: viewers elsewhere cannot open the links until you put\nit behind a public address (see docs/SELF-HOSTING.md).") + "\n\n")
		b.WriteString(w.menu.view(w.pal))
		return b.String()
	}
	if w.srvForm != nil {
		b.WriteString(w.srvForm.View())
	}
	return b.String()
}

func (w *wizard) viewKey() string {
	var b strings.Builder
	b.WriteString(w.pal.title.Render("Your access key") + "\n\n")
	b.WriteString(w.captureBox() + "\n\n")
	if w.checking || (len(w.activeFindings()) > 0 && !w.gateOK) {
		if !w.checking {
			b.WriteString(w.menu.view(w.pal))
		}
		return b.String()
	}
	switch w.keyPhase {
	case "paste":
		b.WriteString("Paste your key and press Enter.\n")
		b.WriteString(w.pal.mut.Render("Nothing is shown while you paste or type: no characters, no dots. Esc to go back.") + "\n")
	case "browser":
		b.WriteString("Waiting for your browser …\n\n")
		b.WriteString("Approve " + w.pal.key.Render("\"Create a key for codeshow\"") + " there (sign in first if asked).\n")
		b.WriteString(w.pal.mut.Render("The key comes straight back to this program; it is never shown, in the browser or here.") + "\n")
		if w.loginURL != "" {
			b.WriteString("\n" + w.pal.mut.Render("If no browser opened, open this address yourself:") + "\n" + w.loginURL + "\n")
		}
		b.WriteString("\n" + w.pal.mut.Render("Esc to cancel.") + "\n")
	case "busy":
		b.WriteString(w.pal.mut.Render("Checking the key with "+w.cfg.Server+" …") + "\n")
	case "done":
		b.WriteString(w.menu.view(w.pal))
	default:
		server := w.cfg.Server
		if server == "" {
			server = "(no server set)"
		}
		b.WriteString("Server: " + server + "\n")
		b.WriteString(w.pal.mut.Render("The key is saved in "+Short(userconfig.KeyFile())+" (readable only by you). Never in the config file.") + "\n\n")
		b.WriteString(w.menu.view(w.pal))
	}
	return b.String()
}

func (w *wizard) viewKeep() string {
	var b strings.Builder
	b.WriteString(w.pal.title.Render("Keep a snapshot after the stream?") + "\n\n")
	b.WriteString("Yes: when you stop (:Codeshow stop), the session is frozen into a snapshot whose link keeps\n")
	b.WriteString("working, so viewers can come back to the code later.\n")
	b.WriteString("No: every session is throwaway: live during the stream, deleted from the server when you\n")
	b.WriteString("stop. Nothing is kept. (:Codeshow start --throwaway does this for one session.)\n\n")
	b.WriteString(w.pal.mut.Render("Now: "+keepWord(w.cfg.Keep())+". A project can differ: \"What to share\" → the project.") + "\n\n")
	b.WriteString(w.menu.view(w.pal))
	return b.String()
}

func (w *wizard) viewShare() string {
	var b strings.Builder
	if w.listing {
		return w.pal.mut.Render("Listing files (git ls-files) …") + "\n"
	}
	switch w.sharePhase {
	case "tree":
		return w.tree.View() + "\n"
	case "auto":
		return w.autoForm.View()
	case "add":
		return w.addForm.View()
	case "keep":
		p := &w.cfg.Projects[w.shareSel]
		b.WriteString(w.pal.title.Render("Keep a snapshot after the stream? ("+Short(p.Path)+")") + "\n\n")
		b.WriteString("Sessions started in this project. Now: " + projectKeepText(w.cfg, p) + ".\n\n")
		b.WriteString(w.menu.view(w.pal))
		return b.String()
	}
	b.WriteString(w.pal.title.Render("What to share") + "\n\n")
	b.WriteString("Projects you share. A project's own secrets (.env*, keys, …) and .gitignored files never\n")
	b.WriteString("leave your computer, whatever you pick. Your home folder and filesystem roots are refused.\n\n")
	if w.sharePhase == "project" {
		b.WriteString(w.pal.key.Render(Short(w.cfg.Projects[w.shareSel].Path)) + "\n\n")
	} else if len(w.cfg.Projects) == 0 {
		b.WriteString(w.pal.mut.Render("No projects yet. Without one, :Codeshow start shares the git project you are in.") + "\n\n")
	}
	b.WriteString(w.menu.view(w.pal))
	return b.String()
}

func (w *wizard) summaryText() string {
	var b strings.Builder
	b.WriteString("# You're set\n\n")
	server := w.cfg.Server
	if server == "" {
		server = "not set (run `codeshow setup`)"
	}
	k := userconfig.ReadKey()
	noKey := k == "" && (w.noKey || (w.srvInfo.Anonymous() && w.cfg.Server == w.srvInfo.URL))
	key := "not set (run `codeshow login`)"
	switch {
	case k != "":
		key = "`" + userconfig.KeyHint(k) + "` in `" + Short(userconfig.KeyFile()) + "`"
	case noKey:
		key = "No key — throwaway sessions only"
	}
	snap := "yes: a frozen snapshot link when you stop"
	if !w.cfg.Keep() {
		snap = "no: always throwaway (deleted when you stop)"
	}
	if w.discord {
		fmt.Fprintf(&b, "  **Discord relay**  %s\n  **Sign-in**        with Discord, the first time you run `:Codeshow discord` (saved in `%s`, 0600)\n"+
			"  **Sessions**       always throwaway: deleted when you stop, after idling, or within 24 hours\n  **Settings**       `%s`\n\n",
			w.cfg.DiscordServer, Short(userconfig.DiscordTokenFile()), Short(userconfig.Path()))
	} else {
		fmt.Fprintf(&b, "  **Server**    %s\n  **Key**       %s\n  **Snapshot**  %s\n  **Settings**  `%s`\n\n", server, key, snap, Short(userconfig.Path()))
	}
	if len(w.cfg.Projects) > 0 {
		b.WriteString("**Projects**\n")
		for _, p := range w.cfg.Projects {
			fmt.Fprintf(&b, "- `%s`: %s\n", Short(p.Path), strings.TrimPrefix(projectLine(&p), Short(p.Path)+" — "))
		}
		b.WriteString("\n")
	}
	b.WriteString("**Never shared:** .gitignored files, `.git/`, `.env*`, `*.pem`, `*.key`, `id_*`, `secrets*`, " +
		"`credentials*` and similar, files over 1 MB, binaries, symlinks, anything containing a private key, your key file.\n\n")
	b.WriteString("**In Neovim**\n")
	if w.discord || w.cfg.DiscordServer != "" {
		b.WriteString("- `:Codeshow discord`: sign in with Discord (first time) and go live; open the codeshow Activity in a voice channel and everyone there sees your code\n")
	}
	if w.discord {
		b.WriteString("- `:Codeshow status`: connected / queued changes / what is not shared\n")
		b.WriteString("- `:Codeshow stop`: end the stream; the Discord session is deleted\n")
		return b.String()
	}
	b.WriteString("- `:Codeshow start`: go live (prints and copies the viewer link)\n")
	b.WriteString("- `:Codeshow share`: share the file you are in (`:Codeshow unshare` to stop)\n")
	b.WriteString("- `:Codeshow status`: connected / queued changes / what is not shared\n")
	mixed := false
	for i := range w.cfg.Projects {
		mixed = mixed || w.cfg.KeepFor(&w.cfg.Projects[i]) != w.cfg.Keep()
	}
	switch {
	case noKey:
		b.WriteString("- `:Codeshow stop`: end the stream; the throwaway session is deleted\n")
	case mixed:
		b.WriteString("- `:Codeshow stop`: end the stream; frozen into a snapshot, or deleted if throwaway\n")
	case !w.cfg.Keep():
		b.WriteString("- `:Codeshow stop`: end the stream; the throwaway session is deleted\n")
	default:
		b.WriteString("- `:Codeshow stop`: end the stream and freeze the snapshot\n")
	}
	return b.String()
}
