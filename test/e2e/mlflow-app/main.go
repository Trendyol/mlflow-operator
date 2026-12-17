package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/lib/pq"
)

type modelTag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type registerModelRequest struct {
	Name    string     `json:"name"`
	Version string     `json:"version"`
	Stage   string     `json:"stage"`
	Tags    []modelTag `json:"tags"`
}

type storedModelVersion struct {
	Name        string     `json:"name"`
	Version     string     `json:"version"`
	Stage       string     `json:"current_stage"`
	Description string     `json:"description"`
	Tags        []modelTag `json:"tags"`
}

type modelStore interface {
	Ping(ctx context.Context) error
	Upsert(ctx context.Context, req registerModelRequest) error
	Delete(ctx context.Context, name string) error
	ListRegisteredNames(ctx context.Context) ([]string, error)
	ListVersions(ctx context.Context, name string) ([]storedModelVersion, error)
	GetVersion(ctx context.Context, name, version string) (*storedModelVersion, error)
	UpdateDescription(ctx context.Context, name, description string) error
	GetDescription(ctx context.Context, name string) (string, error)
}

type memoryStore struct {
	mu           sync.RWMutex
	descriptions map[string]string
	versions     map[string]map[string]storedModelVersion
}

func newMemoryStore() *memoryStore {
	return &memoryStore{
		descriptions: make(map[string]string),
		versions:     make(map[string]map[string]storedModelVersion),
	}
}

func (s *memoryStore) Ping(context.Context) error { return nil }

func (s *memoryStore) Upsert(_ context.Context, req registerModelRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.versions[req.Name] == nil {
		s.versions[req.Name] = make(map[string]storedModelVersion)
	}
	s.versions[req.Name][req.Version] = storedModelVersion{
		Name:    req.Name,
		Version: req.Version,
		Stage:   req.Stage,
		Tags:    req.Tags,
	}
	return nil
}

func (s *memoryStore) Delete(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.versions, name)
	delete(s.descriptions, name)
	return nil
}

func (s *memoryStore) ListRegisteredNames(_ context.Context) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.versions))
	for name := range s.versions {
		names = append(names, name)
	}
	return names, nil
}

func (s *memoryStore) ListVersions(_ context.Context, name string) ([]storedModelVersion, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	vers := s.versions[name]
	out := make([]storedModelVersion, 0, len(vers))
	for _, v := range vers {
		out = append(out, v)
	}
	return out, nil
}

func (s *memoryStore) GetVersion(_ context.Context, name, version string) (*storedModelVersion, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.versions[name][version]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return &v, nil
}

func (s *memoryStore) UpdateDescription(_ context.Context, name, description string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.descriptions[name] = description
	return nil
}

func (s *memoryStore) GetDescription(_ context.Context, name string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.descriptions[name], nil
}

type postgresStore struct {
	db *sql.DB
}

func newPostgresStore(ctx context.Context, dsn string) (*postgresStore, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(5 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, err
	}

	const schemaSQL = `
CREATE TABLE IF NOT EXISTS e2e_registered_models (
	name TEXT PRIMARY KEY,
	description TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS e2e_model_versions (
	name TEXT NOT NULL REFERENCES e2e_registered_models(name) ON DELETE CASCADE,
	version TEXT NOT NULL,
	stage TEXT NOT NULL DEFAULT '',
	tags_json TEXT NOT NULL DEFAULT '[]',
	PRIMARY KEY (name, version)
);`
	if _, err := db.ExecContext(pingCtx, schemaSQL); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &postgresStore{db: db}, nil
}

func (s *postgresStore) Ping(ctx context.Context) error {
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var one int
	return s.db.QueryRowContext(pingCtx, "SELECT 1").Scan(&one)
}

func (s *postgresStore) Upsert(ctx context.Context, req registerModelRequest) error {
	tagsRaw, err := json.Marshal(req.Tags)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO e2e_registered_models (name) VALUES ($1) ON CONFLICT (name) DO NOTHING`,
		req.Name,
	); err != nil {
		return err
	}
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO e2e_model_versions (name, version, stage, tags_json)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (name, version) DO UPDATE SET stage = EXCLUDED.stage, tags_json = EXCLUDED.tags_json`,
		req.Name, req.Version, req.Stage, string(tagsRaw),
	)
	return err
}

func (s *postgresStore) Delete(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM e2e_registered_models WHERE name = $1`, name)
	return err
}

func (s *postgresStore) ListRegisteredNames(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM e2e_registered_models ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (s *postgresStore) ListVersions(ctx context.Context, name string) ([]storedModelVersion, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, version, stage, tags_json FROM e2e_model_versions WHERE name = $1`, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []storedModelVersion
	for rows.Next() {
		var (
			v       storedModelVersion
			tagsRaw string
		)
		if err := rows.Scan(&v.Name, &v.Version, &v.Stage, &tagsRaw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(tagsRaw), &v.Tags)
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *postgresStore) GetVersion(ctx context.Context, name, version string) (*storedModelVersion, error) {
	var (
		v       storedModelVersion
		tagsRaw string
	)
	err := s.db.QueryRowContext(
		ctx,
		`SELECT name, version, stage, tags_json FROM e2e_model_versions WHERE name = $1 AND version = $2`,
		name, version,
	).Scan(&v.Name, &v.Version, &v.Stage, &tagsRaw)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(tagsRaw), &v.Tags)
	return &v, nil
}

func (s *postgresStore) UpdateDescription(ctx context.Context, name, description string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE e2e_registered_models SET description = $1 WHERE name = $2`, description, name)
	return err
}

func (s *postgresStore) GetDescription(ctx context.Context, name string) (string, error) {
	var desc string
	err := s.db.QueryRowContext(ctx, `SELECT description FROM e2e_registered_models WHERE name = $1`, name).Scan(&desc)
	return desc, err
}

func main() {
	if err := run(); err != nil {
		log.Fatalf("mlflow-e2e-app: %v", err)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return errors.New("expected subcommand: 'server' or 'models'")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	switch os.Args[1] {
	case "server":
		return runServer(ctx, os.Args[2:])
	case "models":
		if len(os.Args) < 3 || os.Args[2] != "serve" {
			return errors.New("expected 'models serve'")
		}
		return runModelServe(ctx, os.Args[3:])
	default:
		return errors.New("unsupported subcommand (expected 'server' or 'models')")
	}
}

func runServer(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	host := fs.String("host", "0.0.0.0", "bind host")
	port := fs.Int("port", 5000, "bind port")
	_ = fs.Int("workers", 4, "workers")
	backendURI := fs.String("backend-store-uri", "", "backend store URI")
	_ = fs.Bool("serve-artifacts", false, "serve artifacts")
	_ = fs.Bool("no-serve-artifacts", false, "disable artifact serving")
	_ = fs.Bool("artifacts-only", false, "artifacts only")
	_ = fs.String("artifacts-destination", "", "artifacts destination")
	_ = fs.String("default-artifact-root", "", "default artifact root")
	_ = fs.String("gunicorn-opts", "", "gunicorn opts")

	if err := fs.Parse(args); err != nil {
		return err
	}

	cfgObj, err := loadMountedConfig()
	if err != nil {
		return err
	}

	uri := strings.TrimSpace(*backendURI)
	if uri == "" {
		uri = strings.TrimSpace(os.Getenv("MLFLOW_BACKEND_STORE_URI"))
	}

	var store modelStore
	if strings.HasPrefix(uri, "postgresql://") || strings.HasPrefix(uri, "postgres://") {
		pgStore, err := newPostgresStore(ctx, uri)
		if err != nil {
			return fmt.Errorf("connect postgresql backend: %w", err)
		}
		defer func() { _ = pgStore.db.Close() }()
		store = pgStore
	} else {
		store = newMemoryStore()
	}

	mux := buildServerMux(store, uri, cfgObj)
	return serveHTTP(ctx, fmt.Sprintf("%s:%d", *host, *port), mux)
}

func loadMountedConfig() (map[string]any, error) {
	cfgPath := strings.TrimSpace(os.Getenv("MLFLOW_CONFIG_PATH"))
	if cfgPath == "" {
		cfgPath = "/etc/mlflow/config/mlflow-config.json"
	}
	cleanPath := filepath.Clean(cfgPath)
	if !strings.HasPrefix(cleanPath, "/etc/mlflow/config/") {
		return nil, fmt.Errorf("unexpected config path %q", cleanPath)
	}
	//nolint:gosec // Path is validated against /etc/mlflow/config/ prefix above.
	cfgBytes, err := os.ReadFile(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("read mounted immutable config %s: %w", cleanPath, err)
	}
	var cfgObj map[string]any
	if err := json.Unmarshal(cfgBytes, &cfgObj); err != nil {
		return nil, fmt.Errorf("parse mounted config JSON: %w", err)
	}
	return cfgObj, nil
}

func buildServerMux(store modelStore, uri string, cfgObj map[string]any) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if err := store.Ping(r.Context()); err != nil {
			http.Error(w, "backend unhealthy", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("OK"))
	})

	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = w.Write([]byte("mlflow_e2e_up 1\n"))
	})

	mux.HandleFunc("GET /test/info", func(w http.ResponseWriter, r *http.Request) {
		descName := r.URL.Query().Get("modelDescription")
		var desc string
		if descName != "" {
			desc, _ = store.GetDescription(r.Context(), descName)
		}
		resp := map[string]any{
			"podName":          os.Getenv("HOSTNAME"),
			"backendURISHA256": sha256Hex(uri),
			"customSecretHash": sha256Hex(os.Getenv("CUSTOM_SECRET")),
			"config":           cfgObj,
			"modelDescription": desc,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})

	mux.HandleFunc("POST /test/models", func(w http.ResponseWriter, r *http.Request) {
		var req registerModelRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := store.Upsert(r.Context(), req); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	mux.HandleFunc("DELETE /test/models", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if err := store.Delete(r.Context(), name); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	registerMLflowAPIHandlers(mux, store)
	return mux
}

func registerMLflowAPIHandlers(mux *http.ServeMux, store modelStore) {
	mux.HandleFunc("GET /api/2.0/mlflow/registered-models/search", func(w http.ResponseWriter, r *http.Request) {
		names, err := store.ListRegisteredNames(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		items := make([]map[string]any, 0, len(names))
		for _, n := range names {
			items = append(items, map[string]any{"name": n})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"registered_models": items})
	})

	mux.HandleFunc("GET /api/2.0/mlflow/model-versions/search", func(w http.ResponseWriter, r *http.Request) {
		filter := r.URL.Query().Get("filter")
		name := strings.TrimPrefix(filter, "name='")
		name = strings.TrimSuffix(name, "'")
		vers, err := store.ListVersions(r.Context(), name)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"model_versions": vers})
	})

	mux.HandleFunc("GET /api/2.0/mlflow/model-versions/get", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		version := r.URL.Query().Get("version")
		v, err := store.GetVersion(r.Context(), name, version)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"model_version": v})
	})

	mux.HandleFunc("PATCH /api/2.0/mlflow/registered-models/update", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := store.UpdateDescription(r.Context(), body.Name, body.Description); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"registered_model": map[string]any{
				"name":        body.Name,
				"description": body.Description,
			},
		})
	})
}

func runModelServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	modelURI := fs.String("m", "", "model URI")
	host := fs.String("host", "0.0.0.0", "bind host")
	port := fs.Int("port", 5001, "bind port")
	_ = fs.String("env-manager", "local", "env manager")

	if err := fs.Parse(args); err != nil {
		return err
	}

	trackingURI := strings.TrimSpace(os.Getenv("MLFLOW_TRACKING_URI"))
	if trackingURI == "" {
		return errors.New("MLFLOW_TRACKING_URI must be set")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("OK"))
	})
	mux.HandleFunc("POST /invocations", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"model":       *modelURI,
			"trackingURI": trackingURI,
			"status":      "ok",
		})
	})

	return serveHTTP(ctx, fmt.Sprintf("%s:%d", *host, *port), mux)
}

func serveHTTP(ctx context.Context, addr string, handler http.Handler) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

func sha256Hex(v string) string {
	if v == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:8])
}
