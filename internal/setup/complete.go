package setup

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lcommit/codeshow/internal/userconfig"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/huh"
)

// FolderKeyMap is Huh's key map with tab completing a folder name (as in a shell) instead of
// moving to the next field; enter still submits. ctrl+e, Huh's own completion key, works too.
func FolderKeyMap() *huh.KeyMap {
	km := huh.NewDefaultKeyMap()
	km.Input.AcceptSuggestion = key.NewBinding(key.WithKeys("tab", "ctrl+e"), key.WithHelp("tab", "complete"))
	km.Input.Next = key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "next"))
	return km
}

// maxCompletions caps the folder suggestions for one prefix (a huge folder stays fast).
const maxCompletions = 200

// FolderCompletions returns the folders that complete what the user has typed so far, written the
// way they typed it ("~/sr" → "~/src/"), each ending in "/" so another tab goes one level deeper.
// Hidden folders are offered only once the typed name starts with ".". Symlinks to folders count.
// The text input shows the first match as ghost text; tab accepts it, ↓/↑ pick another.
func FolderCompletions(typed string) []string {
	if typed == "" {
		return nil
	}
	if typed == "~" {
		return []string{"~/"}
	}
	// Split what was typed (not its expansion: ExpandHome may drop a trailing "/").
	shown, base := typed, ""
	if i := strings.LastIndex(typed, "/"); i >= 0 {
		shown, base = typed[:i+1], typed[i+1:]
	} else {
		shown, base = "", typed
	}
	dir := userconfig.ExpandHome(shown)
	if dir == "" {
		dir = "."
	}
	if !filepath.IsAbs(dir) {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	lb := strings.ToLower(base)
	var out []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(base, ".") {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(name), lb) {
			continue
		}
		isDir := e.IsDir()
		if !isDir && e.Type()&os.ModeSymlink != 0 {
			if st, err := os.Stat(filepath.Join(dir, name)); err == nil && st.IsDir() {
				isDir = true
			}
		}
		if !isDir {
			continue
		}
		out = append(out, shown+name+"/")
		if len(out) >= maxCompletions {
			break
		}
	}
	sort.Strings(out)
	return out
}
