package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/befabri/replayvod/server/internal/repository"
)

type lookupRepo struct {
	repository.Repository
	sess    *repository.Session
	err     error
	hash    string
	deleted string
}

func (r *lookupRepo) GetSession(_ context.Context, hash string) (*repository.Session, error) {
	r.hash = hash
	return r.sess, r.err
}

func (r *lookupRepo) DeleteSession(_ context.Context, hash string) error {
	r.deleted = hash
	return nil
}

func TestGetSession(t *testing.T) {
	outage := errors.New("database unavailable")
	live := &repository.Session{ExpiresAt: time.Now().Add(time.Hour)}
	expired := &repository.Session{ExpiresAt: time.Now().Add(-time.Hour)}
	for _, tc := range []struct {
		name         string
		cookie       bool
		sess         *repository.Session
		err, wantErr error
		want         *repository.Session
		deleted      bool
	}{
		{name: "no cookie"},
		{name: "live", cookie: true, sess: live, want: live},
		{name: "expired", cookie: true, sess: expired, deleted: true},
		{name: "missing", cookie: true, err: repository.ErrNotFound},
		{name: "wrapped missing", cookie: true, err: fmt.Errorf("lookup: %w", repository.ErrNotFound)},
		{name: "outage", cookie: true, err: outage, wantErr: outage},
		{name: "canceled", cookie: true, err: context.Canceled, wantErr: context.Canceled},
		{name: "deadline", cookie: true, err: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &lookupRepo{sess: tc.sess, err: tc.err}
			mgr := &Manager{repo: repo}
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.cookie {
				r.AddCookie(&http.Cookie{Name: CookieName, Value: "raw-session-id"})
			}
			got, err := mgr.Get(r.Context(), r)
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("Get = %v, %v; want %v, %v", got, err, tc.want, tc.wantErr)
			}
			if tc.cookie && repo.hash != HashSessionID("raw-session-id") || !tc.cookie && repo.hash != "" {
				t.Fatalf("unexpected lookup hash %q", repo.hash)
			}
			if (repo.deleted != "") != tc.deleted || tc.deleted && repo.deleted != repo.hash {
				t.Fatalf("unexpected session deletion %q", repo.deleted)
			}
		})
	}
}

type createRepo struct {
	repository.Repository
	sess *repository.Session
}

func (r *createRepo) CreateSession(_ context.Context, sess *repository.Session) error {
	r.sess = sess
	return nil
}

func TestCreateRecordsClientHost(t *testing.T) {
	for remote, want := range map[string]string{
		"198.51.100.7:51234":    "198.51.100.7",
		"203.0.113.9:0":         "203.0.113.9",
		"[2001:db8::9]:0":       "2001:db8::9",
		"unix-socket-peer-name": "unix-socket-peer-name",
	} {
		t.Run(remote, func(t *testing.T) {
			repo := &createRepo{}
			mgr, err := NewManager(repo, "session-create-test-secret-0123456789abcdef", false, nil)
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = remote
			if err := mgr.Create(r.Context(), httptest.NewRecorder(), "user", &TwitchTokens{}, r); err != nil {
				t.Fatal(err)
			}
			var got string
			if repo.sess.IPAddress != nil {
				got = *repo.sess.IPAddress
			}
			if got != want {
				t.Fatalf("IPAddress = %q, want %q", got, want)
			}
		})
	}
}
