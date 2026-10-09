package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
)

// defaultProfilerAddr is the conventional pprof port on loopback.
const defaultProfilerAddr = "127.0.0.1:6060"

// startProfiler serves the /debug paths go tool pprof expects. A bind failure
// only logs a warning.
func (s *Server) startProfiler() {
	listener, err := listenLoopback(s.profilerAddr)
	if err != nil {
		s.log.Warn("Profiler unavailable", "address", s.profilerAddr, "error", err)
		return
	}
	router := chi.NewRouter()
	router.Mount("/debug", chimiddleware.Profiler())
	srv := &http.Server{
		Addr:              listener.Addr().String(),
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.profiler = srv
	s.log.Info("Profiler listening", "address", srv.Addr)
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Warn("Profiler stopped", "error", err)
		}
	}()
}

// listenLoopback refuses any address that is not a loopback IP, so profiling
// never reaches the network.
func listenLoopback(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip, err := netip.ParseAddr(host); err != nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("%s is not a loopback IP address", addr)
	}
	return net.Listen("tcp", addr)
}
