BEGIN;
CREATE TABLE factory_review_evidence (
 id uuid PRIMARY KEY,
 run_id uuid NOT NULL REFERENCES factory_intakes(id) ON DELETE RESTRICT,
 actor text NOT NULL CHECK (length(trim(actor)) > 0),
 stop_epoch bigint NOT NULL,
 policy_sha256 text NOT NULL CHECK (policy_sha256 ~ '^[0-9a-f]{64}$'),
 packet_sha256 text NOT NULL CHECK (packet_sha256 ~ '^[0-9a-f]{64}$'),
 -- JSON preserves the typed packet timestamp strings used in its digest.
 policy json NOT NULL,
 packet json NOT NULL,
 result json NOT NULL
);
CREATE INDEX factory_review_evidence_run ON factory_review_evidence(run_id);
CREATE FUNCTION reject_review_evidence_mutation() RETURNS trigger AS $$
 BEGIN RAISE EXCEPTION 'review evidence is append-only'; END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER factory_review_evidence_immutable BEFORE UPDATE OR DELETE ON factory_review_evidence
 FOR EACH ROW EXECUTE FUNCTION reject_review_evidence_mutation();
CREATE TRIGGER factory_review_evidence_no_truncate BEFORE TRUNCATE ON factory_review_evidence
 FOR EACH STATEMENT EXECUTE FUNCTION reject_review_evidence_mutation();
COMMIT;
