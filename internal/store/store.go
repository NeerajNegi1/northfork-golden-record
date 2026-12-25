// Package store persists evidence and golden records in Postgres.
package store

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"northfork-golden-record/internal/member"
)

//go:embed schema.sql
var schema string

type Store struct{ pool *pgxpool.Pool }

func Open(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, errors.New("invalid DATABASE_URL") // the original error can echo credentials
	}
	return &Store{pool}, nil
}

func (s *Store) Close()                         { s.pool.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

func (s *Store) Migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7203111)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
}

// BypassesRLS reports whether the database role ignores row-level security.
func (s *Store) BypassesRLS(ctx context.Context) (on bool, err error) {
	err = s.pool.QueryRow(ctx, `SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&on)
	return on, err
}

// inTenant is the only way to reach tenant data: it pins the transaction to one tenant.
func (s *Store) inTenant(ctx context.Context, tenant string, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant', $1, true)`, tenant); err != nil {
			return err
		}
		return fn(tx)
	})
}

type Run struct {
	ID           string     `json:"id" db:"id"`
	Source       string     `json:"source" db:"source"`
	Kind         string     `json:"kind" db:"kind"`
	Status       string     `json:"status" db:"status"`
	Received     int        `json:"received" db:"received"`
	Stored       int        `json:"stored" db:"stored"`
	Replayed     int        `json:"replayed" db:"replayed"`
	Created      int        `json:"members_created" db:"members_created"`
	Changed      int        `json:"members_changed" db:"members_changed"`
	DeadLettered int        `json:"dead_lettered" db:"dead_lettered"`
	StartedAt    time.Time  `json:"started_at" db:"started_at"`
	FinishedAt   *time.Time `json:"finished_at" db:"finished_at"`
}

const runCols = `id::text, source, kind, status, received, stored, replayed, members_created, members_changed, dead_lettered, started_at, finished_at`

// Ingest stores one page atomically and refolds the members it touched.
// kind is "members" or "claims". Replaying a page stores and changes nothing.
func (s *Store) Ingest(ctx context.Context, tenant, source, kind, snapshot string, records []json.RawMessage) (Run, error) {
	var run Run
	err := s.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		// One page at a time per tenant, so two pages cannot race on the same member.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenant); err != nil {
			return err
		}
		run = Run{Source: source, Kind: kind, Received: len(records)}
		if err := tx.QueryRow(ctx, `INSERT INTO ingest_runs (tenant_id, source, kind, status) VALUES ($1,$2,$3,'running') RETURNING id::text`,
			tenant, source, kind).Scan(&run.ID); err != nil {
			return err
		}
		touched := map[string]bool{}
		for _, raw := range records {
			var id string
			var perr error
			hash := member.Hash(raw, snapshot)
			if kind == "claims" {
				var c member.Claim
				hash = member.Hash(raw, "")
				c, perr = member.ParseClaim(raw)
				id = c.SourceID
			} else {
				var o member.Observation
				o, perr = member.Parse(raw, snapshot)
				id = o.SourceID
			}
			if perr != nil {
				run.DeadLettered++
				if _, err := tx.Exec(ctx, `INSERT INTO dead_letters (tenant_id, source, kind, payload_hash, reason, raw, run_id)
					VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING`,
					tenant, source, kind, hash, perr.Error(), text(raw), run.ID); err != nil {
					return err
				}
				continue
			}
			var n int64
			var err error
			if kind == "claims" {
				n, err = exec(ctx, tx, `INSERT INTO claims (tenant_id, source, source_id, payload_hash, raw, run_id)
					VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, tenant, source, id, hash, text(raw), run.ID)
			} else {
				n, err = exec(ctx, tx, `INSERT INTO source_records (tenant_id, source, source_id, payload_hash, snapshot, raw, run_id)
					VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING`, tenant, source, id, hash, snapshot, text(raw), run.ID)
			}
			if err != nil {
				return err
			}
			if n == 0 {
				run.Replayed++
				continue
			}
			run.Stored++
			touched[id] = true
		}
		for id := range touched {
			if err := refold(ctx, tx, tenant, source, id, &run); err != nil {
				return err
			}
		}
		run.Status = "succeeded"
		return tx.QueryRow(ctx, `UPDATE ingest_runs SET status=$3, received=$4, stored=$5, replayed=$6, members_created=$7,
			members_changed=$8, dead_lettered=$9, finished_at=clock_timestamp() WHERE tenant_id=$1 AND id=$2 RETURNING started_at, finished_at`,
			tenant, run.ID, run.Status, run.Received, run.Stored, run.Replayed, run.Created, run.Changed, run.DeadLettered).
			Scan(&run.StartedAt, &run.FinishedAt)
	})
	if err != nil {
		// The page rolled back whole; record the failure separately so status shows it.
		_ = s.inTenant(context.WithoutCancel(ctx), tenant, func(tx pgx.Tx) error {
			_, e := tx.Exec(context.WithoutCancel(ctx), `INSERT INTO ingest_runs (tenant_id, source, kind, status, received, finished_at)
				VALUES ($1,$2,$3,'failed',$4,clock_timestamp())`, tenant, source, kind, len(records))
			return e
		})
	}
	return run, err
}

func text(raw json.RawMessage) string { return string(bytes.ToValidUTF8(raw, []byte("\uFFFD"))) }

func exec(ctx context.Context, tx pgx.Tx, sql string, args ...any) (int64, error) {
	tag, err := tx.Exec(ctx, sql, args...)
	return tag.RowsAffected(), err
}

// refold rebuilds one golden record from all its evidence. The version moves
// only when the resulting values differ.
func refold(ctx context.Context, tx pgx.Tx, tenant, source, id string, run *Run) error {
	rows, err := tx.Query(ctx, `SELECT raw, snapshot FROM source_records WHERE tenant_id=$1 AND source=$2 AND source_id=$3`, tenant, source, id)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	var snapshot string
	var obs []member.Observation
	if _, err = pgx.ForEachRow(rows, []any{&raw, &snapshot}, func() error {
		o, err := member.Parse(raw, snapshot)
		obs = append(obs, o)
		return err
	}); err != nil {
		return err
	}
	if len(obs) == 0 {
		return nil // a claim that arrived before its member; applied when the member lands
	}
	rows, err = tx.Query(ctx, `SELECT raw FROM claims WHERE tenant_id=$1 AND source=$2 AND source_id=$3`, tenant, source, id)
	if err != nil {
		return err
	}
	var claims []member.Claim
	if _, err = pgx.ForEachRow(rows, []any{&raw}, func() error {
		c, err := member.ParseClaim(raw)
		claims = append(claims, c)
		return err
	}); err != nil {
		return err
	}

	g := member.Fold(obs, claims)
	next, err := json.Marshal(g)
	if err != nil {
		return err
	}
	var prevRaw json.RawMessage
	var version int
	var goldenID string
	err = tx.QueryRow(ctx, `SELECT id::text, version, record FROM golden_members WHERE tenant_id=$1 AND source=$2 AND source_id=$3`,
		tenant, source, id).Scan(&goldenID, &version, &prevRaw)
	isNew := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !isNew {
		return err
	}
	changed := []string{}
	if !isNew {
		if changed = diff(prevRaw, next); len(changed) == 0 {
			return nil
		}
		run.Changed++
	} else {
		run.Created++
	}
	if err = tx.QueryRow(ctx, `INSERT INTO golden_members (tenant_id, source, source_id, record, care_manager, queue_status, priority, last_contact_at, name_key)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (tenant_id, source, source_id) DO UPDATE SET version = golden_members.version + 1, record = excluded.record,
		  care_manager = excluded.care_manager, queue_status = excluded.queue_status, priority = excluded.priority,
		  last_contact_at = excluded.last_contact_at, name_key = excluded.name_key, updated_at = now()
		RETURNING id::text, version`,
		tenant, source, id, next, g.CareManager, g.Status, g.Priority, g.LastContactAt, member.NameKey(g.FirstName, g.LastName)).
		Scan(&goldenID, &version); err != nil {
		return err
	}

	// The audit trail holds field names and statuses, never values.
	action := "merged"
	if isNew {
		action = "created"
	}
	if err = audit(ctx, tx, tenant, goldenID, run.ID, action, version, map[string]any{"changed_fields": changed, "evidence_count": len(obs)}); err != nil {
		return err
	}
	var prev member.Golden
	_ = json.Unmarshal(prevRaw, &prev)
	if g.Status == member.StatusExcluded && prev.Status != member.StatusExcluded {
		reasons := []string{}
		for _, f := range g.Flags {
			if slices.Contains([]string{"deceased", "opted_out", "opt_out_unrecognised"}, f) {
				reasons = append(reasons, f)
			}
		}
		return audit(ctx, tx, tenant, goldenID, run.ID, "excluded", version, map[string]any{"reasons": reasons})
	}
	return nil
}

func audit(ctx context.Context, tx pgx.Tx, tenant, id, run, action string, version int, detail any) error {
	b, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO audit_events (tenant_id, member_id, run_id, action, version, detail) VALUES ($1,$2,$3,$4,$5,$6)`,
		tenant, id, run, action, version, b)
	return err
}

// diff lists the top-level fields whose values differ, sorted.
func diff(a, b json.RawMessage) []string {
	var x, y map[string]any
	_ = json.Unmarshal(a, &x)
	_ = json.Unmarshal(b, &y)
	out := []string{}
	for k, v := range y {
		p, _ := json.Marshal(x[k])
		n, _ := json.Marshal(v)
		if !bytes.Equal(p, n) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}
