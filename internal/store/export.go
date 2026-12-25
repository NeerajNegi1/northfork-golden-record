package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"northfork-golden-record/internal/member"
)

// ExportRun is the audit entry for one export. It holds counts and a file hash, never member data.
type ExportRun struct {
	ID        string         `json:"id"`
	Role      string         `json:"requested_by_role"`
	Rows      int            `json:"rows"`
	Skipped   map[string]int `json:"members_skipped"`
	SHA256    string         `json:"file_sha256"`
	CreatedAt time.Time      `json:"created_at"`
}

const exportCols = `id::text, role, row_count, skipped, file_sha256, created_at`

// ExportSMS builds the vendor file and its audit entry in one transaction:
// if the audit entry cannot be written, no file is released.
func (s *Store) ExportSMS(ctx context.Context, tenant, role string) (file []byte, run ExportRun, err error) {
	err = s.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+memberCols+` FROM golden_members WHERE tenant_id=$1`, tenant)
		if err != nil {
			return err
		}
		members, err := pgx.CollectRows(rows, scanMember)
		if err != nil {
			return err
		}
		all := make([]member.Golden, len(members))
		for i, m := range members {
			all[i] = m.Golden
		}
		sms, skipped := member.SMSRows(all)
		var b bytes.Buffer
		w := csv.NewWriter(&b)
		_ = w.Write([]string{"phone", "language"})
		for _, r := range sms {
			_ = w.Write([]string{r.Phone, r.Language})
		}
		w.Flush()
		file = b.Bytes()
		sum := sha256.Sum256(file)
		run = ExportRun{Role: role, Rows: len(sms), Skipped: skipped, SHA256: hex.EncodeToString(sum[:])}
		return tx.QueryRow(ctx, `INSERT INTO export_runs (tenant_id, role, row_count, skipped, file_sha256) VALUES ($1,$2,$3,$4,$5)
			RETURNING id::text, created_at`, tenant, role, run.Rows, skipped, run.SHA256).Scan(&run.ID, &run.CreatedAt)
	})
	if err != nil {
		return nil, run, err
	}
	return file, run, nil
}

func (s *Store) Exports(ctx context.Context, tenant string) (out []ExportRun, err error) {
	err = s.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+exportCols+` FROM export_runs WHERE tenant_id=$1 ORDER BY created_at DESC LIMIT 200`, tenant)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[ExportRun])
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	return out, err
}
