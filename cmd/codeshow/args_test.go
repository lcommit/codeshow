package main

import (
	"flag"
	"io"
	"reflect"
	"testing"
)

// Regression: "codeshow live off --config X" once ignored --config (Go's flag package stops at
// the first positional word) and fell back to the default tailscale CLI.
func TestParseArgsInterspersed(t *testing.T) {
	for _, args := range [][]string{
		{"off", "--config", "x.toml"},
		{"--config", "x.toml", "off"},
		{"--config=x.toml", "off"},
	} {
		fset := flag.NewFlagSet("t", flag.ContinueOnError)
		fset.SetOutput(io.Discard)
		cfg := fset.String("config", "", "")
		pos := parseArgs(fset, args)
		if *cfg != "x.toml" || !reflect.DeepEqual(pos, []string{"off"}) {
			t.Errorf("%v: config=%q pos=%v", args, *cfg, pos)
		}
	}
}
