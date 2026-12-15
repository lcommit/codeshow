package chat

import "strings"

// Filter drops chat messages that contain a blocked word.
type Filter struct {
	blocked []string
}

func NewFilter(words []string) *Filter {
	f := &Filter{}
	for _, w := range words {
		f.blocked = append(f.blocked, strings.ToLower(w))
	}
	return f
}

// Allowed reports whether msg may be shown on stream.
func (f *Filter) Allowed(msg string) bool {
	low := strings.ToLower(msg)
	for _, w := range f.blocked {
		if strings.Contains(low, w) {
			return false
		}
	}
	return len(msg) > 0 && len(msg) <= 280
}
