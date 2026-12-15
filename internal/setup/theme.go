// Package setup is `codeshow setup` (and `codeshow share`, `codeshow login`): a Charm TUI
// (Bubble Tea + Huh + Lip Gloss; plain Lip Gloss text, no Markdown renderer) that asks a few questions,
// writes ~/.config/codeshow/config.toml and the key file, and hooks codeshow into Neovim.
package setup

import (
	"os"
	"regexp"
	"strconv"
	"strings"

	_ "github.com/lcommit/codeshow/internal/termguard" // before bubbletea: no terminal queries
	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// Theme decides dark or light WITHOUT asking the terminal. Lip Gloss's adaptive colours
// (and Markdown renderers' "auto" styles) send an OSC 11 background query; some terminals (Ghostty) answer
// in a way that ends up as typed text in an input field. So: an explicit choice (flag, then
// $CODESHOW_THEME, which the Neovim plugin sets from 'background', then config), then
// $COLORFGBG, then dark.
func Theme(flag, configured string) string {
	for _, v := range []string{flag, os.Getenv("CODESHOW_THEME"), configured} {
		if v = strings.ToLower(strings.TrimSpace(v)); v == "dark" || v == "light" {
			return v
		}
	}
	if fgbg := os.Getenv("COLORFGBG"); fgbg != "" {
		parts := strings.Split(fgbg, ";")
		if bg, err := strconv.Atoi(parts[len(parts)-1]); err == nil {
			if bg == 7 || bg == 15 || (bg >= 9 && bg <= 14) {
				return "light"
			}
			return "dark"
		}
	}
	return "dark"
}

// Pin tells lipgloss (and so Huh and Bubbles) the background and colour profile up front, so
// nothing ever queries the terminal. Call before any rendering.
func Pin(theme string) {
	lipgloss.SetHasDarkBackground(theme != "light")
	profile := termenv.EnvColorProfile() // environment only (TERM, COLORTERM, NO_COLOR)
	lipgloss.SetColorProfile(profile)
}

// Prose renders the welcome and summary screens: plain text styled with Lip Gloss (no Markdown
// renderer, D56). A line starting with "# " is a title, "- " a bullet; **x** is bold and `x` is
// highlighted. Paragraphs are wrapped to the width. Nothing here talks to the terminal.
func Prose(pal palette, text string, width int) string {
	if width <= 0 || width > 100 {
		width = 100
	}
	wrap := lipgloss.NewStyle().Width(width - 4)
	var paras []string
	for _, para := range strings.Split(text, "\n\n") {
		var out, plain []string
		flush := func() {
			if len(plain) > 0 {
				out = append(out, wrap.Render(inline(pal, strings.Join(plain, " "))))
				plain = nil
			}
		}
		for _, line := range strings.Split(para, "\n") {
			switch {
			case strings.HasPrefix(line, "# "):
				flush()
				out = append(out, pal.title.Render(strings.TrimPrefix(line, "# ")))
			case strings.HasPrefix(line, "- "):
				flush()
				out = append(out, wrap.Render("  • "+inline(pal, strings.TrimPrefix(line, "- "))))
			case strings.HasPrefix(line, "  "): // pre-aligned line, kept as is
				flush()
				out = append(out, inline(pal, line))
			default:
				plain = append(plain, line)
			}
		}
		flush()
		paras = append(paras, strings.Join(out, "\n"))
	}
	return strings.Join(paras, "\n\n")
}

var inlineRE = regexp.MustCompile("\\*\\*([^*]+)\\*\\*|`([^`]+)`")

func inline(pal palette, s string) string {
	return inlineRE.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasPrefix(m, "**") {
			return pal.bold.Render(strings.Trim(m, "*"))
		}
		return pal.key.Render(strings.Trim(m, "`"))
	})
}

// Short shows a path the way a streamer would want it on screen: $HOME as "~", so neither the
// account name nor the full layout of the disk is shown. Only for display; never for writing.
func Short(p string) string {
	h := home()
	if h == "" || h == "/" || p == "" {
		return p
	}
	if p == h {
		return "~"
	}
	if strings.HasPrefix(p, h+string(os.PathSeparator)) {
		return "~" + p[len(h):]
	}
	return p
}

// HuhTheme is the forms' theme.
func HuhTheme() *huh.Theme { return huh.ThemeCharm() }

type palette struct {
	title, warn, danger, ok, mut, key, sel, bold lipgloss.Style
	box, redBox                                  lipgloss.Style
}

func newPalette(theme string) palette {
	dark := theme != "light"
	pick := func(d, l string) lipgloss.Color {
		if dark {
			return lipgloss.Color(d)
		}
		return lipgloss.Color(l)
	}
	return palette{
		title:  lipgloss.NewStyle().Bold(true).Foreground(pick("#c4a7ff", "#5a2fc2")),
		warn:   lipgloss.NewStyle().Bold(true).Foreground(pick("#ffcc66", "#8a5300")),
		danger: lipgloss.NewStyle().Bold(true).Foreground(pick("#ff6b6b", "#b00020")),
		ok:     lipgloss.NewStyle().Foreground(pick("#5fd787", "#1a7f37")),
		mut:    lipgloss.NewStyle().Foreground(pick("#8a8f98", "#6a737d")),
		key:    lipgloss.NewStyle().Foreground(pick("#87d7ff", "#0550ae")),
		sel:    lipgloss.NewStyle().Bold(true).Foreground(pick("#ffffff", "#000000")).Background(pick("#5a2fc2", "#d8c8ff")),
		bold:   lipgloss.NewStyle().Bold(true),
		box:    lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(pick("#ffcc66", "#8a5300")).Padding(0, 1),
		redBox: lipgloss.NewStyle().Border(lipgloss.ThickBorder()).BorderForeground(pick("#ff6b6b", "#b00020")).Padding(0, 1),
	}
}
