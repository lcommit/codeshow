// Package termguard stops the Charm libraries from querying the terminal.
//
// bubbletea v1's package init calls lipgloss.HasDarkBackground(), which makes termenv send an
// OSC 11 background-colour query plus a DSR cursor query to the terminal at program start,
// before main runs. Some terminals (Ghostty) answer late, and the answer ends up as typed text
// in an input field. Pinning the background here prevents the query: this package depends only
// on lipgloss, and Go initialises ready packages in import-path order, so
// ".../codeshow/internal/termguard" runs before "github.com/charmbracelet/bubbletea" (TestNoQuery
// and the setup pty tests check the bytes on the wire).
//
// The choice made here is only a default; setup.Pin sets the real one (flag, $CODESHOW_THEME,
// config, $COLORFGBG) before anything is drawn.
package termguard

import (
	"os"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

func init() {
	lipgloss.SetHasDarkBackground(Dark())
}

// Dark guesses dark/light from the environment only (never from the terminal).
func Dark() bool {
	switch strings.ToLower(os.Getenv("CODESHOW_THEME")) {
	case "light":
		return false
	case "dark":
		return true
	}
	if fgbg := os.Getenv("COLORFGBG"); fgbg != "" {
		parts := strings.Split(fgbg, ";")
		if bg, err := strconv.Atoi(parts[len(parts)-1]); err == nil {
			return !(bg == 7 || bg == 15 || (bg >= 9 && bg <= 14))
		}
	}
	return true
}
