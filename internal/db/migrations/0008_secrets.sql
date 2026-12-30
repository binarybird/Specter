CREATE TABLE secret_values (
  uid        uuid NOT NULL REFERENCES objects ON DELETE CASCADE,
  key        text NOT NULL,
  master     text NOT NULL,            -- which master key protects value_key
  value_key  bytea NOT NULL,
  value      bytea NOT NULL,
  short      boolean NOT NULL,         -- under 8 characters, so it is not looked for in text
  updated_at timestamptz NOT NULL,
  PRIMARY KEY (uid, key)
);

-- Rises with every change to a project's secrets, so that caches notice.
CREATE TABLE secret_versions (
  project text PRIMARY KEY,
  version bigint NOT NULL
);

ALTER TABLE conversations
  ADD COLUMN view_from      bigint NOT NULL DEFAULT 0,  -- the first turn that the model still sees
  ADD COLUMN context_tokens bigint NOT NULL DEFAULT 0,  -- the size of the last call, as the provider reported it
  ADD COLUMN edits          bigint NOT NULL DEFAULT 0;  -- rises when a stored turn differs from what the host sent

ALTER TABLE agents ADD COLUMN message text NOT NULL DEFAULT ''; -- explains the reason, for people

GRANT SELECT, INSERT, UPDATE, DELETE ON secret_values, secret_versions TO specter_app;
