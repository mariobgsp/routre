package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

const maxRequestBody = 64 << 20
const maxResponseRead = 128 << 20
const maxUpstreamError = 1 << 20

type Server struct {
	handlers     *Handlers
	logger       *log.Logger
	httpSrv      *http.Server
	processToken string
	started      atomic.Bool
}

func New(h *Handlers, logger *log.Logger) *Server { return &Server{handlers: h, logger: logger} }
func (s *Server) SetProcessToken(tok string)      { s.processToken = tok }
func (s *Server) Listen(addr string) (net.Listener, error) {
	if os.Getenv("LISTEN_PID") != "" || os.Getenv("LISTEN_FDS") != "" {
		if pid := os.Getenv("LISTEN_PID"); pid == fmt.Sprintf("%d", os.Getpid()) && os.Getenv("LISTEN_FDS") == "1" {
			if f := os.NewFile(3, "systemd-socket"); f != nil {
				ln, err := net.FileListener(f)
				_ = f.Close()
				if err == nil {
					s.logger.Printf("adopted systemd-activated listener on %s", ln.Addr())
					return ln, nil
				}
			}
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("proxy: listen %s: %w", addr, err)
	}
	return ln, nil
}
func (s *Server) Serve(ln net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handlers.Health)
	mux.HandleFunc("GET /v1/models", s.handlers.Models)
	mux.HandleFunc("GET /v1/status", s.handlers.Status)
	mux.HandleFunc("GET /v1/usage", s.handlers.UsageReport)
	mux.HandleFunc("GET /metrics", s.handlers.MetricsHandler)
	mux.HandleFunc("GET /ui", s.handlers.UIDashboard)
	mux.HandleFunc("GET /ui/", s.handlers.UIDashboard)
	mux.HandleFunc("GET /ui/api/config", s.handlers.UIConfig)
	mux.HandleFunc("POST /ui/api/save", s.handlers.UISave)
	mux.HandleFunc("POST /ui/api/env", s.handlers.UISetEnv)
	mux.HandleFunc("POST /v1/chat/completions", s.handlers.ChatCompletions)
	mux.HandleFunc("POST /v1/responses", s.handlers.Responses)
	mux.HandleFunc("POST /v1/messages", s.handlers.Messages)
	mux.HandleFunc("/", s.handlers.NotFound)
	s.httpSrv = &http.Server{
		Handler: s.handlers.authMiddleware(s.processToken, mux), ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: 120 * time.Second, MaxHeaderBytes: 1 << 20,
	}
	s.started.Store(true)
	err := s.httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
func (s *Server) Shutdown(timeout time.Duration) error {
	if !s.started.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return s.httpSrv.Shutdown(ctx)
}
func readBody(r io.Reader, limit int64) ([]byte, error) { return readBodyN(r, limit, 0) }
func readBodyN(r io.Reader, limit, hint int64) ([]byte, error) {
	if hint > 0 && hint <= limit {
		data := make([]byte, hint)
		n, err := io.ReadFull(r, data)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return data[:n], nil
		}
		if err != nil {
			return nil, err
		}
		rest, err := io.ReadAll(io.LimitReader(r, limit+1-int64(n)))
		if err != nil {
			return nil, err
		}
		if int64(n+len(rest)) > limit {
			return nil, errors.New("request body too large")
		}
		return append(data, rest...), nil
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("request body too large")
	}
	return data, nil
}
