package video

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/befabri/replayvod/server/internal/repository"
	"github.com/befabri/replayvod/server/internal/server/api/middleware"
	"github.com/befabri/replayvod/server/internal/storage"
	"github.com/befabri/replayvod/server/internal/storagekeys"
	"github.com/befabri/replayvod/server/internal/videodownload"
	"github.com/go-chi/chi/v5"
)

// pausedPlayer takes the response headers and then stops reading, as a paused
// <video> does once the socket buffers fill. Write returns only when the
// client disconnects.
type pausedPlayer struct {
	ctx     context.Context
	header  http.Header
	status  int
	writing chan struct{}
	once    sync.Once
}

func (p *pausedPlayer) Header() http.Header    { return p.header }
func (p *pausedPlayer) WriteHeader(status int) { p.status = status }
func (p *pausedPlayer) Write([]byte) (int, error) {
	p.once.Do(func() { close(p.writing) })
	<-p.ctx.Done()
	return 0, p.ctx.Err()
}

type mediaLimitFixture struct {
	h      http.Handler
	signer *videodownload.Signer
}

// newMediaLimitFixture authenticates each session request as the user named
// in X-User, as the session middleware does in front of the real routes.
func newMediaLimitFixture(t *testing.T) *mediaLimitFixture {
	t.Helper()
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	asset := "playback.mp4"
	for _, key := range []string{storagekeys.Video("vod-42-01.mp4"), storagekeys.Video("vod-42-02.mp4"), storagekeys.Video(asset), storagekeys.Thumbnail("vod-42-01")} {
		if err := local.Save(t.Context(), key, strings.NewReader("media bytes")); err != nil {
			t.Fatal(err)
		}
	}
	repo := &signedRepo{
		video: doneVideo(),
		parts: []repository.VideoPart{
			{PartIndex: 1, Filename: "vod-42-01.mp4"},
			{PartIndex: 2, Filename: "vod-42-02.mp4"},
		},
		asset: &repository.VideoPlaybackAsset{Status: repository.PlaybackAssetStatusReady, Filename: &asset},
	}
	h := NewStreamHandler(repo, streamMedia(t, repo, local, nil, nil), videodownload.NewVerifier(signTestSecret), testClientLogger())
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	})
	r := chi.NewRouter()
	r.Route("/api/v1", func(r chi.Router) {
		h.SetupRoutes(r, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				user := &repository.User{ID: req.Header.Get("X-User")}
				next.ServeHTTP(w, req.WithContext(middleware.WithUser(req.Context(), user)))
			})
		})
		h.SetupSignedRoutes(r)
	})
	return &mediaLimitFixture{h: r, signer: videodownload.NewSigner(signTestSecret, "https://app.example", time.Hour)}
}

func (f *mediaLimitFixture) request(ctx context.Context, method, user, path string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, method, path, nil)
	req.Header.Set("X-User", user)
	return req
}

// hold returns once the handler is writing the body to a paused player.
// disconnect returns once the handler has finished.
func (f *mediaLimitFixture) hold(t *testing.T, user, path string) (disconnect func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	player := &pausedPlayer{ctx: ctx, header: make(http.Header), writing: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.h.ServeHTTP(player, f.request(ctx, http.MethodGet, user, path))
	}()
	select {
	case <-player.writing:
		if player.status != http.StatusOK {
			cancel()
			t.Fatalf("GET %s as %s: status %d, want a streaming body", path, user, player.status)
		}
	case <-done:
		t.Fatalf("GET %s as %s: status %d, want a streaming body", path, user, player.status)
	case <-time.After(5 * time.Second):
		t.Fatalf("GET %s as %s never reached the body", path, user)
	}
	disconnect = func() { cancel(); <-done }
	t.Cleanup(disconnect)
	return disconnect
}

func (f *mediaLimitFixture) status(t *testing.T, method, user, path string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, f.request(t.Context(), method, user, path))
	return rec.Code
}

func (f *mediaLimitFixture) signedPath(t *testing.T, part int32) string {
	t.Helper()
	signed, err := url.Parse(f.signer.PartURLUntil(42, part, nil))
	if err != nil {
		t.Fatal(err)
	}
	return signed.Path + "?" + signed.RawQuery
}

const (
	partStream     = "/api/v1/videos/42/parts/1/stream"
	playbackStream = "/api/v1/videos/42/playback/stream"
	thumbnail      = "/api/v1/thumbnails/vod-42-01.jpg"
)

func TestMediaStreamsAreCappedPerViewer(t *testing.T) {
	f := newMediaLimitFixture(t)
	// Held thumbnails stand in for a grid loading over one HTTP/2 connection.
	for range 2 * maxMediaStreamsPerClient {
		f.hold(t, "alice", thumbnail)
	}
	streams := make([]func(), 0, maxMediaStreamsPerClient)
	for range maxMediaStreamsPerClient {
		streams = append(streams, f.hold(t, "alice", partStream))
	}
	for _, path := range []string{partStream, playbackStream} {
		if got := f.status(t, http.MethodGet, "alice", path); got != http.StatusTooManyRequests {
			t.Fatalf("GET %s past the viewer cap: status %d, want 429", path, got)
		}
	}
	if got := f.status(t, http.MethodHead, "alice", partStream); got != http.StatusOK {
		t.Fatalf("HEAD at the viewer cap: status %d, want 200", got)
	}
	if got := f.status(t, http.MethodGet, "alice", thumbnail); got != http.StatusOK {
		t.Fatalf("thumbnail at the viewer cap: status %d, want 200", got)
	}
	f.hold(t, "bob", partStream)

	streams[0]()
	f.hold(t, "alice", playbackStream)
}

func TestMediaStreamsAreCappedServerWide(t *testing.T) {
	f := newMediaLimitFixture(t)
	streams := make([]func(), 0, maxMediaStreams)
	for i := range maxMediaStreams {
		streams = append(streams, f.hold(t, fmt.Sprintf("viewer-%d", i/maxMediaStreamsPerClient), partStream))
	}
	for _, path := range []string{partStream, f.signedPath(t, 1)} {
		if got := f.status(t, http.MethodGet, "newcomer", path); got != http.StatusServiceUnavailable {
			t.Fatalf("GET %s past the server cap: status %d, want 503", path, got)
		}
	}
	streams[len(streams)-1]()
	f.hold(t, "newcomer", partStream)
}

func TestSignedDownloadsAreCappedPerPart(t *testing.T) {
	f := newMediaLimitFixture(t)
	part1 := f.signedPath(t, 1)
	for range maxMediaStreamsPerClient {
		f.hold(t, "", part1)
	}
	if got := f.status(t, http.MethodGet, "", part1); got != http.StatusTooManyRequests {
		t.Fatalf("signed download past the part cap: status %d, want 429", got)
	}
	f.hold(t, "", f.signedPath(t, 2))
	f.hold(t, "alice", partStream)
}
