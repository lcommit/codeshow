// Package capture guesses, on a best-effort basis, whether the screen is being recorded,
// streamed or shared right now. It never blocks for long, never fails hard when a tool is
// missing, and is only ever used to *add* warnings (and, for projects that opted in, to start
// sharing). The setup screens show the screen-sharing caution whether or not anything is found.
//
// Linux: PipeWire screen-cast streams (pw-dump) and known capture processes (/proc).
// macOS: known capture processes (ps). macOS has no public API that tells one app whether
// another app is capturing the screen (ScreenCaptureKit and CoreGraphics only cover your own
// captures), so processes are all there is.
package capture

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Finding is one thing that suggests the screen is being captured.
type Finding struct {
	What   string `json:"what"`   // "OBS is running"
	Source string `json:"source"` // "process" | "pipewire"
	// Active is true when the finding means capture is very likely happening now (OBS, a
	// recorder, an active screen-cast stream, Zoom's sharing helper). Apps that *can* share but
	// usually are just open (Discord, Teams, Zoom without its sharing helper) are not Active:
	// they warn, but never trigger auto-start.
	Active bool `json:"active"`
}

// Proc is a running process: its executable name and full command line.
type Proc struct {
	Name string
	Args string
}

// Sources lets tests replace the system probes.
type Sources struct {
	GOOS    string
	Procs   func(ctx context.Context) ([]Proc, error)
	PWDump  func(ctx context.Context) ([]byte, error) // nil or error = no PipeWire
	Timeout time.Duration
}

// System returns the probes for this machine.
func System() Sources {
	return Sources{GOOS: runtime.GOOS, Procs: systemProcs, PWDump: pwDump, Timeout: 3 * time.Second}
}

// Detect looks for screen capture on this machine.
//
// $CODESHOW_CAPTURE_FAKE replaces the probes (tests and demos only): "none", or findings
// separated by ";" where a leading "!" marks an Active one ("!OBS is running;Discord is running").
func Detect() ([]Finding, error) {
	if f, ok := os.LookupEnv("CODESHOW_CAPTURE_FAKE"); ok {
		return fake(f), nil
	}
	return System().Detect()
}

func fake(spec string) []Finding {
	var out []Finding
	for _, part := range strings.Split(spec, ";") {
		part = strings.TrimSpace(part)
		if part == "" || part == "none" {
			continue
		}
		f := Finding{What: strings.TrimPrefix(part, "!"), Source: "fake", Active: strings.HasPrefix(part, "!")}
		out = append(out, f)
	}
	return out
}

// Detect runs the probes. Missing tools are not errors; the error is only reported when no
// probe could run at all.
func (s Sources) Detect() ([]Finding, error) {
	if s.Timeout == 0 {
		s.Timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.Timeout)
	defer cancel()
	var out []Finding
	var firstErr error
	ran := false
	if s.Procs != nil {
		procs, err := s.Procs(ctx)
		if err != nil {
			firstErr = err
		} else {
			ran = true
			out = append(out, FromProcs(s.GOOS, procs)...)
		}
	}
	if s.GOOS == "linux" && s.PWDump != nil {
		if b, err := s.PWDump(ctx); err == nil {
			ran = true
			out = append(out, FromPWDump(b)...)
		}
	}
	out = dedupe(out)
	if !ran && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// AnyActive reports whether any finding is Active.
func AnyActive(fs []Finding) bool {
	for _, f := range fs {
		if f.Active {
			return true
		}
	}
	return false
}

func dedupe(in []Finding) []Finding {
	seen := map[string]int{}
	var out []Finding
	for _, f := range in {
		if i, ok := seen[f.What]; ok {
			out[i].Active = out[i].Active || f.Active
			continue
		}
		seen[f.What] = len(out)
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Active && !out[j].Active })
	return out
}

// ---- processes -------------------------------------------------------------------------------------

type procRule struct {
	names  []string // lower-case executable names (exact)
	what   string
	active bool
	// args, if set, must all appear in the lower-cased command line.
	argsAny []string
	os      string // "" = any
}

var procRules = []procRule{
	// Streaming and recording software (any OS).
	{names: []string{"obs", "obs64", "obs-studio"}, what: "OBS is running", active: true},
	{names: []string{"streamlabs obs", "streamlabs desktop", "streamlabs"}, what: "Streamlabs is running", active: true},
	{names: []string{"ecamm live"}, what: "Ecamm Live is running", active: true},
	{names: []string{"loom"}, what: "Loom is running", active: true},
	{names: []string{"screen studio"}, what: "Screen Studio is running", active: true},
	{names: []string{"twitch studio"}, what: "Twitch Studio is running", active: true},
	// Menu-bar recorders that usually sit idle: warn only.
	{names: []string{"kap"}, what: "Kap is running (it can record your screen)", os: "darwin"},
	{names: []string{"cleanshot x"}, what: "CleanShot X is running (it can record your screen)", os: "darwin"},
	{names: []string{"zoom.us", "zoom"}, what: "Zoom is running (it can share your screen)"},
	{names: []string{"cpthost", "cpthost.exe"}, what: "Zoom is sharing your screen", active: true},
	{names: []string{"microsoft teams", "msteams", "teams", "teams-for-linux"}, what: "Microsoft Teams is running (it can share your screen)"},
	{names: []string{"discord", "discordcanary", "discordptb", "vesktop"}, what: "Discord is running (it can stream your screen)"},
	{names: []string{"slack"}, what: "Slack is running (huddles can share your screen)"},
	// macOS.
	{names: []string{"screencapture"}, argsAny: []string{" -v", " -V", "--video"}, what: "a screen recording is in progress (screencapture -v)", active: true, os: "darwin"},
	{names: []string{"screencaptureui"}, what: "the macOS screenshot/recording toolbar is open", active: true, os: "darwin"},
	{names: []string{"quicktime player"}, what: "QuickTime Player is open (it may be recording)", os: "darwin"},
	// Linux.
	{names: []string{"wf-recorder"}, what: "wf-recorder is recording the screen", active: true, os: "linux"},
	{names: []string{"gpu-screen-recorder"}, what: "gpu-screen-recorder is running", active: true, os: "linux"},
	{names: []string{"wl-mirror"}, what: "wl-mirror is mirroring the screen", active: true, os: "linux"},
	{names: []string{"simplescreenrecorder"}, what: "SimpleScreenRecorder is running", active: true, os: "linux"},
	{names: []string{"kazam"}, what: "Kazam is running", active: true, os: "linux"},
	{names: []string{"vokoscreen", "vokoscreenng"}, what: "vokoscreen is running", active: true, os: "linux"},
	{names: []string{"peek"}, what: "Peek is running (screen recorder)", active: true, os: "linux"},
	{names: []string{"kooha"}, what: "Kooha is running (screen recorder)", active: true, os: "linux"},
	{names: []string{"recordmydesktop"}, what: "recordMyDesktop is running", active: true, os: "linux"},
	{names: []string{"ffmpeg"}, argsAny: []string{"x11grab", "kmsgrab", "pipewire", "avfoundation", "gdigrab", "ddagrab"}, what: "ffmpeg is capturing the screen", active: true},
}

// FromProcs applies the process rules.
func FromProcs(goos string, procs []Proc) []Finding {
	var out []Finding
	for _, p := range procs {
		name := strings.ToLower(strings.TrimSpace(p.Name))
		args := " " + strings.ToLower(p.Args)
		for _, r := range procRules {
			if r.os != "" && r.os != goos {
				continue
			}
			if !contains(r.names, name) {
				continue
			}
			if len(r.argsAny) > 0 && !containsAny(args, r.argsAny) {
				continue
			}
			out = append(out, Finding{What: r.what, Source: "process", Active: r.active})
		}
	}
	return dedupe(out)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func containsAny(s string, subs []string) bool {
	for _, x := range subs {
		if strings.Contains(s, strings.ToLower(x)) {
			return true
		}
	}
	return false
}

// systemProcs lists processes: /proc on Linux, ps elsewhere.
func systemProcs(ctx context.Context) ([]Proc, error) {
	if runtime.GOOS == "linux" {
		if procs, err := linuxProcs(); err == nil {
			return procs, nil
		}
	}
	return psProcs(ctx)
}

func linuxProcs() ([]Proc, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []Proc
	for _, e := range ents {
		if e.Name()[0] < '0' || e.Name()[0] > '9' {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		if err != nil {
			continue
		}
		cmd, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		args := strings.ReplaceAll(strings.TrimRight(string(cmd), "\x00"), "\x00", " ")
		name := strings.TrimSpace(string(comm))
		// comm is truncated to 15 bytes; prefer argv[0]'s base name when it starts the same.
		if f := strings.Fields(args); len(f) > 0 {
			if b := filepath.Base(f[0]); strings.HasPrefix(strings.ToLower(b), strings.ToLower(name)) {
				name = b
			}
		}
		out = append(out, Proc{Name: name, Args: args})
	}
	return out, nil
}

// psProcs runs `ps -axww -o pid=,comm=` and `ps -axww -o pid=,args=` and joins them. On macOS
// comm is the executable path, which may contain spaces ("…/MacOS/OBS", "…/zoom.us").
func psProcs(ctx context.Context) ([]Proc, error) {
	comm, err := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,comm=").Output()
	if err != nil {
		return nil, err
	}
	args, _ := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,args=").Output()
	return ParsePS(string(comm), string(args)), nil
}

// ParsePS joins the two ps listings (pid + comm, pid + args) into processes.
func ParsePS(comm, args string) []Proc {
	argOf := map[string]string{}
	for _, line := range strings.Split(args, "\n") {
		pid, rest, ok := splitPID(line)
		if ok {
			argOf[pid] = rest
		}
	}
	var out []Proc
	for _, line := range strings.Split(comm, "\n") {
		pid, rest, ok := splitPID(line)
		if !ok {
			continue
		}
		out = append(out, Proc{Name: filepath.Base(rest), Args: argOf[pid]})
	}
	return out
}

func splitPID(line string) (string, string, bool) {
	line = strings.TrimSpace(line)
	i := strings.IndexAny(line, " \t")
	if i <= 0 {
		return "", "", false
	}
	return line[:i], strings.TrimSpace(line[i:]), true
}

// ---- PipeWire ----------------------------------------------------------------------------------------

func pwDump(ctx context.Context) ([]byte, error) {
	if _, err := exec.LookPath("pw-dump"); err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, "pw-dump").Output()
}

type pwObject struct {
	ID   int    `json:"id"`
	Type string `json:"type"`
	Info struct {
		State        string         `json:"state"`
		OutputNodeID int            `json:"output-node-id"`
		Props        map[string]any `json:"props"`
	} `json:"info"`
}

// screencast node names/apps used by the desktop portals and compositors.
var screencastHints = []string{"xdpw", "screencast", "screen-cast", "xdg-desktop-portal", "gnome-shell", "mutter", "kwin", "krfb", "wlroots", "hyprland", "cosmic"}

// FromPWDump finds active screen-cast streams in `pw-dump` output: video sources published by a
// desktop portal or compositor (not cameras) that are running or linked to a consumer.
func FromPWDump(b []byte) []Finding {
	var objs []pwObject
	if err := json.Unmarshal(b, &objs); err != nil {
		return nil
	}
	linked := map[int]bool{}
	for _, o := range objs {
		if o.Type == "PipeWire:Interface:Link" && o.Info.OutputNodeID != 0 {
			linked[o.Info.OutputNodeID] = true
		}
	}
	var out []Finding
	for _, o := range objs {
		if o.Type != "PipeWire:Interface:Node" {
			continue
		}
		p := o.Info.Props
		str := func(k string) string {
			if v, ok := p[k].(string); ok {
				return strings.ToLower(v)
			}
			return ""
		}
		if str("media.class") != "video/source" {
			continue
		}
		if api := str("device.api"); api == "v4l2" || api == "libcamera" {
			continue // a camera
		}
		if strings.Contains(str("object.path"), "v4l2") || strings.Contains(str("node.name"), "v4l2") || strings.Contains(str("node.name"), "libcamera") {
			continue
		}
		hay := strings.Join([]string{str("node.name"), str("node.description"), str("application.name"), str("application.process.binary"), str("media.name")}, " ")
		if !containsAny(hay, screencastHints) {
			continue
		}
		if o.Info.State != "running" && !linked[o.ID] {
			continue
		}
		name := str("node.name")
		if name == "" {
			name = str("application.name")
		}
		out = append(out, Finding{What: "a PipeWire screen-cast stream is active (" + name + ")", Source: "pipewire", Active: true})
	}
	return out
}
