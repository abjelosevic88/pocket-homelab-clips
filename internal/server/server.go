// Package server wires the HTTP API, auth and the embedded SPA.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"golang.org/x/crypto/bcrypt"

	"github.com/abjelosevic88/pocket-homelab-clips/internal/config"
	"github.com/abjelosevic88/pocket-homelab-clips/internal/store"
	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// Version is injected at build time.
var Version = "dev"

// Server holds dependencies.
type Server struct {
	cfg      *config.Config
	store    *store.Store
	log      *slog.Logger
	webFS    fs.FS
	started  time.Time
	requests atomic.Int64
	errors   atomic.Int64
	http     *http.Client

	oidcMu sync.Mutex
	oidc   *oidcProvider

	core     *core.Client
	coreMu   sync.Mutex
	coreOK   bool
	coreErr  string
	resolved map[string]resolvedURL

	captureMu sync.Mutex // one quick capture at a time, so a retry finds the first one's receipt
}

type resolvedURL struct {
	url string
	at  time.Time
}

// New creates a server.
func New(cfg *config.Config, st *store.Store, log *slog.Logger, webFS fs.FS) *Server {
	return &Server{cfg: cfg, store: st, log: log, webFS: webFS, started: time.Now(), http: &http.Client{Timeout: 6 * time.Second},
		oidc:     &oidcProvider{issuerURL: cfg.OIDCIssuer},
		core:     core.New(cfg.CoreURL, core.Options{DB: st.DB, TokenFile: cfg.DataDir + "/core.token"}),
		resolved: map[string]resolvedURL{}}
}

// Bootstrap seeds the first admin (if configured) and demo data, and starts
// the retention janitor.
func (s *Server) Bootstrap(ctx context.Context) error {
	if err := s.core.Start(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(s.cfg.ImagesDir, 0o755); err != nil {
		return fmt.Errorf("images dir: %w", err)
	}
	n, err := s.store.CountUsers(ctx)
	if err != nil {
		return err
	}
	if n == 0 && s.cfg.AuthMode == "local" && s.cfg.AdminEmail != "" && s.cfg.AdminPassword != "" {
		if len(s.cfg.AdminPassword) < 8 {
			return errors.New("ADMIN_PASSWORD must be at least 8 characters")
		}
		h, _ := bcrypt.GenerateFromPassword([]byte(s.cfg.AdminPassword), bcrypt.DefaultCost)
		u := &store.User{Email: s.cfg.AdminEmail, Name: s.cfg.AdminName, PasswordHash: string(h), Role: "admin"}
		if err := s.store.CreateUser(ctx, u); err != nil {
			return err
		}
		st, _ := s.store.GetSettings(ctx)
		st.SetupComplete = true
		if err := s.store.SaveSettings(ctx, st); err != nil {
			return err
		}
		s.log.Info("admin user created from environment", "email", u.Email)
	}
	if s.cfg.DemoData {
		if err := s.seedDemo(ctx); err != nil {
			return err
		}
	}
	_ = s.store.PurgeSessions(ctx)
	go s.janitor(ctx)
	if s.core.Configured() {
		go s.coreLoop(ctx)
	}
	return nil
}

// ---- Pocket Core ----

// coreLoop registers with Core on start (retrying until it answers) and
// re-registers every 30 minutes so version and last-seen stay fresh.
func (s *Server) coreLoop(ctx context.Context) {
	wait := 5 * time.Second
	for {
		err := s.registerWithCore(ctx)
		s.coreMu.Lock()
		s.coreOK, s.coreErr = err == nil, ""
		if err != nil {
			s.coreErr = err.Error()
		}
		s.coreMu.Unlock()
		if err != nil {
			s.log.Warn("pocket core: registration failed, retrying", "err", err, "in", wait.String())
		} else {
			wait = 30 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if err != nil && wait < 5*time.Minute {
			wait *= 2
		}
	}
}

func (s *Server) registerWithCore(ctx context.Context) error {
	m := core.Manifest{
		Slug: "clips", Name: "Pocket Clips", Category: "Tools",
		Description: "Clipboard history, snippets and quicklinks as a small self-hosted server, searchable from every device.",
		Icon:        "/favicon.svg", Version: Version,
		URL: s.cfg.CoreAppURL, PublicURL: s.cfg.BaseURL, HealthPath: "/healthz", EnvPrefix: "CLIPS",
		Publishes: []string{"clips.clip_created", "clips.snippet_created", "clips.quicklink_created"},
		// Pocket Move: snippets and quicklinks out and in (links.go); Register adds move:export / move:import.
		Portable: portable,
		// Search, widget and quick capture for snippets only (links.go); Register adds the pocket:* offers.
		Capabilities: capabilities,
		// Pocket Insights reads the listed fields only (records.go).
		Offers: []core.Offer{records.Offer()},
	}
	// Ask Core for a relying-party client so "Sign in with Pocket Core" needs no configuration.
	if s.cfg.BaseURL != "" {
		m.OIDC = &core.OIDCRequest{RedirectURIs: []string{s.oidcCallbackURL()}}
	}
	reg, err := s.core.Register(ctx, s.cfg.CoreRegistrationKey, m)
	if err != nil {
		return err
	}
	if reg.Token != "" {
		s.log.Info("pocket core: registered, app token stored", "core", s.cfg.CoreURL)
	} else {
		s.log.Debug("pocket core: re-registered", "core", s.cfg.CoreURL)
	}
	return nil
}

// publish persists an event locally; the SDK retries network delivery.

// resolveSibling asks Core where a sibling app lives (cached a minute) so the
// *_URL settings may stay empty on a box with Core.
func (s *Server) resolveSibling(ctx context.Context, slug string) string {
	if !s.core.Configured() {
		return ""
	}
	s.coreMu.Lock()
	if r, ok := s.resolved[slug]; ok && time.Since(r.at) < time.Minute {
		s.coreMu.Unlock()
		return r.url
	}
	s.coreMu.Unlock()
	url := ""
	if res, err := s.core.Resolve(ctx, slug); err == nil {
		url = res.URL
	}
	s.coreMu.Lock()
	s.resolved[slug] = resolvedURL{url: url, at: time.Now()}
	s.coreMu.Unlock()
	return url
}

// coreStatus summarises the Pocket Core link for the About page.
func (s *Server) coreStatus() map[string]any {
	s.coreMu.Lock()
	defer s.coreMu.Unlock()
	return map[string]any{"configured": s.core.Configured(), "url": s.cfg.CoreURL, "registered": s.coreOK, "error": s.coreErr}
}

// janitor applies the clip retention policy on a timer.
func (s *Server) janitor(ctx context.Context) {
	run := func() {
		st, err := s.store.GetSettings(ctx)
		if err != nil {
			return
		}
		n, files, err := s.store.PurgeClips(ctx, st.ClipRetentionDays, st.MaxClips)
		if err != nil {
			s.log.Warn("purge clips", "err", err)
			return
		}
		s.removeImages(files)
		if n > 0 {
			s.log.Info("purged clips", "removed", n, "retention_days", st.ClipRetentionDays, "max_clips", st.MaxClips)
		}
	}
	run()
	t := time.NewTicker(s.cfg.PurgeInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

// removeImages deletes image files whose clip rows are gone. Files are
// content-addressed and may back another user's clip too, so a file still
// referenced by any row stays.
func (s *Server) removeImages(files []string) {
	for _, f := range files {
		if f == "" || strings.ContainsAny(f, "/\\") {
			continue
		}
		if s.store.ImageInUse(context.Background(), f) {
			continue
		}
		_ = os.Remove(filepath.Join(s.cfg.ImagesDir, f))
	}
}

// Router builds the chi router.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	if s.cfg.TrustProxy {
		r.Use(middleware.RealIP)
	}
	r.Use(middleware.RequestID)
	r.Use(s.logging)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Compress(5))
	r.Use(middleware.Timeout(60 * time.Second))

	r.Get("/pocket-ask.js", s.core.AskWidget("clips"))
	r.Get("/healthz", s.handleHealth)
	r.Get("/readyz", s.handleReady)
	r.Get("/api/health", s.handleHealth)
	if s.cfg.MetricsEnabled {
		r.Get("/metrics", s.handleMetrics)
	}

	// Quicklink redirect: /go/<keyword or id>?q=… — usable as a browser search engine.
	r.With(s.requireAuth).Get("/go/{key}", s.handleGo)

	r.Route("/api/v1", func(r chi.Router) {
		r.Post("/auth/login", s.handleLogin)
		r.Post("/auth/setup", s.handleSetup)
		r.Get("/auth/status", s.handleAuthStatus)
		r.Get("/auth/oidc/start", s.handleOIDCStart)
		r.Get("/auth/oidc/callback", s.handleOIDCCallback)

		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Post("/auth/logout", s.handleLogout)
			r.Get("/auth/me", s.handleMe)
			r.Put("/auth/me", s.handleUpdateMe)

			r.Get("/dashboard", s.handleDashboard)
			r.Get("/search", s.handleSearch)
			r.Get("/folders", s.handleFolders)

			r.Get("/clips", s.handleListClips)
			r.Post("/clips", s.handleCreateClip)
			r.Delete("/clips", s.handleClearClips)
			r.Get("/clips/{id}", s.handleGetClip)
			r.Put("/clips/{id}", s.handleUpdateClip)
			r.Delete("/clips/{id}", s.handleDeleteClip)
			r.Post("/clips/{id}/touch", s.handleTouchClip)
			r.Get("/clips/{id}/image", s.handleClipImage)
			r.Get("/clips/{id}/raw", s.handleClipRaw)

			r.Get("/snippets", s.handleListSnippets)
			r.Post("/snippets", s.handleCreateSnippet)
			r.Get("/snippets/expand", s.handleExpandByKeyword)
			r.Post("/snippets/expand", s.handleExpandByKeyword)
			r.Get("/snippets/{id}", s.handleGetSnippet)
			r.Put("/snippets/{id}", s.handleUpdateSnippet)
			r.Delete("/snippets/{id}", s.handleDeleteSnippet)
			r.Post("/snippets/{id}/expand", s.handleExpandSnippet)

			r.Get("/quicklinks", s.handleListQuicklinks)
			r.Post("/quicklinks", s.handleCreateQuicklink)
			r.Get("/quicklinks/{id}", s.handleGetQuicklink)
			r.Put("/quicklinks/{id}", s.handleUpdateQuicklink)
			r.Delete("/quicklinks/{id}", s.handleDeleteQuicklink)
			r.Post("/quicklinks/{id}/open", s.handleOpenQuicklink)

			r.Get("/export", s.handleExport)
			r.Post("/import", s.handleImport)
			r.Get(strings.TrimPrefix(core.PortablePath, "/api/v1"), portable.Handler())
			// Pocket Insights: the listed fields only (records.go), under pocket:records.
			r.Get(strings.TrimPrefix(core.RecordsPath, "/api/v1"), s.handleRecords)

			// What Pocket Search and Hub ask every app (capabilities in links.go): snippets only.
			r.Get(strings.TrimPrefix(core.SearchPath, "/api/v1"), core.SearchHandler(s.pocketSearch))
			r.Get(strings.TrimPrefix(core.WidgetPath, "/api/v1"), core.WidgetHandler(s.pocketWidget))
			r.Post(strings.TrimPrefix(core.CapturePath, "/api/v1"), capabilities.Capture.CaptureHandler(s.pocketCapture))

			r.Get("/users", s.handleListUsers)
			r.Post("/users", s.handleCreateUser)
			r.Put("/users/{id}", s.handleUpdateUser)
			r.Delete("/users/{id}", s.handleDeleteUser)

			r.Get("/settings", s.handleGetSettings)
			r.Put("/settings", s.handlePutSettings)
			r.Get("/settings/system", s.handleSystemInfo)

			r.Get("/tokens", s.handleListTokens)
			r.Post("/tokens", s.handleCreateToken)
			r.Delete("/tokens/{id}", s.handleDeleteToken)

			r.Get("/backup", s.handleBackup)
		})
	})

	r.NotFound(s.handleSPA)
	return r
}

// ---------- helpers ----------

func (s *Server) logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		s.requests.Add(1)
		if ww.Status() >= 500 {
			s.errors.Add(1)
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			return
		}
		s.log.Debug("http", "method", r.Method, "path", r.URL.Path, "status", ww.Status(), "dur", time.Since(start).String(), "ip", r.RemoteAddr)
	})
}

type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{Error: msg})
}

func (s *Server) fail(w http.ResponseWriter, err error, context string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, store.ErrConflict):
		writeErr(w, http.StatusConflict, "already exists")
		return
	}
	s.log.Error(context, "err", err)
	writeErr(w, http.StatusInternalServerError, context+": "+err.Error())
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 32<<20))
	return dec.Decode(v)
}

// decodeKeys decodes JSON into v and also reports which top-level keys were
// present, so PUT handlers can tell "not sent" from "sent empty".
func decodeKeys(r *http.Request, v any) (map[string]bool, error) {
	b, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	keys := make(map[string]bool, len(raw))
	for k := range raw {
		keys[k] = true
	}
	return keys, json.Unmarshal(b, v)
}

func idParam(r *http.Request, name string) int64 {
	n, _ := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	return n
}

func queryInt(r *http.Request, name string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(name))
	return n
}

func queryBool(r *http.Request, name string) bool {
	v := strings.ToLower(r.URL.Query().Get(name))
	return v == "1" || v == "true" || v == "yes"
}

// ---------- health / metrics ----------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"core_outbox": s.coreOutboxHealth(r.Context()), "status": "ok", "version": Version, "uptime": time.Since(s.started).Round(time.Second).String()})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DB.PingContext(r.Context()); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	counts := s.store.Counts(ctx)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintf(w, "# HELP pocket_clips_info Build info.\n# TYPE pocket_clips_info gauge\npocket_clips_info{version=%q} 1\n", Version)
	fmt.Fprintf(w, "# HELP pocket_clips_uptime_seconds Process uptime.\n# TYPE pocket_clips_uptime_seconds gauge\npocket_clips_uptime_seconds %d\n", int(time.Since(s.started).Seconds()))
	fmt.Fprintf(w, "# HELP pocket_clips_http_requests_total HTTP requests served.\n# TYPE pocket_clips_http_requests_total counter\npocket_clips_http_requests_total %d\n", s.requests.Load())
	fmt.Fprintf(w, "# HELP pocket_clips_http_errors_total HTTP 5xx responses.\n# TYPE pocket_clips_http_errors_total counter\npocket_clips_http_errors_total %d\n", s.errors.Load())
	fmt.Fprintf(w, "# HELP pocket_clips_rows Rows per table.\n# TYPE pocket_clips_rows gauge\n")
	for k, v := range counts {
		fmt.Fprintf(w, "pocket_clips_rows{table=%q} %d\n", k, v)
	}
}

// ---------- static / SPA ----------

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if s.webFS == nil {
		http.Error(w, "web UI not built (run `make web`)", http.StatusNotFound)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	if f, err := s.webFS.Open(path); err == nil {
		f.Close()
		if strings.HasPrefix(path, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.FileServerFS(s.webFS).ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	r.URL.Path = "/"
	http.FileServerFS(s.webFS).ServeHTTP(w, r)
}
