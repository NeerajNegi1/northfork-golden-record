package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"northfork-golden-record/internal/member"
)

var ErrNotFound = errors.New("not_found")

type Member struct {
	ID       string
	SourceID string
	Source   string
	Version  int
	Golden   member.Golden
}

type Filter struct {
	CareManager, Gap, Status string
	IncludeExcluded          bool
	Limit, Offset            int
}

const memberCols = `id::text, source, source_id, version, record`

func scanMember(row pgx.CollectableRow) (m Member, err error) {
	var raw json.RawMessage
	if err = row.Scan(&m.ID, &m.Source, &m.SourceID, &m.Version, &raw); err == nil {
		err = json.Unmarshal(raw, &m.Golden)
	}
	return m, err
}

// Search returns members in queue order: priority, then never or longest-ago contacted.
func (s *Store) Search(ctx context.Context, tenant string, f Filter) (out []Member, total int, err error) {
	const where = ` FROM golden_members WHERE tenant_id=$1 AND ($2='' OR care_manager=$2)
		AND ($3='' OR record->'open_gaps' ? $3) AND ($4='' OR queue_status=$4) AND ($5 OR queue_status <> 'excluded')`
	err = s.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*)`+where, tenant, f.CareManager, f.Gap, f.Status, f.IncludeExcluded).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+memberCols+where+` ORDER BY priority, last_contact_at NULLS FIRST, id LIMIT $6 OFFSET $7`,
			tenant, f.CareManager, f.Gap, f.Status, f.IncludeExcluded, f.Limit, f.Offset)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, scanMember)
		return err
	})
	return out, total, err
}

// Lookup finds one member by golden id, or by source and source id.
func (s *Store) Lookup(ctx context.Context, tenant, id, source, sourceID string) (m Member, err error) {
	err = s.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+memberCols+` FROM golden_members WHERE tenant_id=$1
			AND (($2<>'' AND id::text=$2) OR ($2='' AND source=$3 AND source_id=$4))`, tenant, id, source, sourceID)
		if err != nil {
			return err
		}
		m, err = pgx.CollectExactlyOneRow(rows, scanMember)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	return m, err
}

type Status struct {
	Members         int            `json:"golden_members"`
	SourceRecords   int            `json:"source_records"`
	Claims          int            `json:"claims"`
	UnmatchedClaims int            `json:"unmatched_claims"`
	DeadLetters     int            `json:"dead_letters"`
	ByQueueStatus   map[string]int `json:"by_queue_status"`
	Flags           map[string]int `json:"flags"`
	LastRun         *Run           `json:"last_ingest_run"`
}

func (s *Store) Status(ctx context.Context, tenant string) (st Status, err error) {
	err = s.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM golden_members WHERE tenant_id=$1),
			(SELECT count(*) FROM source_records WHERE tenant_id=$1),
			(SELECT count(*) FROM claims WHERE tenant_id=$1),
			(SELECT count(*) FROM claims c WHERE tenant_id=$1 AND NOT EXISTS (SELECT 1 FROM golden_members g
			   WHERE g.tenant_id=$1 AND g.source=c.source AND g.source_id=c.source_id)),
			(SELECT count(*) FROM dead_letters WHERE tenant_id=$1),
			(SELECT coalesce(jsonb_object_agg(k, n), '{}') FROM (SELECT queue_status k, count(*) n FROM golden_members WHERE tenant_id=$1 GROUP BY 1) q),
			(SELECT coalesce(jsonb_object_agg(k, n), '{}') FROM (SELECT f k, count(*) n FROM golden_members, jsonb_array_elements_text(record->'flags') f WHERE tenant_id=$1 GROUP BY 1) q)`,
			tenant).Scan(&st.Members, &st.SourceRecords, &st.Claims, &st.UnmatchedClaims, &st.DeadLetters, &st.ByQueueStatus, &st.Flags); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+runCols+` FROM ingest_runs WHERE tenant_id=$1 ORDER BY started_at DESC LIMIT 1`, tenant)
		if err != nil {
			return err
		}
		run, err := pgx.CollectOneRow(rows, pgx.RowToStructByPos[Run])
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		st.LastRun = &run
		return err
	})
	return st, err
}

type Candidate struct {
	MemberIDs     []string `json:"member_ids"`
	SameBirthYear bool     `json:"same_birth_year"`
	SamePhone     bool     `json:"same_phone"`
}

// Duplicates lists same-name pairs for stewards. Nothing here is ever merged automatically.
func (s *Store) Duplicates(ctx context.Context, tenant string) (out []Candidate, err error) {
	err = s.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT ARRAY[a.id::text, b.id::text], a.record->'birth_year' = b.record->'birth_year',
			a.record->>'phone' <> '' AND a.record->>'phone' = b.record->>'phone'
			FROM golden_members a JOIN golden_members b ON b.tenant_id=a.tenant_id AND b.name_key=a.name_key AND a.id<b.id
			WHERE a.tenant_id=$1 AND a.name_key<>'' ORDER BY 2 DESC, 3 DESC, 1 LIMIT 500`, tenant)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Candidate])
		return err
	})
	return out, err
}

type DeadLetter struct {
	Source     string    `json:"source"`
	Kind       string    `json:"kind"`
	Hash       string    `json:"payload_hash"`
	Reason     string    `json:"reason"`
	RunID      string    `json:"run_id"`
	ReceivedAt time.Time `json:"received_at"`
}

func (s *Store) DeadLetters(ctx context.Context, tenant string) (out []DeadLetter, err error) {
	err = s.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT source, kind, payload_hash, reason, run_id::text, received_at FROM dead_letters
			WHERE tenant_id=$1 ORDER BY received_at DESC, payload_hash LIMIT 200`, tenant)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[DeadLetter])
		return err
	})
	return out, err
}

type AuditEvent struct {
	ID       int64           `json:"id"`
	MemberID string          `json:"member_id"`
	RunID    string          `json:"run_id"`
	Action   string          `json:"action"`
	Version  int             `json:"version"`
	Detail   json.RawMessage `json:"detail"`
	At       time.Time       `json:"at"`
}

func (s *Store) Audit(ctx context.Context, tenant, action string) (out []AuditEvent, err error) {
	err = s.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, member_id::text, run_id::text, action, version, detail, at FROM audit_events
			WHERE tenant_id=$1 AND ($2='' OR action=$2) ORDER BY id DESC LIMIT 200`, tenant, action)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[AuditEvent])
		return err
	})
	return out, err
}
