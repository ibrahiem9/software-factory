-- Phase A schema. 10 tables, see local-setup-plan.md §"Database schema (Phase A)".
-- Conventions: UUIDv7 (client-side), timestamptz w/ updated_at trigger, text+CHECK enums,
-- hard FKs ON DELETE RESTRICT, no soft-delete, no extra indexes until a query demands one.

BEGIN;

CREATE OR REPLACE FUNCTION set_updated_at() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END
$$;

-- 1. projects -----------------------------------------------------------------
CREATE TABLE projects (
    id                   uuid PRIMARY KEY,
    repo_full_name       text NOT NULL,
    namespace            text NOT NULL,
    trigger_label        text NOT NULL DEFAULT 'agent-go',
    init_script_path     text,
    daily_budget_usd     numeric(10, 2) NOT NULL DEFAULT 0,
    consecutive_halts    integer NOT NULL DEFAULT 0
                         CHECK (consecutive_halts >= 0),
    created_at           timestamptz NOT NULL DEFAULT now(),
    updated_at           timestamptz NOT NULL DEFAULT now(),
    UNIQUE (repo_full_name, namespace)
);
CREATE TRIGGER projects_set_updated_at BEFORE UPDATE ON projects
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 2. git_provider_installations ----------------------------------------------
CREATE TABLE git_provider_installations (
    id                       uuid PRIMARY KEY,
    provider_type            text NOT NULL
                             CHECK (provider_type IN ('github_app', 'gitea')),
    base_url                 text NOT NULL,
    installation_id          text,
    bot_token_secret_name    text,
    repo_full_name           text,
    last_seen_at             timestamptz,
    created_at               timestamptz NOT NULL DEFAULT now(),
    updated_at               timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER git_provider_installations_set_updated_at BEFORE UPDATE ON git_provider_installations
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 3. tasks --------------------------------------------------------------------
CREATE TABLE tasks (
    id                uuid PRIMARY KEY,
    project_id        uuid NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    issue_number      integer NOT NULL,
    branch_name       text NOT NULL,
    status            text NOT NULL
                      CHECK (status IN (
                          'queued',
                          'in_progress',
                          'waiting_on_approval',
                          'blocked',
                          'halted_budget',
                          'completed',
                          'cancelled'
                      )),
    current_phase     text
                      CHECK (current_phase IS NULL OR current_phase IN (
                          'planner', 'dev', 'test', 'docs', 'review', 'pr'
                      )),
    replan_count      integer NOT NULL DEFAULT 0 CHECK (replan_count >= 0),
    halt_requested    boolean NOT NULL DEFAULT false,
    started_at        timestamptz,
    completed_at      timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_id, issue_number)
);
CREATE TRIGGER tasks_set_updated_at BEFORE UPDATE ON tasks
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 4. jobs ---------------------------------------------------------------------
CREATE TABLE jobs (
    id                   uuid PRIMARY KEY,
    task_id              uuid NOT NULL REFERENCES tasks(id) ON DELETE RESTRICT,
    parent_job_id        uuid REFERENCES jobs(id) ON DELETE RESTRICT,
    phase                text NOT NULL
                         CHECK (phase IN ('planner', 'dev', 'test', 'docs', 'review', 'pr')),
    attempt              integer NOT NULL DEFAULT 1 CHECK (attempt >= 1),
    status               text NOT NULL
                         CHECK (status IN (
                             'queued', 'leased', 'running', 'succeeded', 'failed', 'cancelled'
                         )),
    lease_owner          text,
    lease_expires_at     timestamptz,
    started_at           timestamptz,
    completed_at         timestamptz,
    result_code          text
                         CHECK (result_code IS NULL OR result_code IN (
                             -- planner
                             'plan_complete', 'needs_more_context',
                             -- developer
                             'dev_complete',
                             -- tester
                             'pass', 'fail_tests', 'fail_lint',
                             -- docs
                             'docs_complete', 'nothing_to_doc',
                             -- reviewer
                             'approved', 'request_changes', 'request_doc_changes',
                             'request_replan', 'changes_rejected',
                             -- pr
                             'pr_opened',
                             -- shared
                             'block', 'infra_error', 'rate_limited', 'stub_error'
                         )),
    runtime_type         text NOT NULL
                         CHECK (runtime_type IN ('claude_code', 'codex', 'stub')),
    created_at           timestamptz NOT NULL DEFAULT now(),
    updated_at           timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER jobs_set_updated_at BEFORE UPDATE ON jobs
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 5. sessions -----------------------------------------------------------------
-- sessions.checkpoint_id FK to checkpoints is added after checkpoints is created
-- (sessions <-> checkpoints form a cycle).
CREATE TABLE sessions (
    id                       uuid PRIMARY KEY,
    job_id                   uuid NOT NULL REFERENCES jobs(id) ON DELETE RESTRICT,
    previous_session_id      uuid REFERENCES sessions(id) ON DELETE RESTRICT,
    claude_session_id        text,
    started_at               timestamptz,
    ended_at                 timestamptz,
    end_reason               text,
    checkpoint_id            uuid,
    created_at               timestamptz NOT NULL DEFAULT now(),
    updated_at               timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER sessions_set_updated_at BEFORE UPDATE ON sessions
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 6. checkpoints --------------------------------------------------------------
CREATE TABLE checkpoints (
    id                          uuid PRIMARY KEY,
    session_id                  uuid NOT NULL REFERENCES sessions(id) ON DELETE RESTRICT,
    packet_jsonb                jsonb NOT NULL,
    transcript_s3_uri           text,
    summarization_session_id    uuid,  -- nullable FK to sessions, set later by summarizer
    created_at                  timestamptz NOT NULL DEFAULT now(),
    updated_at                  timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER checkpoints_set_updated_at BEFORE UPDATE ON checkpoints
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

ALTER TABLE sessions
    ADD CONSTRAINT sessions_checkpoint_id_fkey
    FOREIGN KEY (checkpoint_id) REFERENCES checkpoints(id) ON DELETE RESTRICT;

ALTER TABLE checkpoints
    ADD CONSTRAINT checkpoints_summarization_session_id_fkey
    FOREIGN KEY (summarization_session_id) REFERENCES sessions(id) ON DELETE RESTRICT;

-- 7. session_usage ------------------------------------------------------------
CREATE TABLE session_usage (
    id                              uuid PRIMARY KEY,
    session_id                      uuid NOT NULL REFERENCES sessions(id) ON DELETE RESTRICT,
    model                           text NOT NULL,
    runtime                         text NOT NULL
                                    CHECK (runtime IN ('claude_code', 'codex', 'summarizer')),
    input_tokens                    bigint NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens                   bigint NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    cache_creation_input_tokens     bigint NOT NULL DEFAULT 0 CHECK (cache_creation_input_tokens >= 0),
    cache_read_input_tokens         bigint NOT NULL DEFAULT 0 CHECK (cache_read_input_tokens >= 0),
    cost_usd                        numeric(12, 6) NOT NULL DEFAULT 0,
    context_window                  integer,
    max_output_tokens               integer,
    turn_breakdown_jsonb            jsonb,
    purpose                         text,
    created_at                      timestamptz NOT NULL DEFAULT now(),
    updated_at                      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (session_id, model)
);
CREATE TRIGGER session_usage_set_updated_at BEFORE UPDATE ON session_usage
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 8. handoffs -----------------------------------------------------------------
CREATE TABLE handoffs (
    id                uuid PRIMARY KEY,
    from_job_id       uuid NOT NULL REFERENCES jobs(id) ON DELETE RESTRICT,
    to_phase          text NOT NULL
                      CHECK (to_phase IN ('planner', 'dev', 'test', 'docs', 'review', 'pr')),
    packet_jsonb      jsonb NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER handoffs_set_updated_at BEFORE UPDATE ON handoffs
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 9. artifacts ----------------------------------------------------------------
CREATE TABLE artifacts (
    id            uuid PRIMARY KEY,
    task_id       uuid NOT NULL REFERENCES tasks(id) ON DELETE RESTRICT,
    kind          text NOT NULL,
    uri           text NOT NULL,
    size_bytes    bigint NOT NULL CHECK (size_bytes >= 0),
    sha256        text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER artifacts_set_updated_at BEFORE UPDATE ON artifacts
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 10. audit_events ------------------------------------------------------------
CREATE TABLE audit_events (
    id              uuid PRIMARY KEY,
    task_id         uuid REFERENCES tasks(id) ON DELETE RESTRICT,
    actor           text NOT NULL,
    action          text NOT NULL,
    payload_jsonb   jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER audit_events_set_updated_at BEFORE UPDATE ON audit_events
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

COMMIT;
