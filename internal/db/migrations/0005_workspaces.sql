-- What teams share. PostgreSQL decides what exists: files are in Git
-- repositories and artifacts in the blob store, and count only once a row here
-- refers to them.
--
-- scope is the run's UID, or the workspace's own with isolation: none. run_uid
-- is then null; otherwise a row goes with its run.

CREATE TABLE workspaces (
  uid           uuid PRIMARY KEY REFERENCES objects ON DELETE CASCADE,
  next_record   bigint NOT NULL DEFAULT 1,
  next_artifact bigint NOT NULL DEFAULT 1
);

CREATE TABLE branches (
  workspace_uid uuid NOT NULL REFERENCES workspaces ON DELETE CASCADE,
  name          text NOT NULL,
  run_uid       uuid REFERENCES runs ON DELETE CASCADE,
  commit        text NOT NULL DEFAULT '',  -- empty before the first
  PRIMARY KEY (workspace_uid, name)
);
CREATE INDEX branches_run ON branches (run_uid);

CREATE TABLE commits (
  workspace_uid uuid NOT NULL REFERENCES workspaces ON DELETE CASCADE,
  hash          text NOT NULL,
  run_uid       uuid REFERENCES runs ON DELETE CASCADE, -- null on main
  run           uuid,                                   -- that made it, also on main
  author        text NOT NULL,
  task_uid      uuid,
  created_at    timestamptz NOT NULL,
  PRIMARY KEY (workspace_uid, hash)
);
CREATE INDEX commits_run ON commits (run_uid);

CREATE TABLE artifacts (
  workspace_uid uuid NOT NULL REFERENCES workspaces ON DELETE CASCADE,
  number        bigint NOT NULL,
  scope         uuid NOT NULL,
  run_uid       uuid REFERENCES runs ON DELETE CASCADE,
  run           uuid,
  hash          text NOT NULL,
  name          text NOT NULL,
  type          text NOT NULL,
  size          bigint NOT NULL,
  author        text NOT NULL,
  task_uid      uuid,
  created_at    timestamptz NOT NULL,
  PRIMARY KEY (workspace_uid, number)
);
CREATE INDEX artifacts_run ON artifacts (run_uid);
CREATE INDEX artifacts_hash ON artifacts (hash);

CREATE TABLE records (
  workspace_uid uuid NOT NULL REFERENCES workspaces ON DELETE CASCADE,
  number        bigint NOT NULL,
  scope         uuid NOT NULL,
  run_uid       uuid REFERENCES runs ON DELETE CASCADE,
  run           uuid,
  collection    text NOT NULL,
  revision      bigint NOT NULL,
  data          jsonb NOT NULL,
  author        text NOT NULL,
  editor        text NOT NULL,             -- who changed it last
  task_uid      uuid,
  created_at    timestamptz NOT NULL,
  updated_at    timestamptz NOT NULL,
  PRIMARY KEY (workspace_uid, number)
);
CREATE INDEX records_scope ON records (scope, collection, number);
CREATE INDEX records_run ON records (run_uid);
CREATE INDEX records_data ON records USING gin (data jsonb_path_ops);

CREATE TABLE work_items (
  scope         uuid NOT NULL,
  workspace_uid uuid NOT NULL REFERENCES workspaces ON DELETE CASCADE,
  key           text NOT NULL,             -- the name without case and outer spaces
  run_uid       uuid REFERENCES runs ON DELETE CASCADE,
  run           uuid,
  name          text NOT NULL,
  state         text NOT NULL CHECK (state IN ('claimed', 'done')),
  holder        text NOT NULL,
  task_uid      uuid NOT NULL,
  result        text NOT NULL DEFAULT '',
  claimed_at    timestamptz NOT NULL,
  done_at       timestamptz,
  PRIMARY KEY (workspace_uid, scope, key)
);
CREATE INDEX work_items_run ON work_items (run_uid);
CREATE INDEX work_items_task ON work_items (task_uid);

ALTER TABLE runs ADD COLUMN ended_at timestamptz;
UPDATE runs SET ended_at = now() WHERE phase IN ('Succeeded', 'Failed', 'Cancelled');

GRANT SELECT, INSERT, UPDATE, DELETE ON workspaces, branches, commits, artifacts, records, work_items TO specter_app;
