package main

import (
	"fmt"
	"os"

	"github.com/lcommit/codeshow/internal/agent"
)

// cmdAgent is `codeshow agent`: started by the Neovim plugin (one per Neovim), JSON lines on
// stdin/stdout. Not for people: it prints nothing else, and exits when stdin closes.
func cmdAgent(args []string) error {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Println("codeshow agent: the live-typing helper the Neovim plugin starts (JSON lines on stdin/stdout).")
		return nil
	}
	return agent.New(os.Stdout).Run(os.Stdin)
}
