// Package http is the HTTP adapter: chi router, handlers and lifecycle.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/config"
)

// Server holds dependencies for HTTP handlers.
type Server struct {
	app *application.Service
	cfg config.Config
	log *slog.Logger
}

// NewServer wires the server.
func NewServer(pool *pgxpool.Pool, cfg config.Config, log *slog.Logger) *Server {
	return &Server{app: application.NewService(pool), cfg: cfg, log: log}
}

// Router builds the chi router with all contract endpoints (README.md,
// "API contract for automated checks").
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.ClientIPFromRemoteAddr)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	r.Get("/health", s.handleHealth)

	// Datasets and versions.
	r.Post("/datasets", s.handleCreateDataset)
	r.Post("/datasets/{datasetID}/versions", s.handleCreateVersion)
	r.Get("/datasets/{datasetID}/versions", s.handleListVersions)
	r.Get("/datasets/{datasetID}/stats", s.handleDatasetStats)

	// Version operations (custom verbs with a ":" suffix).
	r.Post("/versions/{versionID}/records:bulk", s.handleRecordsBulk)
	r.Get("/versions/{versionID}/records", s.handleListRecords)
	r.Post("/versions/{versionID}/embeddings:bulk", s.handleEmbeddingsBulk)
	r.Post("/versions/{versionID}:publish", s.handlePublishVersion)
	r.Get("/versions/{versionID}/checksum", s.handleVersionChecksum)
	r.Get("/versions/{versionID}/sample", s.handleSample)
	r.Get("/versions/{versionID}/export", s.handleExport)

	// Annotations and vector search.
	r.Post("/records/{recordID}/annotations", s.handleCreateAnnotation)
	r.Post("/search/similar", s.handleSearchSimilar)

	// OpenAPI contract and interactive docs (additive, outside the spec contract).
	r.Get("/openapi.yaml", s.handleOpenAPISpec)
	r.Get("/docs", s.handleDocs)

	return r
}

// Run starts the HTTP server and shuts it down gracefully on SIGINT/SIGTERM.
func (s *Server) Run(ctx context.Context) error {
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", s.cfg.Port),
		Handler:           s.Router(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		s.log.Info("http listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case <-sigCtx.Done():
	case err := <-errCh:
		return err
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.log.Info("shutting down")
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	return nil
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	dbOK := s.app.CheckDatabase(r.Context()) == nil

	w.Header().Set("Content-Type", "application/json")
	if !dbOK {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "degraded", "db": false})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "db": true})
}
