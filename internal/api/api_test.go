package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"northfork-golden-record/internal/store"
)

const (
	admin  = "test-admin-key-000000000001"
	agent  = "test-agent-key-000000000001"
	vendor = "test-export-key-00000000001"
	other  = "test-other-key-000000000001"
)

type env struct {
	t    *testing.T
	url  string
	logs *bytes.Buffer
	db   string
	app  *Server
}

// setup gives each test its own schema in TEST_DATABASE_URL. The role must not be
// a superuser, or the row-level security test would prove nothing.
func setup(t *testing.T) *env {
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema := "t_" + strings.ToLower(t.Name())
	if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE; CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	db := base + "&search_path=" + schema
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // migrations must be re-runnable
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if bypass, err := st.BypassesRLS(ctx); err != nil || bypass {
		t.Fatalf("test role must respect RLS (bypass=%v err=%v)", bypass, err)
	}
	keys, err := ParseKeys("northfork:admin:" + admin + ",northfork:agent:" + agent + ",northfork:export:" + vendor + ",other-aco:admin:" + other)
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	app := New(st, keys, slog.New(slog.NewJSONHandler(logs, nil)))
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(func() {
		srv.Close()
		st.Close()
		_, _ = conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		conn.Close(ctx)
	})
	return &env{t, srv.URL, logs, db, app}
}

func (e *env) do(key, method, path, body string, want int) map[string]any {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode != want {
		e.t.Fatalf("%s %s: got %d want %d: %v", method, path, res.StatusCode, want, out)
	}
	return out
}

func (e *env) loadExports(order ...string) {
	e.t.Helper()
	for _, name := range order {
		body, err := os.ReadFile("../../data/" + name + ".json")
		if err != nil {
			e.t.Fatal(err)
		}
		kind := "members"
		if name == "recent_claims" {
			kind = "claims"
		}
		e.do(admin, "POST", "/v1/ingest/"+kind, string(body), 200)
	}
}

// snapshot is every golden value and version, keyed by source id.
func (e *env) snapshot(withVersion bool) map[string]string {
	e.t.Helper()
	out := map[string]string{}
	res := e.do(admin, "POST", "/v1/members/search", `{"include_excluded":true,"limit":200}`, 200)
	for _, m := range res["members"].([]any) {
		d := m.(map[string]any)["detail"].(map[string]any)
		rec, _ := json.Marshal(d["record"])
		out[d["source_id"].(string)] = string(rec)
		if withVersion {
			out[d["source_id"].(string)] += fmt.Sprint(d["version"])
		}
	}
	return out
}

func same(a, b map[string]string) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

var exports = []string{"members_page_1", "members_page_2", "members_page_3", "recent_claims"}

func TestReplayChangesNothing(t *testing.T) {
	e := setup(t)
	e.loadExports(exports...)
	before := e.snapshot(true)
	events := len(e.do(admin, "GET", "/admin/audit", "", 200)["events"].([]any))
	e.loadExports(exports...)
	e.loadExports("members_page_2")
	if len(before) != 112 || !same(before, e.snapshot(true)) {
		t.Fatalf("replay changed values or versions (members=%d)", len(before))
	}
	if got := len(e.do(admin, "GET", "/admin/audit", "", 200)["events"].([]any)); got != events {
		t.Fatal("replay wrote audit events")
	}
	c := e.do(admin, "GET", "/admin/status", "", 200)["counts"].(map[string]any)
	if c["source_records"] != 112.0 || c["claims"] != 4.0 || c["by_queue_status"].(map[string]any)["excluded"] != 14.0 {
		t.Fatalf("%v", c)
	}
}

func TestArrivalOrderDoesNotMatter(t *testing.T) {
	late := `{"snapshot_date":"2026-12-01","data":[{"mbr_id":"SYN-M-783153","first_name":"Stale","phone":"(816) 555-0999","outreach_opt_out":"no","last_contact_at":"2026-11-01T00:00:00Z","last_contact_outcome":"reached"}]}`
	e := setup(t)
	e.loadExports(exports...)
	e.do(admin, "POST", "/v1/ingest/members", late, 200)
	want := e.snapshot(false)
	if strings.Contains(want["SYN-M-783153"], "Stale") || !strings.Contains(want["SYN-M-783153"], "reached") {
		t.Fatal("late record must not overwrite newer demographics, but its contact outcome is the newest known")
	}
	if _, err := pgx.Connect(context.Background(), e.db); err != nil {
		t.Fatal(err)
	}
	conn, _ := pgx.Connect(context.Background(), e.db)
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), `TRUNCATE golden_members, source_records, claims, audit_events, ingest_runs`); err != nil {
		t.Fatal(err)
	}
	e.do(admin, "POST", "/v1/ingest/members", late, 200)
	e.loadExports("recent_claims", "members_page_3", "members_page_1", "members_page_2") // claims before members
	if !same(want, e.snapshot(false)) {
		t.Fatal("arrival order changed golden values")
	}
}

func TestConcurrentReplaysAreSafe(t *testing.T) {
	e := setup(t)
	body, _ := os.ReadFile("../../data/members_page_1.json")
	var wg sync.WaitGroup
	for range maxIngests {
		wg.Go(func() {
			req, _ := http.NewRequest("POST", e.url+"/v1/ingest/members", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+admin)
			if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 200 {
				t.Errorf("ingest failed: %v", err)
			}
		})
	}
	wg.Wait()
	for id, v := range e.snapshot(true) {
		if !strings.HasSuffix(v, "}1") {
			t.Fatalf("%s: concurrent replay bumped a version", id)
		}
	}
}

func TestTenantIsolation(t *testing.T) {
	e := setup(t)
	e.loadExports("members_page_1")
	found := e.do(admin, "POST", "/v1/members/lookup", `{"source_id":"SYN-M-783153"}`, 200)
	e.do(other, "POST", "/v1/members/lookup", `{"source_id":"SYN-M-783153"}`, 404)
	e.do(other, "POST", "/v1/members/lookup", fmt.Sprintf(`{"id":%q}`, found["id"]), 404)
	if n := e.do(other, "POST", "/v1/members/search", `{"include_excluded":true}`, 200)["total"]; n != 0.0 {
		t.Fatalf("other tenant sees %v members", n)
	}
	// Even a query with no tenant filter must see nothing outside its own tenant.
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, e.db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	for tenant, want := range map[string]int{"": 0, "other-aco": 0, "northfork": 50} {
		var n int
		if _, err := conn.Exec(ctx, `SELECT set_config('app.tenant', $1, false)`, tenant); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM golden_members`).Scan(&n); err != nil || n != want {
			t.Fatalf("tenant %q sees %d rows, want %d (%v)", tenant, n, want, err)
		}
	}
}

func TestExcludedMembersNeverReachAgents(t *testing.T) {
	e := setup(t)
	e.loadExports(exports...)
	res := e.do(agent, "POST", "/v1/members/search", `{"limit":200}`, 200)
	if res["total"] != 98.0 {
		t.Fatalf("total %v", res["total"])
	}
	last := -1.0
	for _, m := range res["members"].([]any) {
		v := m.(map[string]any)
		if v["queue_status"] == "excluded" || v["detail"] != nil {
			t.Fatal("agent received an excluded member or admin detail")
		}
		if v["priority"].(float64) < last {
			t.Fatal("queue is not in priority order")
		}
		last = v["priority"].(float64)
	}
	if n := e.do(agent, "POST", "/v1/members/search", `{"queue_status":"excluded"}`, 200)["total"]; n != 0.0 {
		t.Fatal("status filter bypassed the exclusion")
	}
	e.do(agent, "POST", "/v1/members/search", `{"include_excluded":true}`, 403)
	if v := e.do(agent, "POST", "/v1/members/lookup", `{"source_id":"SYN-M-785451"}`, 200); v["phone"] != nil || v["queue_status"] != "excluded" {
		t.Fatalf("opted-out lookup exposed a phone: %v", v)
	}
}

func TestAuth(t *testing.T) {
	e := setup(t)
	e.do("", "GET", "/admin/status", "", 401)
	e.do("wrong", "GET", "/admin/status", "", 401)
	e.do(agent, "GET", "/admin/status", "", 403)
	e.do(agent, "POST", "/v1/ingest/members", `{"data":[]}`, 403)
	e.do("", "GET", "/healthz", "", 200)
	e.do("", "GET", "/readyz", "", 200)
}

func TestBadRecordsAreQuarantinedNotFatal(t *testing.T) {
	e := setup(t)
	page := `{"snapshot_date":"2026-12-16","data":[{"first_name":"NoID"},{"mbr_id":"SYN-M-1","last_contact_at":"soon"},7,
		{"mbr_id":"SYN-M-2","first_name":"Nul\u0000Byte\ud800","phone":"8165550100"}]}`
	run := e.do(admin, "POST", "/v1/ingest/members", page, 200)
	if run["dead_lettered"] != 3.0 || run["stored"] != 1.0 {
		t.Fatalf("%v", run)
	}
	e.do(admin, "POST", "/v1/ingest/members", page, 200)
	if n := len(e.do(admin, "GET", "/admin/dead-letters", "", 200)["dead_letters"].([]any)); n != 3 {
		t.Fatalf("replay duplicated dead letters: %d", n)
	}
	e.do(admin, "POST", "/v1/ingest/members", `{"snapshot_date":"yesterday","data":[]}`, 400)
	e.do(admin, "POST", "/v1/ingest/members", `not json`, 400)
}

func TestLogsHoldNoPHI(t *testing.T) {
	e := setup(t)
	e.loadExports(exports...)
	e.do(agent, "POST", "/v1/members/lookup", `{"source_id":"SYN-M-783153"}`, 200)
	e.do(agent, "GET", "/v1/members/SYN-M-783153?phone=8165550162", "", 404)
	e.do(admin, "POST", "/v1/ingest/members", `{"data":[{"mbr_id":"SYN-M-783153","birth_year":"Kowalczyk"}]}`, 200)
	logs := e.logs.String()
	for _, phi := range []string{"SYN-M", "Kowalczyk", "Dolores", "555-01", "816555", "Engstr", admin, agent} {
		if strings.Contains(logs, phi) {
			t.Errorf("logs contain %q", phi)
		}
	}
	if !strings.Contains(logs, `"route":"POST /v1/members/lookup"`) {
		t.Error("request log missing")
	}
}

func TestPublicStatusShowsCountsOnly(t *testing.T) {
	e := setup(t)
	e.loadExports(exports...)
	e.do("", "GET", "/admin/status", "", 401) // closed unless configured
	e.app.PublishStatus("northfork")
	req, _ := http.NewRequest("GET", e.url+"/admin/status", nil)
	req.Header.Set("Accept", "text/html")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body bytes.Buffer
	_, _ = body.ReadFrom(res.Body)
	if res.StatusCode != 200 || !strings.Contains(body.String(), "<td>112</td>") {
		t.Fatalf("status page: %d %s", res.StatusCode, body.String())
	}
	for _, phi := range []string{"SYN-M", "Kowalczyk", "+1816"} {
		if strings.Contains(body.String(), phi) {
			t.Errorf("status page contains %q", phi)
		}
	}
	// Nothing else opens, and a wrong key is still refused.
	e.do("wrong", "GET", "/admin/status", "", 401)
	e.do("", "GET", "/admin/audit", "", 401)
	e.do("", "GET", "/admin/duplicates", "", 401)
	e.do("", "POST", "/v1/members/search", "{}", 401)
	if c := e.do(other, "GET", "/admin/status", "", 200)["counts"].(map[string]any); c["golden_members"] != 0.0 {
		t.Fatal("a valid key must show its own tenant")
	}
}

func (e *env) export(key string, want int) (string, http.Header) {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.url+"/v1/exports/sms", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(res.Body)
	if res.StatusCode != want {
		e.t.Fatalf("export: got %d want %d: %s", res.StatusCode, want, b.String())
	}
	return b.String(), res.Header
}

func TestSMSExport(t *testing.T) {
	e := setup(t)
	e.loadExports(exports...)
	e.export(vendor, 404) // off unless switched on
	e.app.EnableSMSExport("test-token-secret-0000000001")
	e.export(agent, 403)
	e.export("wrong", 401)
	e.do(vendor, "POST", "/v1/members/search", "{}", 403) // the vendor key opens nothing else
	e.do(vendor, "GET", "/admin/status", "", 403)

	first, h := e.export(vendor, 200)
	e.loadExports("members_page_3", "recent_claims", "members_page_1", "members_page_2")
	if again, _ := e.export(vendor, 200); again != first {
		t.Fatal("same data gave a different file")
	}

	// Check the file against the raw exports, independently of the service's own flags.
	blocked, sent := map[string]bool{}, map[string]bool{}
	for _, name := range exports[:3] {
		raw, _ := os.ReadFile("../../data/" + name + ".json")
		var page struct{ Data []map[string]any }
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		for _, m := range page.Data {
			switch strings.ToLower(m["outreach_opt_out"].(string)) {
			case "n", "no", "0", "":
				if m["enrollment_status"] != "deceased" {
					continue
				}
			}
			blocked["+1"+strings.NewReplacer("(", "", ")", "", " ", "", "-", "").Replace(m["phone"].(string))] = true
		}
	}
	lines := strings.Split(strings.TrimSpace(first), "\n")
	if lines[0] != "token,first_name,phone,preferred_language,template_code" || len(lines) < 20 {
		t.Fatalf("header %q, %d lines", lines[0], len(lines))
	}
	for _, l := range lines[1:] {
		f := strings.Split(l, ",")
		if len(f) != 5 || len(f[0]) != 32 || len(f[2]) != 12 || len(f[3]) != 2 || f[4] != "OUTREACH_GENERIC_01" {
			t.Fatal("row does not match the five approved fields")
		}
		if blocked[f[2]] {
			t.Fatal("file contains a phone belonging to an opted-out or deceased member")
		}
		if sent[f[2]] {
			t.Fatal("phone appears twice")
		}
		sent[f[2]] = true
	}

	// One audit entry per run; every member is accounted for; no phone is recorded.
	runs := e.do(admin, "GET", "/admin/exports", "", 200)["exports"].([]any)
	run := runs[0].(map[string]any)
	total := run["rows"].(float64)
	for _, n := range run["members_skipped"].(map[string]any) {
		total += n.(float64)
	}
	if len(runs) != 2 || total != 112 || run["file_sha256"] != h.Get("X-Content-SHA256") {
		t.Fatalf("audit does not reconcile: %v", runs)
	}
	if s := fmt.Sprint(runs) + e.logs.String(); strings.Contains(s, "+1816") {
		t.Fatal("audit or logs contain a phone")
	}
	t.Logf("rows=%v skipped=%v", run["rows"], run["members_skipped"])

	// An opt-out that arrives later removes the phone from the next file.
	for _, leak := range []string{"SYN-M", "GSD", "BCS", "Farouk", "Kowalczyk"} {
		if strings.Contains(first, leak) {
			t.Fatalf("file contains %q", leak)
		}
	}
	phone := strings.Split(lines[1], ",")[2]
	e.do(admin, "POST", "/v1/ingest/members", fmt.Sprintf(`{"snapshot_date":"2026-12-01","data":[{"mbr_id":"SYN-M-NEW","phone":%q,"outreach_opt_out":"Y"}]}`, phone), 200)
	after, _ := e.export(vendor, 200)
	if strings.Contains(after, phone) {
		t.Fatal("a late opt-out did not suppress the number")
	}
	if token := strings.Split(lines[2], ",")[0]; strings.Contains(after, token) {
		t.Fatal("a token was reused in a different export")
	}
}
