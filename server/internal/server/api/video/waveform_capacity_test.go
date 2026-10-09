package video

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/befabri/replayvod/server/internal/repository"
	"github.com/befabri/replayvod/server/internal/server/api/connlimit"
	"github.com/befabri/replayvod/server/internal/server/api/middleware"
	"github.com/befabri/replayvod/server/internal/storage"
	"github.com/go-chi/chi/v5"
)

const testUserHeader = "X-Test-User"

// heldWaveformBuild blocks every build until release closes.
type heldWaveformBuild struct {
	release chan struct{}
	once    sync.Once
	builds  atomic.Int32
}

func newHeldWaveformBuild(t *testing.T) *heldWaveformBuild {
	b := &heldWaveformBuild{release: make(chan struct{})}
	t.Cleanup(b.unblock)
	return b
}

func (b *heldWaveformBuild) unblock() { b.once.Do(func() { close(b.release) }) }

func (b *heldWaveformBuild) build(context.Context) (AudioWaveformResponse, int, error) {
	b.builds.Add(1)
	<-b.release
	return AudioWaveformResponse{DurationSeconds: 1}, http.StatusOK, nil
}

// wedgedWaveformGenerator stands in for an FFmpeg that only stops when killed.
type wedgedWaveformGenerator struct {
	started chan struct{}
	stopped chan error
}

func (g *wedgedWaveformGenerator) Generate(ctx context.Context, _ string, _ float64, _ int) ([]float32, error) {
	close(g.started)
	<-ctx.Done()
	g.stopped <- ctx.Err()
	return nil, errors.New("waveform ffmpeg failed: signal: killed")
}

// probeAbandonedAtDeadline fails the way a storage probe does when the build's
// context ends: tagged as abandoned by its caller.
type probeAbandonedAtDeadline struct{}

func (probeAbandonedAtDeadline) Generate(ctx context.Context, _ string, _ float64, _ int) ([]float32, error) {
	<-ctx.Done()
	return nil, fmt.Errorf("%w: %w: %w", storage.ErrUnreachable, storage.ErrCallerGone, ctx.Err())
}

// waveformCapacityServer serves one uncached audio recording, with the session
// user taken from testUserHeader.
func waveformCapacityServer(t *testing.T, generator WaveformGenerator) (*StreamHandler, http.Handler) {
	t.Helper()
	return loggedWaveformCapacityServer(t, generator, testClientLogger())
}

func loggedWaveformCapacityServer(t *testing.T, generator WaveformGenerator, log *slog.Logger) (*StreamHandler, http.Handler) {
	t.Helper()
	store := &signedStorage{bodies: map[string][]byte{"videos/vod-42-01.m4a": []byte("audio-part")}}
	video := doneVideo()
	video.RecordingType = repository.RecordingTypeAudio
	repo := &signedRepo{video: video, parts: []repository.VideoPart{
		{PartIndex: 1, Filename: "vod-42-01.m4a", DurationSeconds: 2, SizeBytes: 10},
	}}
	h := NewStreamHandler(repo, streamMedia(t, repo, store, nil, nil), nil, log, WithWaveformGenerator(generator))
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	})
	router := chi.NewRouter()
	router.Route("/api/v1", func(r chi.Router) {
		h.SetupRoutes(r, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if id := req.Header.Get(testUserHeader); id != "" {
					req = req.WithContext(middleware.WithUser(req.Context(), &repository.User{ID: id}))
				}
				next.ServeHTTP(w, req)
			})
		})
	})
	return h, router
}

// serveWaveform serves in process: a bubble's clock cannot advance while a
// goroutine waits on a real socket.
func serveWaveform(ctx context.Context, h http.Handler, user string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/videos/42/waveform", nil)
	if user != "" {
		req.Header.Set(testUserHeader, user)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWaveformFlightsRefuseDistinctBuildsBeyondCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		flights := newWaveformFlights()
		held := newHeldWaveformBuild(t)
		total := waveformRunning + waveformQueued
		results := make(chan waveformFlightTestResult, total+1)
		do := func(key string) {
			// Each build has its own viewer, so only the shared bound applies.
			ctx := middleware.WithUser(t.Context(), &repository.User{ID: key})
			resp, status, err := flights.Do(ctx, key, held.build)
			results <- waveformFlightTestResult{resp: resp, status: status, err: err}
		}
		for i := range total {
			go do("recording-" + strconv.Itoa(i))
		}
		synctest.Wait()
		newcomer := middleware.WithUser(t.Context(), &repository.User{ID: "newcomer"})
		if _, status, err := flights.Do(newcomer, "one-more", held.build); status != http.StatusServiceUnavailable || !connlimit.Refused(err) {
			t.Fatalf("build beyond capacity = %d %v, want 503 and a refusal", status, err)
		}
		go do("recording-0")
		synctest.Wait()
		if used, building := flights.runner.Used("waveform"), int(held.builds.Load()); used != total || building != waveformRunning {
			t.Fatalf("%d reserved and %d building, want %d and %d", used, building, total, waveformRunning)
		}
		held.unblock()
		for range total + 1 {
			if r := <-results; r.status != http.StatusOK || r.err != nil {
				t.Fatalf("waiter = %d %v, want the shared result", r.status, r.err)
			}
		}
		if got := int(held.builds.Load()); got != total {
			t.Fatalf("builds = %d, want %d: the duplicate started its own", got, total)
		}
		if err := flights.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestWaveformFlightsCapEachViewer(t *testing.T) {
	if waveformPerUser >= waveformRunning+waveformQueued {
		t.Fatal("one viewer can fill every waveform slot")
	}
	synctest.Test(t, func(t *testing.T) {
		flights := newWaveformFlights()
		held := newHeldWaveformBuild(t)
		alice := middleware.WithUser(t.Context(), &repository.User{ID: "alice"})
		bob := middleware.WithUser(t.Context(), &repository.User{ID: "bob"})
		results := make(chan waveformFlightTestResult, waveformPerUser+2)
		do := func(ctx context.Context, key string) {
			resp, status, err := flights.Do(ctx, key, held.build)
			results <- waveformFlightTestResult{resp: resp, status: status, err: err}
		}
		for i := range waveformPerUser {
			go do(alice, "alice-"+strconv.Itoa(i))
		}
		synctest.Wait()
		if _, status, err := flights.Do(alice, "alice-extra", held.build); status != http.StatusTooManyRequests || !errors.Is(err, connlimit.ErrClientFull) {
			t.Fatalf("viewer beyond its cap = %d %v, want 429", status, err)
		}
		go do(alice, "alice-0")
		go do(bob, "bob-0")
		synctest.Wait()
		if used := flights.runner.Used("waveform"); used != waveformPerUser+1 {
			t.Fatalf("%d builds reserved, want the capped viewer's %d plus one", used, waveformPerUser)
		}
		held.unblock()
		for range waveformPerUser + 2 {
			if r := <-results; r.status != http.StatusOK || r.err != nil {
				t.Fatalf("waiter = %d %v", r.status, r.err)
			}
		}
		_, status, err := flights.Do(alice, "alice-later", func(context.Context) (AudioWaveformResponse, int, error) {
			return AudioWaveformResponse{}, http.StatusOK, nil
		})
		if status != http.StatusOK || err != nil {
			t.Fatalf("settled builds still count against the viewer: %d %v", status, err)
		}
		if err := flights.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAudioWaveformRefusalsAdvertiseRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, router := waveformCapacityServer(t, &fakeWaveformGenerator{})
		held := newHeldWaveformBuild(t)
		hold := func(ctx context.Context, key string) {
			go h.waveformFlights.Do(ctx, key, held.build)
		}
		alice := middleware.WithUser(t.Context(), &repository.User{ID: "alice"})
		for i := range waveformPerUser {
			hold(alice, "alice-"+strconv.Itoa(i))
		}
		synctest.Wait()
		retryAfter := strconv.Itoa(int(waveformRetryAfter.Seconds()))
		if rec := serveWaveform(t.Context(), router, "alice"); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != retryAfter {
			t.Fatalf("capped viewer = %d Retry-After %q, want 429 and %s", rec.Code, rec.Header().Get("Retry-After"), retryAfter)
		}
		for i := range waveformRunning + waveformQueued - waveformPerUser {
			other := "other-" + strconv.Itoa(i)
			hold(middleware.WithUser(t.Context(), &repository.User{ID: other}), other)
		}
		synctest.Wait()
		if rec := serveWaveform(t.Context(), router, "bob"); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != retryAfter {
			t.Fatalf("full queue = %d Retry-After %q, want 503 and %s", rec.Code, rec.Header().Get("Retry-After"), retryAfter)
		}
		held.unblock()
		synctest.Wait()
		if rec := serveWaveform(t.Context(), router, "bob"); rec.Code != http.StatusOK {
			t.Fatalf("waveform after capacity freed = %d", rec.Code)
		}
	})
}

func TestAudioWaveformBuildOutlivesViewerUntilTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		generator := &wedgedWaveformGenerator{started: make(chan struct{}), stopped: make(chan error, 1)}
		h, router := waveformCapacityServer(t, generator)
		viewer, leave := context.WithCancel(t.Context())
		answered := make(chan int, 1)
		go func() { answered <- serveWaveform(viewer, router, "alice").Code }()
		<-generator.started
		leave()
		if code := <-answered; code != statusClientClosed {
			t.Fatalf("departed viewer = %d, want %d", code, statusClientClosed)
		}
		time.Sleep(waveformTimeout - time.Second)
		synctest.Wait()
		if len(generator.stopped) != 0 || h.waveformFlights.runner.Used("waveform") != 1 {
			t.Fatal("build stopped with its viewer instead of running to its timeout")
		}
		time.Sleep(time.Second)
		if err := <-generator.stopped; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("wedged decode stopped by %v, want its deadline", err)
		}
		synctest.Wait()
		if used := h.waveformFlights.runner.Used("waveform"); used != 0 {
			t.Fatalf("timed-out build kept %d slots", used)
		}
		// The viewer's whole allowance is free again, so all of it can be held.
		alice := middleware.WithUser(t.Context(), &repository.User{ID: "alice"})
		held := newHeldWaveformBuild(t)
		refused := make(chan int, waveformPerUser)
		for i := range waveformPerUser {
			go func() {
				if _, status, _ := h.waveformFlights.Do(alice, "after-timeout-"+strconv.Itoa(i), held.build); status != http.StatusOK {
					refused <- status
				}
			}()
		}
		synctest.Wait()
		if len(refused) != 0 || int(held.builds.Load()) != waveformPerUser {
			t.Fatalf("viewer after a timed-out build got %d of %d builds, %d refused", held.builds.Load(), waveformPerUser, len(refused))
		}
		held.unblock()
		synctest.Wait()
	})
}

func TestAudioWaveformTimeoutIsNotReportedAsADepartedViewer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &capturingHandler{}
		_, router := loggedWaveformCapacityServer(t, probeAbandonedAtDeadline{}, slog.New(logs))
		rec := serveWaveform(t.Context(), router, "alice")
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("viewer still waiting at the build deadline = %d, want 503", rec.Code)
		}
		if got := logs.countAtLeast(slog.LevelError); got != 1 {
			t.Fatalf("timed-out build logged %d errors, want 1", got)
		}
	})
}
