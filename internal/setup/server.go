package setup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var client = &http.Client{Timeout: 10 * time.Second}

// ServerInfo is what /site.json says about a server.
type ServerInfo struct {
	URL      string // normalised, no trailing slash
	Mode     string // "single" | "hosted"
	Version  string
	CLILogin bool // hosted: supports "sign in with your browser"
	// Throwaway is /site.json's "throwaway": "anonymous" (sessions without a key are allowed),
	// "keyed" (key holders can choose throwaway sessions), or "" (an older server).
	Throwaway string
}

// Anonymous reports whether the server allows throwaway sessions without a key.
func (i *ServerInfo) Anonymous() bool { return i != nil && i.Throwaway == "anonymous" }

// NormalizeURL checks and tidies a server address. http:// is only accepted for this machine
// (the key would otherwise travel in clear text).
func NormalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("enter the server's address")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("that is not a web address (https://…)")
	}
	if u.Scheme == "http" && !isLocal(u.Hostname()) {
		return "", errors.New("use https:// (http:// is only allowed for this computer: your key would travel in clear text)")
	}
	u.RawQuery, u.Fragment = "", ""
	return strings.TrimSuffix(u.String(), "/"), nil
}

func isLocal(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// Probe fetches /site.json and checks that the address is a codeshow server.
func Probe(ctx context.Context, base string) (*ServerInfo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/site.json", nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach %s: %s", base, shortErr(err))
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	// Values are read leniently (a non-string field added later must not make a server "not a
	// codeshow server").
	var site map[string]any
	if res.StatusCode != 200 || json.Unmarshal(b, &site) != nil || str(site["mode"]) == "" {
		return nil, fmt.Errorf("%s answered, but it is not a codeshow server (HTTP %d from /site.json)", base, res.StatusCode)
	}
	return &ServerInfo{URL: base, Mode: str(site["mode"]), Version: str(site["version"]),
		CLILogin: str(site["cli_login"]) != "", Throwaway: str(site["throwaway"])}, nil
}

// ProbeDiscord checks that base runs the codeshow Discord relay (GET /discord/api/config) and
// returns its Discord application id.
func ProbeDiscord(ctx context.Context, base string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/discord/api/config", nil)
	if err != nil {
		return "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot reach %s: %s", base, shortErr(err))
	}
	defer res.Body.Close()
	var out struct {
		ApplicationID string `json:"application_id"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
	if res.StatusCode != 200 || json.Unmarshal(b, &out) != nil || out.ApplicationID == "" {
		return "", fmt.Errorf("%s does not run the codeshow Discord Activity (HTTP %d from /discord/api/config)", base, res.StatusCode)
	}
	return out.ApplicationID, nil
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func shortErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i > 0 && len(s) > 80 {
		s = s[i+2:]
	}
	return s
}

// WhoAmI checks a key against the server. The error never contains the key.
type WhoAmI struct {
	Prefix string
	Name   string
	Mode   string
}

func CheckKey(ctx context.Context, base, key string) (*WhoAmI, error) {
	var out struct {
		Mode string `json:"mode"`
		Key  struct {
			Prefix string   `json:"prefix"`
			Name   string   `json:"name"`
			Scopes []string `json:"scopes"`
		} `json:"key"`
		Error string `json:"error"`
	}
	st, err := api(ctx, "GET", base+"/api/v1/whoami", key, nil, &out)
	if err != nil {
		return nil, err
	}
	if st == 401 || st == 403 {
		why := out.Error
		if why == "" {
			why = "not accepted"
		}
		return nil, fmt.Errorf("the server refused this key (%s)", why)
	}
	if st != 200 {
		return nil, fmt.Errorf("unexpected answer from the server (HTTP %d)", st)
	}
	push := false
	for _, s := range out.Key.Scopes {
		push = push || s == "push-live"
	}
	if !push {
		return nil, errors.New("this key cannot stream (it lacks the push-live scope); create one that can")
	}
	return &WhoAmI{Prefix: out.Key.Prefix, Name: out.Key.Name, Mode: out.Mode}, nil
}

func api(ctx context.Context, method, u, key string, body io.Reader, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return 0, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("cannot reach the server: %s", shortErr(err))
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if out != nil {
		_ = json.Unmarshal(b, out)
	}
	return res.StatusCode, nil
}

// LooksLikeKey is a cheap shape check before anything is sent anywhere.
func LooksLikeKey(s string) bool {
	if !strings.HasPrefix(s, "cs_live_") || len(s) < 20 || len(s) > 200 {
		return false
	}
	for _, c := range s {
		if c <= ' ' || c > '~' {
			return false
		}
	}
	return true
}

// ---- test push ------------------------------------------------------------------------------------

// TryPush pushes a tiny scratch session, checks a viewer can read it, then deletes it.
func TryPush(ctx context.Context, base, key string) (string, error) {
	content := []byte("Hello from codeshow setup. This test session is deleted right away.\n")
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	var sess struct {
		ID   string `json:"id"`
		Link string `json:"link"`
	}
	st, err := api(ctx, "POST", base+"/api/v1/sessions", key, strings.NewReader(`{"title":"codeshow setup test"}`), &sess)
	if err != nil {
		return "", err
	}
	if st != 201 || sess.ID == "" {
		return "", fmt.Errorf("could not start a session (HTTP %d)", st)
	}
	cleanup := func() { _, _ = api(context.Background(), "DELETE", base+"/api/v1/sessions/"+sess.ID, key, nil, nil) }
	defer cleanup()
	frame := append([]byte(fmt.Sprintf("%s %d\n", sha, len(content))), content...)
	req, _ := http.NewRequestWithContext(ctx, "POST", base+"/api/v1/blobs", bytes.NewReader(frame))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload failed: %s", shortErr(err))
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return "", fmt.Errorf("upload refused (HTTP %d)", res.StatusCode)
	}
	man := fmt.Sprintf(`{"files":[{"path":"HELLO.md","sha256":"%s","size":%d}]}`, sha, len(content))
	if st, err := api(ctx, "PUT", base+"/api/v1/sessions/"+sess.ID+"/manifest", key, strings.NewReader(man), nil); err != nil || st != 200 {
		if err == nil {
			err = fmt.Errorf("manifest refused (HTTP %d)", st)
		}
		return "", err
	}
	var live struct {
		Manifest string `json:"manifest"`
	}
	if st, err := api(ctx, "GET", base+"/live/"+sess.ID+"/live.json", "", nil, &live); err != nil || st != 200 || live.Manifest == "" {
		return "", errors.New("the viewer API did not show the test session")
	}
	return "pushed one file, read it back as a viewer would, and deleted the test session", nil
}

// ---- running a server on this computer -----------------------------------------------------------

// LocalURL is where a server set up by `codeshow setup` listens.
const LocalURL = "http://127.0.0.1:7773"

// ServiceInfo describes the user service setup installs.
type ServiceInfo struct {
	File    string // plist or unit path
	DataDir string
	Kind    string // "launchd" | "systemd"
}

func dataDir() string {
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "codeshow")
	}
	return filepath.Join(home(), ".local", "share", "codeshow")
}

// PlanService says what InstallService would write (shown before asking).
func PlanService() (*ServiceInfo, error) {
	switch runtime.GOOS {
	case "darwin":
		return &ServiceInfo{Kind: "launchd", DataDir: dataDir(), File: filepath.Join(home(), "Library", "LaunchAgents", "dev.codeshow.serve.plist")}, nil
	case "linux":
		cfg := os.Getenv("XDG_CONFIG_HOME")
		if cfg == "" {
			cfg = filepath.Join(home(), ".config")
		}
		return &ServiceInfo{Kind: "systemd", DataDir: dataDir(), File: filepath.Join(cfg, "systemd", "user", "codeshow.service")}, nil
	}
	return nil, fmt.Errorf("running a server as a service is not supported on %s; run `codeshow serve` yourself", runtime.GOOS)
}

// serviceCmd runs launchctl/systemctl ($CODESHOW_SERVICE_CMD replaces them in tests).
func serviceCmd(name string, args ...string) error {
	if s := os.Getenv("CODESHOW_SERVICE_CMD"); s != "" {
		args = append([]string{name}, args...)
		name = s
	}
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// InstallService writes and starts a user service running `codeshow serve` on 127.0.0.1:7773,
// then waits for it to answer.
func InstallService(ctx context.Context, si *ServiceInfo) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(si.DataDir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(si.File), 0o755); err != nil {
		return err
	}
	switch si.Kind {
	case "launchd":
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>dev.codeshow.serve</string>
  <key>ProgramArguments</key><array>
    <string>%s</string><string>serve</string><string>--listen</string><string>127.0.0.1:7773</string><string>--data</string><string>%s</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, xmlEsc(exe), xmlEsc(si.DataDir), xmlEsc(filepath.Join(si.DataDir, "server.log")))
		if err := os.WriteFile(si.File, []byte(plist), 0o644); err != nil {
			return err
		}
		if err := serviceCmd("launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), si.File); err != nil {
			return err
		}
	case "systemd":
		unit := fmt.Sprintf(`[Unit]
Description=codeshow server (single-user, this computer only)

[Service]
ExecStart=%q serve --listen 127.0.0.1:7773 --data %q
Restart=on-failure

[Install]
WantedBy=default.target
`, exe, si.DataDir)
		if err := os.WriteFile(si.File, []byte(unit), 0o644); err != nil {
			return err
		}
		if err := serviceCmd("systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		if err := serviceCmd("systemctl", "--user", "enable", "--now", "codeshow.service"); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := Probe(ctx, LocalURL); err == nil {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return errors.New("the service was installed but the server did not answer on " + LocalURL + " within 15 s (see " + filepath.Join(si.DataDir, "server.log") + ")")
}

// TakeInitialKey reads the first-run key a fresh service wrote (0600) and removes the file:
// from now on the key file holds it.
func TakeInitialKey(si *ServiceInfo) (string, error) {
	p := filepath.Join(si.DataDir, "initial-key")
	var b []byte
	var err error
	for i := 0; i < 30; i++ {
		if b, err = os.ReadFile(p); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		return "", errors.New("the server did not write its first key (" + p + "); was it set up before? Paste a key instead")
	}
	k := strings.TrimSpace(string(b))
	if !LooksLikeKey(k) {
		return "", errors.New("the server's first-key file does not hold a key")
	}
	_ = os.Remove(p)
	return k, nil
}

func xmlEsc(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

// ---- clipboard --------------------------------------------------------------------------------------

// clipTimeout bounds each clipboard tool: they run on the TUI's update loop, and a clipboard
// tool waiting on an unresponsive owner (X11/Wayland) must not freeze setup.
var clipTimeout = 3 * time.Second

// ReadClipboard reads the clipboard without displaying it.
func ReadClipboard() (string, error) {
	var cmds [][]string
	switch runtime.GOOS {
	case "darwin":
		cmds = [][]string{{"pbpaste"}}
	default:
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			cmds = append(cmds, []string{"wl-paste", "--no-newline"})
		}
		cmds = append(cmds, []string{"xclip", "-selection", "clipboard", "-o"}, []string{"xsel", "--clipboard", "--output"})
	}
	if c := os.Getenv("CODESHOW_CLIPBOARD_READ"); c != "" { // tests
		cmds = [][]string{{c}}
	}
	var lastErr error = errors.New("no clipboard tool found (pbpaste, wl-paste, xclip or xsel)")
	for _, c := range cmds {
		if _, err := exec.LookPath(c[0]); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), clipTimeout)
		out, err := exec.CommandContext(ctx, c[0], c[1:]...).Output()
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		return strings.TrimSpace(string(out)), nil
	}
	return "", lastErr
}

// ClearClipboard empties the clipboard; returns the tool used.
func ClearClipboard() (string, error) {
	type cmd struct {
		name string
		args []string
	}
	var cmds []cmd
	switch runtime.GOOS {
	case "darwin":
		cmds = []cmd{{"pbcopy", nil}}
	default:
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			cmds = append(cmds, cmd{"wl-copy", []string{"--clear"}})
		}
		cmds = append(cmds, cmd{"xclip", []string{"-selection", "clipboard", "-i", "/dev/null"}}, cmd{"xsel", []string{"--clipboard", "--clear"}})
	}
	if c := os.Getenv("CODESHOW_CLIPBOARD_CLEAR"); c != "" { // tests
		cmds = []cmd{{c, nil}}
	}
	for _, c := range cmds {
		if _, err := exec.LookPath(c.name); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), clipTimeout)
		x := exec.CommandContext(ctx, c.name, c.args...)
		x.Stdin = strings.NewReader("") // pbcopy with empty input empties the clipboard
		err := x.Run()
		cancel()
		if err == nil {
			return c.name, nil
		}
	}
	return "", errors.New("could not clear the clipboard; clear it yourself (copy something else)")
}
