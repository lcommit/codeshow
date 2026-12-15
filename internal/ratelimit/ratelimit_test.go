package ratelimit

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestBucket(t *testing.T) {
	now := time.Unix(0, 0)
	l := New(1, 3)
	l.SetClock(func() time.Time { return now })
	for i := 0; i < 3; i++ {
		if ok, _ := l.Allow("k"); !ok {
			t.Fatalf("burst %d refused", i)
		}
	}
	ok, retry := l.Allow("k")
	if ok || retry <= 0 || retry > time.Second {
		t.Fatalf("over burst: ok=%v retry=%v", ok, retry)
	}
	if ok, _ := l.Allow("other"); !ok {
		t.Fatal("keys are not independent")
	}
	now = now.Add(time.Second)
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("token not refilled")
	}
	if ok, _ := New(0, 1).Allow("x"); !ok {
		t.Fatal("disabled limiter refused")
	}
}

func TestClientIP(t *testing.T) {
	c, _ := NewClientIP([]string{"127.0.0.1/32", "10.0.0.0/8"})
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.5:1234"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := c.Of(r); got != "203.0.113.5" {
		t.Fatalf("untrusted peer's XFF believed: %s", got)
	}
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 198.51.100.7, 10.1.2.3")
	if got := c.Of(r); got != "198.51.100.7" {
		t.Fatalf("want right-most untrusted hop, got %s", got)
	}
	r.Header.Del("X-Forwarded-For")
	if got := c.Of(r); got != "127.0.0.1" {
		t.Fatalf("no XFF: %s", got)
	}
}
