package server

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/befabri/replayvod/server/internal/config"
	"github.com/befabri/replayvod/server/internal/eventbus"
	"github.com/befabri/replayvod/server/internal/repository/sqliteadapter"
	"github.com/befabri/replayvod/server/internal/server/api"
	schedulesvc "github.com/befabri/replayvod/server/internal/service/schedule"
	"github.com/befabri/replayvod/server/internal/storage"
	"github.com/befabri/replayvod/server/internal/testdb"
)

func TestProfilerListensOnLoopbackOnly(t *testing.T) {
	host, _, err := net.SplitHostPort(defaultProfilerAddr)
	if err != nil {
		t.Fatal(err)
	}
	if ip, err := netip.ParseAddr(host); err != nil || !ip.IsLoopback() {
		t.Fatalf("default profiler address %s is not loopback", defaultProfilerAddr)
	}
	for _, addr := range []string{":0", "0.0.0.0:0", "[::]:0", "192.0.2.10:0", "localhost:0", "127.0.0.1"} {
		if listener, err := listenLoopback(addr); err == nil {
			_ = listener.Close()
			t.Errorf("listenLoopback(%q) bound %s", addr, listener.Addr())
		}
	}
	listener, err := listenLoopback("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if ip := listener.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
		t.Fatalf("profiler bound %s", ip)
	}
}

func TestProfilerBindFailureKeepsServerRunning(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	for _, addr := range []string{busy.Addr().String(), "0.0.0.0:0"} {
		s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil)), profilerAddr: addr}
		s.startProfiler()
		if s.profiler != nil {
			t.Fatalf("profiler started on %s", addr)
		}
		s.Stop()
	}
}

func TestDevelopmentServerProfilesOnLoopbackUntilStop(t *testing.T) {
	// Development mode starts the tRPC type watcher, which reads and writes
	// relative to the working directory.
	t.Chdir(t.TempDir())
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 30 * time.Second}
	for _, development := range []bool{false, true} {
		t.Run(fmt.Sprintf("development=%v", development), func(t *testing.T) {
			s := newTestServer(t, development)
			s.profilerAddr = "127.0.0.1:0"
			ready := make(chan error, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.Start(ready)
			}()
			if err := <-ready; err != nil {
				t.Fatal(err)
			}
			stop := sync.OnceFunc(func() {
				s.Stop()
				<-done
			})
			defer stop()
			if !development {
				if s.profiler != nil {
					t.Fatalf("production server profiles on %s", s.profiler.Addr)
				}
				return
			}
			if s.profiler == nil {
				t.Fatal("development server has no profiler")
			}
			url := "http://" + s.profiler.Addr + "/debug/pprof/"
			resp, err := client.Get(url)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("profiler status = %d", resp.StatusCode)
			}
			stop()
			if resp, err := client.Get(url); err == nil {
				_ = resp.Body.Close()
				t.Fatalf("profiler still serving after Stop: %d", resp.StatusCode)
			}
		})
	}
}

func newTestServer(t *testing.T, development bool) *Server {
	t.Helper()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		App: config.AppConfig{Development: development},
		Env: config.Environment{
			Host:        "127.0.0.1",
			HMACSecret:  "profiler-test-webhook-secret",
			CallbackURL: "http://localhost:8080/api/v1/auth/twitch/callback",
			FrontendURL: "http://localhost:3000",
			ScratchDir:  t.TempDir(),
		},
		ServerMode: config.ServerModeConfig{Source: config.ServerModeConfigSourceUnset},
	}
	bus := eventbus.New()
	processor := schedulesvc.NewEventProcessor(repo, nil, nil, nil, bus, log)
	recordings := api.NewRecordingServices(cfg, repo, store, bus, log)
	return NewServer(cfg, repo, nil, nil, store, nil, nil, bus, processor, nil, nil, log, recordings)
}
