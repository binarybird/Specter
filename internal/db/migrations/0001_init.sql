CREATE TABLE objects (
  uid        uuid PRIMARY KEY,
  project    text NOT NULL,
  kind       text NOT NULL,
  name       text NOT NULL,
  revision   bigint NOT NULL,
  labels     jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL,
  UNIQUE (project, kind, name)
);

-- Kept after an object is deleted, because runs and audit entries name revisions.
CREATE TABLE object_revisions (
  uid      uuid NOT NULL,
  revision bigint NOT NULL,
  spec     jsonb NOT NULL,
  PRIMARY KEY (uid, revision)
);

CREATE TABLE operations (
  caller       text NOT NULL,
  key          text NOT NULL,
  request_hash text NOT NULL,
  response     jsonb,
  created_at   timestamptz NOT NULL,
  PRIMARY KEY (caller, key)
);

-- One sequence serves every stream. Numbers rise within each, and gaps are allowed.
CREATE SEQUENCE audit_sequence CACHE 1;

CREATE TABLE audit_entries (
  stream    text NOT NULL,
  sequence  bigint NOT NULL,
  id        uuid NOT NULL UNIQUE,
  operation text NOT NULL,
  action    text NOT NULL,
  target_id text NOT NULL,
  entry     text NOT NULL,          -- canonical JSON, exactly as hashed
  time      timestamptz NOT NULL,
  actor     text NOT NULL DEFAULT '',
  outcome   text NOT NULL DEFAULT '',
  run       text NOT NULL DEFAULT '',
  task      text NOT NULL DEFAULT '',
  PRIMARY KEY (stream, sequence),
  UNIQUE (operation, action, target_id)
);
CREATE INDEX audit_entries_time ON audit_entries (stream, time);
CREATE INDEX audit_entries_run ON audit_entries (stream, run);

CREATE TABLE snapshots (
  hash text PRIMARY KEY,
  body text NOT NULL
);

CREATE TABLE runs (
  uid        uuid PRIMARY KEY REFERENCES objects ON DELETE CASCADE,
  snapshot   text NOT NULL REFERENCES snapshots,
  phase      text NOT NULL,
  reason     text NOT NULL DEFAULT '',
  paused     boolean NOT NULL DEFAULT false,
  budget     jsonb NOT NULL,
  created_at timestamptz NOT NULL
);

CREATE TABLE agents (
  uid      uuid PRIMARY KEY,
  run_uid  uuid NOT NULL REFERENCES runs ON DELETE CASCADE,
  member   text NOT NULL,
  idx      int NOT NULL,
  epoch    bigint NOT NULL DEFAULT 0,
  state    text NOT NULL,
  reason   text NOT NULL DEFAULT '',
  restarts int NOT NULL DEFAULT 0,
  UNIQUE (run_uid, member, idx)
);

CREATE TABLE tasks (
  uid           uuid PRIMARY KEY,
  run_uid       uuid NOT NULL REFERENCES runs ON DELETE CASCADE,
  agent_uid     uuid NOT NULL REFERENCES agents ON DELETE CASCADE,
  phase         text NOT NULL,
  reason        text NOT NULL DEFAULT '',
  input         jsonb NOT NULL,
  result_schema jsonb,
  result        json,
  deadline      timestamptz NOT NULL,
  created_at    timestamptz NOT NULL
);
CREATE INDEX tasks_run ON tasks (run_uid);

CREATE TABLE messages (
  task_uid uuid NOT NULL REFERENCES tasks ON DELETE CASCADE,
  seq      bigint NOT NULL,
  epoch    bigint NOT NULL,
  body     json NOT NULL,         -- not jsonb, which refuses some model output
  PRIMARY KEY (task_uid, seq)
);

-- One line for each model call. Lines outlive their run, like audit entries.
CREATE TABLE ledger (
  id             uuid PRIMARY KEY,
  project        text NOT NULL,
  run_uid        uuid NOT NULL,
  task_uid       uuid NOT NULL,
  agent_uid      uuid NOT NULL,
  endpoint       text NOT NULL,
  model          text NOT NULL,
  state          text NOT NULL CHECK (state IN ('reserved', 'actual', 'estimated')),
  tokens         bigint NOT NULL,
  cached_tokens  bigint NOT NULL,
  turns          bigint NOT NULL,
  active_ms      bigint NOT NULL,
  created_at     timestamptz NOT NULL
);
CREATE INDEX ledger_run ON ledger (run_uid);
CREATE INDEX ledger_task ON ledger (task_uid);

GRANT USAGE ON SCHEMA public TO specter_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON objects, operations, runs, agents, tasks, messages, ledger TO specter_app;
GRANT SELECT, INSERT ON object_revisions, snapshots, audit_entries TO specter_app;
GRANT USAGE ON SEQUENCE audit_sequence TO specter_app;
