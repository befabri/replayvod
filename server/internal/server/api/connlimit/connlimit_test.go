package connlimit

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/befabri/replayvod/server/internal/repository"
	"github.com/befabri/replayvod/server/internal/server/api/middleware"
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

func TestUserKeySharesOneAllowanceAcrossSessions(t *testing.T) {
	alice := middleware.WithUser(t.Context(), &repository.User{ID: "alice"})
	if got := UserKey(alice); got != "user:alice" {
		t.Fatalf("UserKey(alice) = %q", got)
	}
	if got := UserKey(t.Context()); got != "" {
		t.Fatalf("UserKey without a session = %q, want the shared empty key", got)
	}
}

func TestAdmitAnswersRefusals(t *testing.T) {
	l := New(2, 1)
	if _, ok := l.Admit(httptest.NewRecorder(), "alice"); !ok {
		t.Fatal("first connection refused")
	}
	for _, tc := range []struct {
		key  string
		want int
	}{
		{"alice", http.StatusTooManyRequests},
		{"bob", 0},
		{"carol", http.StatusServiceUnavailable},
	} {
		rec := httptest.NewRecorder()
		release, ok := l.Admit(rec, tc.key)
		if tc.want == 0 {
			if !ok || release == nil || rec.Code != http.StatusOK || rec.Body.Len() != 0 {
				t.Fatalf("Admit(%s) = %v, wrote %d %q; want admitted untouched", tc.key, ok, rec.Code, rec.Body.String())
			}
			continue
		}
		if ok || release != nil || rec.Code != tc.want {
			t.Fatalf("Admit(%s) = %v, wrote %d; want refused with %d", tc.key, ok, rec.Code, tc.want)
		}
	}
}

func TestRefusedRecognizesOnlyAdmissionErrors(t *testing.T) {
	for err, want := range map[error]bool{ErrClientFull: true, ErrServerFull: true, errors.New("other"): false} {
		if got := Refused(err); got != want {
			t.Errorf("Refused(%v) = %v, want %v", err, got, want)
		}
	}
}

func TestAddressKeyIgnoresTheClientPort(t *testing.T) {
	for addr, want := range map[string]string{
		"198.51.100.7:4000":    "addr:198.51.100.7",
		"198.51.100.7:5000":    "addr:198.51.100.7",
		"[2001:db8::7]:4000":   "addr:2001:db8::7",
		"not-a-host-port-pair": "addr:not-a-host-port-pair",
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = addr
		if got := AddressKey(req); got != want {
			t.Errorf("AddressKey(%q) = %q, want %q", addr, got, want)
		}
	}
}
