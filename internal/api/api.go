// Package api is the HTTP surface. Identifiers travel in bodies, never in URLs.
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"crypto/rand"

	"github.com/jackc/pgx/v5/pgconn"

	"northfork-golden-record/internal/member"
	"northfork-golden-record/internal/store"
)

const (
	maxBody    = 10 << 20
	maxRecords = 5000
	maxIngests = 4 // concurrent pages; beyond this callers get 429 and back off
)

type Principal struct{ Tenant, Role string }

var tenantPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// ParseKeys reads "tenant:role:key,...". Only key digests are kept in memory.
func ParseKeys(s string) (map[[32]byte]Principal, error) {
	keys := map[[32]byte]Principal{}
	for i, entry := range strings.Split(s, ",") {
		p := strings.SplitN(strings.TrimSpace(entry), ":", 3)
		if len(p) != 3 || !tenantPattern.MatchString(p[0]) || (p[1] != "agent" && p[1] != "admin" && p[1] != "export") || len(p[2]) < 24 {
			return nil, fmt.Errorf("API_KEYS entry %d must be tenant:agent|admin|export:key with a key of 24+ characters", i+1)
		}
		h := sha256.Sum256([]byte(p[2]))
		if _, dup := keys[h]; dup {
			return nil, fmt.Errorf("API_KEYS entry %d reuses a key", i+1)
		}
		keys[h] = Principal{p[0], p[1]}
	}
	return keys, nil
}

type Server struct {
	store   *store.Store
	keys    map[[32]byte]Principal
	log     *slog.Logger
	ingests chan struct{}
	// publicStatus names the one tenant whose counts may be read without a key. Empty means none.
	publicStatus string
	smsSecret    []byte // empty means the SMS export is off; switching it off is the rollback
	metrics      struct{ requests, errors, stored, replayed, dead, rejected atomic.Int64 }
}

func New(s *store.Store, keys map[[32]byte]Principal, log *slog.Logger) *Server {
	return &Server{store: s, keys: keys, log: log, ingests: make(chan struct{}, maxIngests)}
}

// PublishStatus opens GET /admin/status, and nothing else, for one tenant. For synthetic demos.
func (s *Server) PublishStatus(tenant string) { s.publicStatus = tenant }

// EnableSMSExport opens POST /v1/exports/sms. The secret keys the opaque tokens in the file.
func (s *Server) EnableSMSExport(secret string) { s.smsSecret = []byte(secret) }

type ctxKey struct{}

type scope struct {
	requestID string
	who       Principal
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /metrics", s.prometheus)
	mux.HandleFunc("POST /v1/ingest/members", s.auth("admin", s.ingest("members")))
	mux.HandleFunc("POST /v1/ingest/claims", s.auth("admin", s.ingest("claims")))
	mux.HandleFunc("POST /v1/members/search", s.auth("agent", s.search))
	mux.HandleFunc("POST /v1/members/lookup", s.auth("agent", s.lookup))
	mux.HandleFunc("GET /admin/status", s.statusRoute())
	mux.HandleFunc("POST /v1/exports/sms", s.auth("export", s.exportSMS))
	mux.HandleFunc("GET /admin/exports", s.auth("admin", s.exports))
	mux.HandleFunc("GET /admin/duplicates", s.auth("admin", s.duplicates))
	mux.HandleFunc("GET /admin/dead-letters", s.auth("admin", s.deadLetters))
	mux.HandleFunc("GET /admin/audit", s.auth("admin", s.audit))
	return s.observe(mux)
}

type recorder struct {
	http.ResponseWriter
	code int
}

func (r *recorder) WriteHeader(c int) { r.code = c; r.ResponseWriter.WriteHeader(c) }

// observe logs the route pattern, never the raw path, query or body: any of those could hold PHI.
func (s *Server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		sc := &scope{requestID: hex.EncodeToString(b)}
		w.Header().Set("X-Request-Id", sc.requestID)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		rec := &recorder{w, 200}
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, sc))
		defer func() {
			if p := recover(); p != nil {
				fail(rec, 500, "internal_error")
				s.log.Error("panic", "request_id", sc.requestID, "type", fmt.Sprintf("%T", p))
			}
			s.metrics.requests.Add(1)
			if rec.code >= 500 {
				s.metrics.errors.Add(1)
			}
			route := r.Pattern
			if route == "" {
				route = "unmatched"
			}
			s.log.Info("request", "request_id", sc.requestID, "route", route, "status", rec.code,
				"tenant", sc.who.Tenant, "role", sc.who.Role, "duration_ms", time.Since(start).Milliseconds())
		}()
		next.ServeHTTP(rec, r)
	})
}

type handler func(http.ResponseWriter, *http.Request, Principal)

// auth takes the tenant from the credential only; no request field can choose it.
// Basic auth (key as password) exists so /admin/status opens in a browser.
func (s *Server) auth(role string, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			_, key, _ = r.BasicAuth()
		}
		who, known := s.keys[sha256.Sum256([]byte(key))]
		if !known {
			w.Header().Set("WWW-Authenticate", `Basic realm="golden-record"`)
			fail(w, 401, "unauthorized")
			return
		}
		r.Context().Value(ctxKey{}).(*scope).who = who
		if who.Role != role && who.Role != "admin" { // each key opens its own routes; admin opens all
			fail(w, 403, "forbidden")
			return
		}
		h(w, r, who)
	}
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	if wantsHTML(r) {
		page(w, indexPage, nil)
		return
	}
	reply(w, 200, map[string]any{
		"service": "northfork-golden-record", "data": "synthetic only",
		"open":   []string{"GET /healthz", "GET /readyz", "GET /metrics"},
		"agent":  []string{"POST /v1/members/search", "POST /v1/members/lookup"},
		"export": []string{"POST /v1/exports/sms"},
		"admin":  []string{"POST /v1/ingest/members", "POST /v1/ingest/claims", "GET /admin/status", "GET /admin/duplicates", "GET /admin/dead-letters", "GET /admin/audit", "GET /admin/exports"},
		"auth":   "Authorization: Bearer <key>, or HTTP Basic with the key as the password",
	})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if s.store.Ping(ctx) != nil {
		fail(w, 503, "database_unavailable")
		return
	}
	reply(w, 200, map[string]string{"status": "ready"})
}

func (s *Server) prometheus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	m := &s.metrics
	for _, c := range []struct {
		name string
		v    *atomic.Int64
	}{{"http_requests_total", &m.requests}, {"http_errors_total", &m.errors}, {"ingest_records_stored_total", &m.stored},
		{"ingest_records_replayed_total", &m.replayed}, {"ingest_dead_letters_total", &m.dead}, {"ingest_rejected_busy_total", &m.rejected}} {
		fmt.Fprintf(w, "# TYPE golden_%s counter\ngolden_%s %d\n", c.name, c.name, c.v.Load())
	}
}

var sourcePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

func (s *Server) ingest(kind string) handler {
	return func(w http.ResponseWriter, r *http.Request, who Principal) {
		select {
		case s.ingests <- struct{}{}:
			defer func() { <-s.ingests }()
		default:
			s.metrics.rejected.Add(1)
			w.Header().Set("Retry-After", "2")
			fail(w, 429, "ingest_busy")
			return
		}
		source := r.Header.Get("X-Source")
		if source == "" {
			source = "veridian"
		}
		if !sourcePattern.MatchString(source) {
			fail(w, 400, "invalid_source")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			fail(w, 413, "body_too_large_or_unreadable")
			return
		}
		run, err := s.IngestPage(r.Context(), who.Tenant, source, kind, body)
		if errors.Is(err, errBadPage) {
			fail(w, 400, "invalid_page")
			return
		}
		if err != nil {
			s.internal(w, r, err)
			return
		}
		reply(w, 200, run)
	}
}

var errBadPage = errors.New("invalid_page")

// IngestPage accepts one export page exactly as the source API returns it.
func (s *Server) IngestPage(ctx context.Context, tenant, source, kind string, body []byte) (store.Run, error) {
	var page struct {
		Snapshot string             `json:"snapshot_date"`
		Data     *[]json.RawMessage `json:"data"`
	}
	if json.Unmarshal(body, &page) != nil || page.Data == nil || len(*page.Data) > maxRecords {
		return store.Run{}, errBadPage
	}
	if page.Snapshot != "" {
		if _, err := time.Parse(time.DateOnly, page.Snapshot); err != nil {
			return store.Run{}, errBadPage // one bad header must not dead-letter every record
		}
	}
	run, err := s.store.Ingest(ctx, tenant, source, kind, page.Snapshot, *page.Data)
	if err != nil {
		return run, err
	}
	s.metrics.stored.Add(int64(run.Stored))
	s.metrics.replayed.Add(int64(run.Replayed))
	s.metrics.dead.Add(int64(run.DeadLettered))
	s.log.Info("ingest", "run_id", run.ID, "tenant", tenant, "source", source, "kind", kind, "received", run.Received,
		"stored", run.Stored, "replayed", run.Replayed, "created", run.Created, "changed", run.Changed, "dead_lettered", run.DeadLettered)
	return run, nil
}

// memberView is the minimum agents and care managers need. Detail is admin-only.
type memberView struct {
	ID          string   `json:"id"`
	FirstName   string   `json:"first_name"`
	LastName    string   `json:"last_name"`
	Phone       string   `json:"phone,omitempty"`
	Language    string   `json:"preferred_language"`
	QueueStatus string   `json:"queue_status"`
	Priority    int      `json:"priority"`
	OpenGaps    []string `json:"open_gaps"`
	PendingGaps []string `json:"pending_gaps"`
	Flags       []string `json:"flags"`
	Detail      *detail  `json:"detail,omitempty"`
}

type detail struct {
	Source   string        `json:"source"`
	SourceID string        `json:"source_id"`
	Version  int           `json:"version"`
	Record   member.Golden `json:"record"`
}

func view(m store.Member, who Principal) memberView {
	g := m.Golden
	v := memberView{m.ID, g.FirstName, g.LastName, g.Phone, g.Language, g.Status, g.Priority, g.OpenGaps, g.PendingGaps, g.Flags, nil}
	if who.Role == "admin" {
		v.Detail = &detail{m.Source, m.SourceID, m.Version, g}
	} else if g.Status == member.StatusExcluded {
		v.Phone = "" // nobody working a queue needs the number of someone they must not call
	}
	return v
}

func (s *Server) search(w http.ResponseWriter, r *http.Request, who Principal) {
	var q struct {
		CareManager     string `json:"care_manager"`
		Gap             string `json:"gap"`
		QueueStatus     string `json:"queue_status"`
		IncludeExcluded bool   `json:"include_excluded"`
		Limit           int    `json:"limit"`
		Offset          int    `json:"offset"`
	}
	if !decode(w, r, &q) {
		return
	}
	if q.IncludeExcluded && who.Role != "admin" {
		fail(w, 403, "include_excluded_requires_admin")
		return
	}
	if q.Limit == 0 {
		q.Limit = 50
	}
	if q.Limit < 1 || q.Limit > 200 || q.Offset < 0 {
		fail(w, 400, "limit_must_be_1_to_200_and_offset_not_negative")
		return
	}
	rows, total, err := s.store.Search(r.Context(), who.Tenant, store.Filter{CareManager: q.CareManager,
		Gap: strings.ToUpper(q.Gap), Status: q.QueueStatus, IncludeExcluded: q.IncludeExcluded, Limit: q.Limit, Offset: q.Offset})
	if err != nil {
		s.internal(w, r, err)
		return
	}
	out := make([]memberView, len(rows))
	for i, m := range rows {
		out[i] = view(m, who)
	}
	reply(w, 200, map[string]any{"total": total, "limit": q.Limit, "offset": q.Offset, "members": out})
}

func (s *Server) lookup(w http.ResponseWriter, r *http.Request, who Principal) {
	var q struct {
		ID       string `json:"id"`
		Source   string `json:"source"`
		SourceID string `json:"source_id"`
	}
	if !decode(w, r, &q) {
		return
	}
	if q.Source == "" {
		q.Source = "veridian"
	}
	if (q.ID == "") == (q.SourceID == "") {
		fail(w, 400, "give_exactly_one_of_id_or_source_id")
		return
	}
	m, err := s.store.Lookup(r.Context(), who.Tenant, q.ID, q.Source, q.SourceID)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, 404, "not_found") // same answer whether absent or another tenant's
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	reply(w, 200, view(m, who))
}

func (s *Server) statusRoute() http.HandlerFunc {
	private := s.auth("admin", s.status)
	return func(w http.ResponseWriter, r *http.Request) {
		if s.publicStatus != "" && r.Header.Get("Authorization") == "" {
			s.status(w, r, Principal{Tenant: s.publicStatus, Role: "public"})
			return
		}
		private(w, r)
	}
}

// status holds counts only, never a member's details.
func (s *Server) status(w http.ResponseWriter, r *http.Request, who Principal) {
	st, err := s.store.Status(r.Context(), who.Tenant)
	if err == nil && wantsHTML(r) {
		page(w, statusPage, map[string]any{"Tenant": who.Tenant, "S": st})
		return
	}
	s.result(w, r, map[string]any{"tenant": who.Tenant, "counts": st}, err)
}

// exportSMS returns the vendor file. The body depends only on golden values, so re-runs match byte for byte.
func (s *Server) exportSMS(w http.ResponseWriter, r *http.Request, who Principal) {
	if len(s.smsSecret) == 0 {
		fail(w, 404, "sms_export_disabled")
		return
	}
	file, run, err := s.store.ExportSMS(r.Context(), who.Tenant, who.Role, s.smsSecret)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.log.Info("sms export", "export_id", run.ID, "tenant", who.Tenant, "rows", run.Rows, "file_sha256", run.SHA256)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="sms_export.csv"`)
	w.Header().Set("X-Export-Id", run.ID)
	w.Header().Set("X-Content-SHA256", run.SHA256)
	_, _ = w.Write(file)
}

func (s *Server) exports(w http.ResponseWriter, r *http.Request, who Principal) {
	out, err := s.store.Exports(r.Context(), who.Tenant)
	s.result(w, r, map[string]any{"sms_export_enabled": len(s.smsSecret) > 0, "exports": out}, err)
}

func (s *Server) duplicates(w http.ResponseWriter, r *http.Request, who Principal) {
	out, err := s.store.Duplicates(r.Context(), who.Tenant)
	s.result(w, r, map[string]any{"candidates": out}, err)
}

func (s *Server) deadLetters(w http.ResponseWriter, r *http.Request, who Principal) {
	out, err := s.store.DeadLetters(r.Context(), who.Tenant)
	s.result(w, r, map[string]any{"dead_letters": out}, err)
}

func (s *Server) audit(w http.ResponseWriter, r *http.Request, who Principal) {
	action := r.URL.Query().Get("action")
	if action != "" && action != "created" && action != "merged" && action != "excluded" {
		fail(w, 400, "action_must_be_created_merged_or_excluded")
		return
	}
	out, err := s.store.Audit(r.Context(), who.Tenant, action)
	s.result(w, r, map[string]any{"events": out}, err)
}

func (s *Server) result(w http.ResponseWriter, r *http.Request, v any, err error) {
	if err != nil {
		s.internal(w, r, err)
		return
	}
	reply(w, 200, v)
}

// internal logs only the SQLSTATE: Postgres messages can quote row values.
func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	code := "none"
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		code = pg.Code
	}
	s.log.Error("request failed", "request_id", r.Context().Value(ctxKey{}).(*scope).requestID, "sqlstate", code, "type", fmt.Sprintf("%T", err))
	fail(w, 500, "internal_error")
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		fail(w, 400, "invalid_json_body")
		return false
	}
	return true
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	_ = e.Encode(v)
}

func fail(w http.ResponseWriter, code int, reason string) {
	reply(w, code, map[string]string{"error": reason})
}
