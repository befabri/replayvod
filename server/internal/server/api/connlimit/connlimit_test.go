package connlimit

import (
	"errors"
	"net/http"
	"strconv"
	"testing"
)

func TestLimiterChecksClientBeforeServer(t *testing.T) {
	l := New(3, 2)
	for range 2 {
		if _, err := l.Acquire("alice"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.Acquire("alice"); !errors.Is(err, ErrClientFull) || Status(err) != http.StatusTooManyRequests {
		t.Fatalf("third alice connection: %v", err)
	}
	if _, err := l.Acquire("bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Acquire("carol"); !errors.Is(err, ErrServerFull) || Status(err) != http.StatusServiceUnavailable {
		t.Fatalf("connection past the server limit: %v", err)
	}
	// alice can free a slot herself, so she hears about her own limit.
	if _, err := l.Acquire("alice"); !errors.Is(err, ErrClientFull) {
		t.Fatalf("alice on a full server: %v", err)
	}
}

func TestLimiterReleasesOnceAndForgetsIdleClients(t *testing.T) {
	l := New(2, 1)
	for i := range 1000 {
		release, err := l.Acquire(strconv.Itoa(i))
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	if l.total != 0 || len(l.perKey) != 0 {
		t.Fatalf("idle clients retained: total=%d clients=%d", l.total, len(l.perKey))
	}
	release, err := l.Acquire("alice")
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	// A repeated release must not free a second slot.
	for _, client := range []string{"bob", "carol"} {
		if _, err := l.Acquire(client); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.Acquire("dave"); !errors.Is(err, ErrServerFull) {
		t.Fatalf("connection past the server limit after a repeated release: %v", err)
	}
}
