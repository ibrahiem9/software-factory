BEGIN;

-- Intake reservations are durable before repository and namespace provisioning.
-- Their unique identity and step markers let retries resume after a crash.
CREATE TABLE factory_intakes (
    id uuid PRIMARY KEY,
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    project_key text NOT NULL,
    manifest_version integer NOT NULL CHECK (manifest_version > 0),
    manifest_sha256 text NOT NULL,
    artifact_sha256 text NOT NULL,
    manifest_uri text NOT NULL,
    artifact_uri text NOT NULL,
    manifest_yaml text NOT NULL,
    repo_id bigint,
    repo_ready boolean NOT NULL DEFAULT false,
    namespace_ready boolean NOT NULL DEFAULT false,
    status text NOT NULL DEFAULT 'validated' CHECK (status IN ('validated', 'ready')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_key, manifest_version)
);
CREATE TRIGGER factory_intakes_set_updated_at BEFORE UPDATE ON factory_intakes
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
ALTER TABLE projects ADD COLUMN run_budget_usd numeric(10,2);
ALTER TABLE projects ADD COLUMN max_concurrent_jobs integer;
ALTER TABLE projects ADD COLUMN factory_project_key text;
CREATE UNIQUE INDEX projects_factory_key_unique ON projects(factory_project_key) WHERE factory_project_key IS NOT NULL;
CREATE UNIQUE INDEX projects_factory_namespace_unique ON projects(namespace) WHERE factory_project_key IS NOT NULL;
CREATE UNIQUE INDEX projects_factory_repo_unique ON projects(repo_full_name) WHERE factory_project_key IS NOT NULL;

COMMIT;
