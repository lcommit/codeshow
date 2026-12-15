// Command overlay serves a tiny chat overlay for a stream.
package main

import (
	"log"
	"net/http"

	"example.com/stream-overlay/internal/chat"
)

func main() {
	f := chat.NewFilter([]string{"spoiler", "password"})
	http.HandleFunc("/say", func(w http.ResponseWriter, r *http.Request) {
		msg := r.URL.Query().Get("m")
		if !f.Allowed(msg) {
			http.Error(w, "filtered", http.StatusUnprocessableEntity)
			return
		}
		chat.Broadcast(msg)
	})
	log.Println("overlay on http://127.0.0.1:8090")
	log.Fatal(http.ListenAndServe("127.0.0.1:8090", nil))
}
