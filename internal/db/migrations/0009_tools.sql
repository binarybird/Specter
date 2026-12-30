-- What a server said about its tools, for one revision of a ToolServer.
CREATE TABLE tool_definitions (
  server_uid  uuid NOT NULL REFERENCES objects ON DELETE CASCADE,
  revision    bigint NOT NULL,
  name        text NOT NULL,
  hash        text NOT NULL,
  description text NOT NULL,
  schema      jsonb NOT NULL,
  seen_at     timestamptz NOT NULL,
  accepted_at timestamptz,                    -- null while a changed one waits
  earlier     timestamptz[] NOT NULL DEFAULT '{}', -- when it was accepted before, if the server went back to it
  PRIMARY KEY (server_uid, revision, name, hash)
);

-- The image that a revision of a SandboxProfile meant when it was first used.
CREATE TABLE image_digests (
  profile_uid uuid NOT NULL REFERENCES objects ON DELETE CASCADE,
  revision    bigint NOT NULL,
  digest      text NOT NULL,
  PRIMARY KEY (profile_uid, revision)
);

-- Calls that were about to leave Specter. One without an end may have taken effect.
CREATE TABLE tool_calls (
  conversation uuid NOT NULL REFERENCES conversations ON DELETE CASCADE,
  call_id      text NOT NULL,
  server       text NOT NULL,
  tool         text NOT NULL,
  args_size    bigint NOT NULL,
  args_hash    text NOT NULL,
  started_at   timestamptz NOT NULL,
  attempts     int NOT NULL DEFAULT 1,
  finished_at  timestamptz,
  PRIMARY KEY (conversation, call_id)
);
CREATE INDEX tool_calls_unfinished ON tool_calls (started_at) WHERE finished_at IS NULL;

-- The hashes of images in a turn's tool results.
ALTER TABLE turns ADD COLUMN images text[];

GRANT SELECT, INSERT, UPDATE, DELETE ON tool_definitions, image_digests, tool_calls TO specter_app;
