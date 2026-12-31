BEGIN;
DROP TABLE factory_intakes;
DROP INDEX projects_factory_namespace_unique;
DROP INDEX projects_factory_key_unique;
DROP INDEX projects_factory_repo_unique;
ALTER TABLE projects DROP COLUMN factory_project_key;
ALTER TABLE projects DROP COLUMN max_concurrent_jobs;
ALTER TABLE projects DROP COLUMN run_budget_usd;
COMMIT;
