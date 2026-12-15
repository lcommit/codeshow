package chat

import "sync"

var (
	mu      sync.Mutex
	clients = map[chan string]struct{}{}
)

// Subscribe returns a channel that receives every broadcast message.
func Subscribe() chan string {
	ch := make(chan string, 16)
	mu.Lock()
	clients[ch] = struct{}{}
	mu.Unlock()
	return ch
}

// Broadcast sends msg to every subscriber; slow ones miss it.
func Broadcast(msg string) {
	mu.Lock()
	defer mu.Unlock()
	for ch := range clients {
		select {
		case ch <- msg:
		default:
		}
	}
}
