// internal/server/server.go
package server

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"time"
)

type Server struct {
	handlers *Handlers
	uiFS     fs.FS // nil until UI is embedded
}

func New(h *Handlers, uiFS fs.FS) *Server {
	return &Server{handlers: h, uiFS: uiFS}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/me", Me)
	mux.HandleFunc("/api/status", s.handlers.Status)
	mux.HandleFunc("/api/history", s.handlers.History)
	mux.HandleFunc("/api/config", s.handlers.Config)
	mux.HandleFunc("/api/workloads/logs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.handlers.WorkloadLogs(w, r)
		} else {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/api/silences", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			s.handlers.Silences(w, r)
		case http.MethodPost:
			s.handlers.CreateSilence(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/api/silences/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			s.handlers.DeleteSilence(w, r)
		} else {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	mux.HandleFunc("/api/incidents", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.handlers.ListIncidents(w, r)
		} else {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/api/incidents/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.handlers.GetIncident(w, r)
		} else {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// MCP server (Streamable HTTP) for external diagnostic tools.
	if s.handlers.mcp != nil {
		if s.handlers.mcpAuth != nil {
			s.handlers.mcpAuth.RegisterRoutes(mux)
			mux.Handle("/mcp", s.handlers.mcpAuth.Wrap(s.handlers.mcp))
		} else {
			mux.Handle("/mcp", s.handlers.mcp)
		}
	}

	if s.uiFS != nil {
		fileServer := http.FileServer(http.FS(s.uiFS))
		mux.Handle("/", spaHandler{fileServer: fileServer, uiFS: s.uiFS})
	}

	return mux
}

func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	srv := &http.Server{
		Addr:         addr,
		Handler:      s.Handler(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  90 * time.Second,
	}
	log.Printf("server: listening on %s", addr)

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return err
		}
		return nil
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// spaHandler serves static files and falls back to index.html for SPA routing.
type spaHandler struct {
	fileServer http.Handler
	uiFS       fs.FS
}

func (h spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "."
	}
	f, err := h.uiFS.Open(name)
	if err != nil {
		// File not found — serve index.html for client-side routing
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/"
		h.fileServer.ServeHTTP(w, r2)
		return
	}
	f.Close()
	h.fileServer.ServeHTTP(w, r)
}
