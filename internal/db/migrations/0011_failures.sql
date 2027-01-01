-- An agent may have another general conversation once the last one has ended.
DROP INDEX conversations_general;
CREATE UNIQUE INDEX conversations_general ON conversations (agent_uid) WHERE kind = 'general' AND open;

ALTER TABLE inbox ADD COLUMN rule int;               -- the allow entry that permitted it; null for replies and notices
ALTER TABLE inbox ADD COLUMN resend_of uuid REFERENCES inbox ON DELETE SET NULL;
ALTER TABLE inbox ADD COLUMN dead_at timestamptz;    -- when it became a dead letter
ALTER TABLE inbox ADD COLUMN closed_by text NOT NULL DEFAULT ''; -- of a dead letter: resent or discarded
UPDATE inbox SET dead_at = created_at WHERE state = 'dead';
CREATE INDEX inbox_resend_of ON inbox (resend_of) WHERE resend_of IS NOT NULL; -- or deleting a message reads them all
CREATE INDEX inbox_reply_to ON inbox (reply_to) WHERE reply_to IS NOT NULL;
CREATE INDEX inbox_rate ON inbox (from_agent, rule, created_at) WHERE rule IS NOT NULL;

-- Failed messages, as far as the team's onFailure needs them.
CREATE TABLE message_failures (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  agent_uid  uuid NOT NULL REFERENCES agents ON DELETE CASCADE,
  class      text NOT NULL,
  created_at timestamptz NOT NULL
);
CREATE INDEX message_failures_agent ON message_failures (agent_uid, class, id);

CREATE TABLE escalations (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  run_uid    uuid NOT NULL REFERENCES runs ON DELETE CASCADE,
  agent_uid  uuid NOT NULL REFERENCES agents ON DELETE CASCADE,
  told       uuid REFERENCES agents ON DELETE SET NULL, -- null: nobody could be
  class      text NOT NULL,                          -- of a message failure, or 'agent'
  code       text NOT NULL,
  failures   int NOT NULL,
  paused     boolean NOT NULL DEFAULT false,
  notice     uuid REFERENCES inbox ON DELETE SET NULL,  -- what the supervisor was sent
  created_at timestamptz NOT NULL
);
CREATE INDEX escalations_run ON escalations (run_uid, id);
CREATE INDEX escalations_notice ON escalations (notice) WHERE notice IS NOT NULL;
GRANT SELECT, INSERT, UPDATE, DELETE ON message_failures, escalations TO specter_app;
