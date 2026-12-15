// fakediscord runs internal/discord/discordtest's fake Discord for the end-to-end tests:
//
//	go run ./test/fakediscord -addr 127.0.0.1:0 -app 1234 -secret s -bot b
//
// It prints "fakediscord listening on http://ADDR" and serves until killed. Point a scratch
// server's [discord] authorize_url at http://ADDR/oauth2/authorize and api_url at http://ADDR/api.
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"

	"github.com/lcommit/codeshow/internal/discord/discordtest"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "listen address")
	app := flag.String("app", "100000000000000001", "application id")
	secret := flag.String("secret", "fake-secret", "client secret")
	bot := flag.String("bot", "fake-bot", "bot token")
	flag.Parse()
	f := discordtest.New(*app, *secret, *bot)
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Fprintf(os.Stdout, "fakediscord listening on http://%s\n", ln.Addr())
	log.Fatal(http.Serve(ln, f))
}
