package capture

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func whats(fs []Finding) string {
	var s []string
	for _, f := range fs {
		w := f.What
		if f.Active {
			w = "!" + w
		}
		s = append(s, w)
	}
	return strings.Join(s, " | ")
}

func TestDarwinProcesses(t *testing.T) {
	cases := []struct {
		fixture string
		want    []string // substrings, "!" prefix = must be Active
		not     []string
		active  bool
	}{
		{"darwin-obs", []string{"!OBS is running", "!a screen recording is in progress", "Discord is running"}, []string{"Docker"}, true},
		// screencapture taking a screenshot (no -v) and Zoom without its sharing helper: no alarm.
		{"darwin-quiet", []string{"Zoom is running"}, []string{"screen recording", "!Zoom"}, false},
		{"darwin-zoomshare", []string{"!Zoom is sharing your screen", "Zoom is running"}, nil, true},
	}
	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			procs := ParsePS(fixture(t, "ps-comm-"+c.fixture+".txt"), fixture(t, "ps-args-"+c.fixture+".txt"))
			fs := FromProcs("darwin", procs)
			got := whats(fs)
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("want %q in %q", w, got)
				}
			}
			for _, w := range c.not {
				if strings.Contains(got, w) {
					t.Errorf("unexpected %q in %q", w, got)
				}
			}
			if AnyActive(fs) != c.active {
				t.Errorf("active = %v, want %v (%s)", AnyActive(fs), c.active, got)
			}
		})
	}
}

func TestParsePSKeepsSpacesInNames(t *testing.T) {
	procs := ParsePS(" 7 /Applications/Screen Studio.app/Contents/MacOS/Screen Studio\n", " 7 /Applications/Screen Studio.app/Contents/MacOS/Screen Studio --x\n")
	if len(procs) != 1 || procs[0].Name != "Screen Studio" || !strings.Contains(procs[0].Args, "--x") {
		t.Fatalf("%+v", procs)
	}
	if fs := FromProcs("darwin", procs); !AnyActive(fs) {
		t.Fatalf("Screen Studio not detected: %+v", fs)
	}
}

func TestLinuxProcesses(t *testing.T) {
	procs := []Proc{
		{Name: "wf-recorder", Args: "wf-recorder -f out.mp4"},
		{Name: "ffmpeg", Args: "ffmpeg -f x11grab -i :0 out.mkv"},
		{Name: "ffmpeg", Args: "ffmpeg -i in.mp4 out.webm"}, // transcoding: not capture
		{Name: "obs", Args: "obs --startstreaming"},
		{Name: "teams-for-linux", Args: "/usr/bin/teams-for-linux"},
		{Name: "screencapture", Args: "screencapture -v"}, // a macOS rule: not applied on Linux
	}
	got := whats(FromProcs("linux", procs))
	for _, w := range []string{"!wf-recorder", "!ffmpeg is capturing", "!OBS is running", "Microsoft Teams"} {
		if !strings.Contains(got, w) {
			t.Errorf("want %q in %q", w, got)
		}
	}
	if strings.Contains(got, "screencapture") || strings.Count(got, "ffmpeg") != 1 {
		t.Errorf("unexpected: %q", got)
	}
}

func TestPipeWire(t *testing.T) {
	cases := map[string]string{
		"pw-dump-xdpw-active.json":       "!a PipeWire screen-cast stream is active (xdpw_stream)",
		"pw-dump-gnome-linked-idle.json": "!a PipeWire screen-cast stream is active (gnome-shell-screencast)",
		"pw-dump-camera-only.json":       "", // a webcam in use and an idle portal node: nothing
	}
	for f, want := range cases {
		got := whats(FromPWDump([]byte(fixture(t, f))))
		if got != want {
			t.Errorf("%s: got %q want %q", f, got, want)
		}
	}
	if fs := FromPWDump([]byte("not json")); fs != nil {
		t.Error("garbage must give nothing")
	}
}

func TestDetectNeverFailsWhenToolsAreMissing(t *testing.T) {
	broken := func(context.Context) ([]byte, error) { return nil, errors.New("pw-dump: not found") }
	s := Sources{GOOS: "linux", Procs: func(context.Context) ([]Proc, error) { return []Proc{{Name: "obs"}}, nil }, PWDump: broken}
	fs, err := s.Detect()
	if err != nil || !AnyActive(fs) {
		t.Fatalf("%v %+v", err, fs)
	}
	// Only when nothing at all could run is there an error (and still no panic).
	s = Sources{GOOS: "linux", Procs: func(context.Context) ([]Proc, error) { return nil, errors.New("ps: not found") }, PWDump: broken}
	if _, err := s.Detect(); err == nil {
		t.Fatal("want an error when no probe ran")
	}
	// The real system probes run without error here.
	if _, err := Detect(); err != nil {
		t.Fatalf("system detect: %v", err)
	}
}

func TestMoreRecorders(t *testing.T) {
	got := FromProcs("darwin", []Proc{{Name: "Twitch Studio"}, {Name: "Kap"}, {Name: "CleanShot X"}})
	if len(got) != 3 || !got[0].Active || got[0].What != "Twitch Studio is running" || got[1].Active || got[2].Active {
		t.Fatalf("%+v", got)
	}
	if fs := FromProcs("linux", []Proc{{Name: "kap"}}); len(fs) != 0 {
		t.Fatalf("darwin-only rule matched on linux: %+v", fs)
	}
}
