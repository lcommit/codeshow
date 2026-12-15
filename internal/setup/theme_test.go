package setup

import (
	"strings"
	"testing"
)

func TestThemeNeverAsksTheTerminal(t *testing.T) {
	t.Setenv("CODESHOW_THEME", "")
	t.Setenv("COLORFGBG", "")
	if Theme("", "") != "dark" {
		t.Fatal("default must be dark")
	}
	t.Setenv("COLORFGBG", "0;15")
	if Theme("", "") != "light" {
		t.Fatal("COLORFGBG light background")
	}
	if Theme("", "dark") != "dark" || Theme("light", "dark") != "light" {
		t.Fatal("flag > config > COLORFGBG")
	}
	t.Setenv("CODESHOW_THEME", "dark")
	if Theme("", "light") != "dark" {
		t.Fatal("$CODESHOW_THEME (set by the plugin from 'background') beats the config")
	}
}

func TestProseIsPlainLipGloss(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	text := "# Title\n\nSome **bold** and `code` text.\n- a bullet"
	dark := Prose(newPalette("dark"), text, 80)
	for _, want := range []string{"Title", "bold", "code", "• a bullet"} {
		if !strings.Contains(dark, want) {
			t.Fatalf("missing %q in %q", want, dark)
		}
	}
	if strings.Contains(dark, "**") || strings.Contains(dark, "`") || strings.Contains(dark, "# ") {
		t.Fatalf("markup left in output: %q", dark)
	}
}

func TestShortHidesHome(t *testing.T) {
	t.Setenv("HOME", "/home/streamer")
	for in, want := range map[string]string{
		"/home/streamer":                "~",
		"/home/streamer/src/demo":       "~/src/demo",
		"/home/streamerx/src":           "/home/streamerx/src",
		"/opt/homebrew/share/nvim/site": "/opt/homebrew/share/nvim/site",
		"":                              "",
	} {
		if got := Short(in); got != want {
			t.Errorf("Short(%q) = %q, want %q", in, got, want)
		}
	}
}
