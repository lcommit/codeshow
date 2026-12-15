package setup

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
)

func mkdirs(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFolderCompletions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	mkdirs(t, home, "src/codeshow", "src/codex", "src/Other", "Documents", ".config/nvim")
	os.WriteFile(filepath.Join(home, "src/code.txt"), []byte("x"), 0o644) // a file: never offered
	os.Symlink(filepath.Join(home, "src/codeshow"), filepath.Join(home, "src/codelink"))

	cases := []struct {
		typed string
		want  []string
	}{
		{"", nil},
		{"~", []string{"~/"}},
		{"~/", []string{"~/Documents/", "~/src/"}}, // hidden folders only when asked for
		{"~/.c", []string{"~/.config/"}},
		{"~/sr", []string{"~/src/"}},
		{"~/src/code", []string{"~/src/codelink/", "~/src/codeshow/", "~/src/codex/"}},
		{"~/src/oth", []string{"~/src/Other/"}}, // case-insensitive, completed as on disk
		{home + "/src/codes", []string{home + "/src/codeshow/"}},
		{"~/nope/", nil},
	}
	for _, c := range cases {
		if got := FolderCompletions(c.typed); !reflect.DeepEqual(got, c.want) {
			t.Errorf("FolderCompletions(%q) = %q, want %q", c.typed, got, c.want)
		}
	}
}

// Tab in the real Huh input accepts the folder suggestion, and the suggestions follow the typing.
func TestFolderInputTabCompletes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	mkdirs(t, home, "src/codeshow")
	var v string
	in := huh.NewInput().Title("Project folder").Value(&v).
		SuggestionsFunc(func() []string { return FolderCompletions(v) }, &v)
	f := huh.NewForm(huh.NewGroup(in)).WithKeyMap(FolderKeyMap())
	var m tea.Model = f
	// drain runs the commands an update returns, feeding their messages back in (as Bubble Tea
	// would), so Huh's suggestion refresh (updateFieldMsg → updateSuggestionsMsg) happens. Timers
	// (cursor blink) are dropped: a command that does not answer within 50 ms is not waited for.
	var drain func(tea.Cmd, int)
	drain = func(cmd tea.Cmd, depth int) {
		if cmd == nil || depth > 20 {
			return
		}
		ch := make(chan tea.Msg, 1)
		go func() { ch <- cmd() }()
		var msg tea.Msg
		select {
		case msg = <-ch:
		case <-time.After(50 * time.Millisecond):
			return
		}
		if b, ok := msg.(tea.BatchMsg); ok {
			for _, c := range b {
				drain(c, depth+1)
			}
			return
		}
		if msg == nil {
			return
		}
		var next tea.Cmd
		m, next = m.Update(msg)
		drain(next, depth+1)
	}
	run := func(msg tea.Msg) {
		var cmd tea.Cmd
		m, cmd = m.Update(msg)
		drain(cmd, 0)
	}
	drain(f.Init(), 0)
	for _, r := range "~/sr" {
		run(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	run(tea.KeyMsg{Type: tea.KeyTab})
	for _, r := range "co" {
		run(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	run(tea.KeyMsg{Type: tea.KeyTab})
	view := m.View()
	if !strings.Contains(view, "~/src/codeshow/") {
		t.Fatalf("after ~/sr<tab>co<tab> the input should read ~/src/codeshow/; view:\n%s", view)
	}
}
