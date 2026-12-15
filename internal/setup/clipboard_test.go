package setup

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClipboardToolsCannotHang(t *testing.T) {
	d := t.TempDir()
	slow := filepath.Join(d, "slow")
	os.WriteFile(slow, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755)
	t.Setenv("CODESHOW_CLIPBOARD_READ", slow)
	t.Setenv("CODESHOW_CLIPBOARD_CLEAR", slow)
	old := clipTimeout
	clipTimeout = 200 * time.Millisecond
	defer func() { clipTimeout = old }()
	start := time.Now()
	if _, err := ReadClipboard(); err == nil {
		t.Fatal("a hung clipboard tool returned no error")
	}
	if _, err := ClearClipboard(); err == nil {
		t.Fatal("a hung clear returned no error")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("clipboard tools blocked for %s", time.Since(start))
	}
}
