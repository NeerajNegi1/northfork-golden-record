CREATE TABLE IF NOT EXISTS ingest_runs (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id text NOT NULL, source text NOT NULL, kind text NOT NULL, status text NOT NULL,
  received int NOT NULL DEFAULT 0, stored int NOT NULL DEFAULT 0, replayed int NOT NULL DEFAULT 0,
  members_created int NOT NULL DEFAULT 0, members_changed int NOT NULL DEFAULT 0, dead_lettered int NOT NULL DEFAULT 0,
  started_at timestamptz NOT NULL DEFAULT clock_timestamp(), finished_at timestamptz);
CREATE INDEX IF NOT EXISTS ingest_runs_latest ON ingest_runs (tenant_id, started_at DESC);

CREATE TABLE IF NOT EXISTS golden_members (
  tenant_id text NOT NULL, id uuid NOT NULL DEFAULT gen_random_uuid(),
  source text NOT NULL, source_id text NOT NULL,
  version int NOT NULL DEFAULT 1, record jsonb NOT NULL,
  care_manager text NOT NULL, queue_status text NOT NULL, priority int NOT NULL,
  last_contact_at timestamptz, name_key text NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, id),
  UNIQUE (tenant_id, source, source_id));
CREATE INDEX IF NOT EXISTS golden_queue ON golden_members (tenant_id, care_manager, priority, last_contact_at NULLS FIRST, id);
CREATE INDEX IF NOT EXISTS golden_name ON golden_members (tenant_id, name_key);

-- Append-only evidence. The primary key is the idempotency key. raw is text because
-- jsonb rejects some valid JSON (such as \u0000), and one bad record must not fail a page.
CREATE TABLE IF NOT EXISTS source_records (
  tenant_id text NOT NULL, source text NOT NULL, source_id text NOT NULL, payload_hash text NOT NULL,
  snapshot text NOT NULL, raw text NOT NULL, run_id uuid NOT NULL, received_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, source, source_id, payload_hash));
CREATE TABLE IF NOT EXISTS claims (
  tenant_id text NOT NULL, source text NOT NULL, source_id text NOT NULL, payload_hash text NOT NULL,
  raw text NOT NULL, run_id uuid NOT NULL, received_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, source, source_id, payload_hash));
CREATE TABLE IF NOT EXISTS dead_letters (
  tenant_id text NOT NULL, source text NOT NULL, kind text NOT NULL, payload_hash text NOT NULL,
  reason text NOT NULL, raw text NOT NULL, run_id uuid NOT NULL, received_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, source, kind, payload_hash));
CREATE TABLE IF NOT EXISTS audit_events (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  tenant_id text NOT NULL, member_id uuid NOT NULL, run_id uuid NOT NULL, action text NOT NULL,
  version int NOT NULL, detail jsonb NOT NULL, at timestamptz NOT NULL DEFAULT now());
CREATE INDEX IF NOT EXISTS audit_latest ON audit_events (tenant_id, id DESC);

CREATE TABLE IF NOT EXISTS export_runs (
  tenant_id text NOT NULL, id uuid NOT NULL DEFAULT gen_random_uuid(),
  role text NOT NULL, row_count int NOT NULL, skipped jsonb NOT NULL, file_sha256 text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(), PRIMARY KEY (tenant_id, id));

-- Second line of defence: a query that forgets its tenant filter returns nothing.
DO $$ DECLARE t text; BEGIN
  FOREACH t IN ARRAY ARRAY['ingest_runs','golden_members','source_records','claims','dead_letters','audit_events','export_runs'] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
    IF NOT EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = current_schema() AND tablename = t AND policyname = 'tenant_only') THEN
      EXECUTE format('CREATE POLICY tenant_only ON %I USING (tenant_id = current_setting(''app.tenant'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant'', true))', t);
    END IF;
  END LOOP;
END $$;
