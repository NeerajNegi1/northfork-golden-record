package api

import (
	"html/template"
	"net/http"
	"strings"
)

const style = `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:44rem;margin:2rem auto;padding:0 1rem;color:#1b1f24;background:#fff}
table{border-collapse:collapse;width:100%;margin:0 0 1.5rem}th,td{text-align:left;padding:.35rem .5rem;border-bottom:1px solid #d5dae0}
td{font-variant-numeric:tabular-nums}h1{font-size:1.5rem}h2{font-size:1.1rem}</style>`

var indexPage = template.Must(template.New("index").Parse(style + `<title>Northfork golden record</title>
<h1>Northfork golden-record service</h1><p>Synthetic data only.</p>
<ul><li><a href="/healthz">Health</a></li><li><a href="/readyz">Readiness</a></li>
<li><a href="/admin/status">Admin status</a></li><li><a href="/metrics">Metrics</a></li></ul>
<p>Member endpoints need an API key. See the README for the full API.</p></html>`))

var statusPage = template.Must(template.New("status").Parse(style + `<title>Admin status</title>
<h1>Admin status</h1><p>Tenant <b>{{.Tenant}}</b>. Counts only. <a href="/healthz">Health</a> · <a href="/readyz">Readiness</a></p>
<h2>Records</h2><table>
<tr><th>Golden members</th><td>{{.S.Members}}</td></tr><tr><th>Source records</th><td>{{.S.SourceRecords}}</td></tr>
<tr><th>Claims</th><td>{{.S.Claims}}</td></tr><tr><th>Unmatched claims</th><td>{{.S.UnmatchedClaims}}</td></tr>
<tr><th>Dead letters</th><td>{{.S.DeadLetters}}</td></tr></table>
<h2>Queue status</h2><table>{{range $k, $v := .S.ByQueueStatus}}<tr><th>{{$k}}</th><td>{{$v}}</td></tr>{{end}}</table>
<h2>Flags</h2><table>{{range $k, $v := .S.Flags}}<tr><th>{{$k}}</th><td>{{$v}}</td></tr>{{end}}</table>
<h2>Last ingest run</h2>{{with .S.LastRun}}<table>
<tr><th>Run</th><td>{{.ID}}</td></tr><tr><th>Source and kind</th><td>{{.Source}} {{.Kind}}</td></tr><tr><th>Status</th><td>{{.Status}}</td></tr>
<tr><th>Received</th><td>{{.Received}}</td></tr><tr><th>Stored</th><td>{{.Stored}}</td></tr><tr><th>Replayed</th><td>{{.Replayed}}</td></tr>
<tr><th>Dead-lettered</th><td>{{.DeadLettered}}</td></tr><tr><th>Started</th><td>{{.StartedAt.UTC.Format "2006-01-02 15:04:05 UTC"}}</td></tr></table>
{{else}}<p>No runs yet.</p>{{end}}</html>`))

func wantsHTML(r *http.Request) bool { return strings.Contains(r.Header.Get("Accept"), "text/html") }

func page(w http.ResponseWriter, t *template.Template, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	_ = t.Execute(w, data)
}
