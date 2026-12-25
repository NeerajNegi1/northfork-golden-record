package store

import (
	"bytes"
	"context"
	"crypto/hmac"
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

// smsTemplate is a generic message code. It must never vary by gap or condition.
const smsTemplate = "OUTREACH_GENERIC_01"

func mac(secret []byte, parts ...string) string {
	h := hmac.New(sha256.New, secret)
	for _, p := range parts {
		h.Write([]byte(p + "\x00"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// smsFile renders the five approved fields. Tokens are keyed to the whole file's
// contents: the same data gives the same bytes, while a phone's token changes in
// any different export, so the vendor cannot link members across files.
func smsFile(secret []byte, tenant string, rows []member.SMSRow) []byte {
	content := make([]string, 0, 3*len(rows)+1)
	content = append(content, tenant)
	for _, r := range rows {
		content = append(content, r.Phone, r.Language, r.FirstName)
	}
	export := mac(secret, content...)
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"token", "first_name", "phone", "preferred_language", "template_code"})
	for _, r := range rows {
		_ = w.Write([]string{mac(secret, export, r.Phone)[:32], r.FirstName, r.Phone, r.Language, smsTemplate})
	}
	w.Flush()
	return b.Bytes()
}

// ExportSMS builds the vendor file and its audit entry in one transaction:
// if the audit entry cannot be written, no file is released.
func (s *Store) ExportSMS(ctx context.Context, tenant, role string, secret []byte) (file []byte, run ExportRun, err error) {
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
		file = smsFile(secret, tenant, sms)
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
