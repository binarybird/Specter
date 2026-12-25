-- Several agents in a run, each with several conversations.

ALTER TABLE agents ADD COLUMN mark bigint NOT NULL DEFAULT 0; -- raised when there is something new for the agent

ALTER TABLE runs ADD COLUMN result json;
UPDATE runs r SET result = t.result FROM tasks t WHERE t.run_uid = r.uid;

ALTER TABLE tasks
  ADD COLUMN name          text NOT NULL DEFAULT 'root',
  ADD COLUMN position      int NOT NULL DEFAULT 0,      -- order of creation in the run
  ADD COLUMN member        text,
  ADD COLUMN parent_uid    uuid REFERENCES tasks ON DELETE CASCADE,
  ADD COLUMN creator       uuid,                        -- the conversation to tell about its outcome
  ADD COLUMN depends_on    uuid[] NOT NULL DEFAULT '{}',
  ADD COLUMN run_anyway    boolean NOT NULL DEFAULT false,
  ADD COLUMN review        jsonb,
  ADD COLUMN round         int NOT NULL DEFAULT 0,
  ADD COLUMN budget        jsonb NOT NULL DEFAULT '{}',
  ADD COLUMN limit_reached jsonb,
  ALTER COLUMN input TYPE json USING input::json,       -- as for results, jsonb refuses some text that models write
  ALTER COLUMN result_schema TYPE json USING result_schema::json,
  ALTER COLUMN agent_uid DROP NOT NULL;
UPDATE tasks t SET member = a.member FROM agents a WHERE a.uid = t.agent_uid;
ALTER TABLE tasks ALTER COLUMN name DROP DEFAULT, ALTER COLUMN member SET NOT NULL,
  ADD UNIQUE (run_uid, name);

CREATE TABLE conversations (
  uid         uuid PRIMARY KEY,
  run_uid     uuid NOT NULL REFERENCES runs ON DELETE CASCADE,
  agent_uid   uuid NOT NULL REFERENCES agents ON DELETE CASCADE,
  kind        text NOT NULL CHECK (kind IN ('task', 'review', 'general')),
  task_uid    uuid REFERENCES tasks ON DELETE CASCADE,
  open        boolean NOT NULL DEFAULT true,
  resting     boolean NOT NULL DEFAULT false,           -- it makes no model call until something new arrives
  waiting_for uuid[] NOT NULL DEFAULT '{}',             -- messages whose answers a tool call waits for
  created_at  timestamptz NOT NULL
);
CREATE INDEX conversations_agent ON conversations (agent_uid);
CREATE UNIQUE INDEX conversations_general ON conversations (agent_uid) WHERE kind = 'general';

-- Each existing task gets a conversation with the task's own UID, so that its
-- turns and ledger lines keep their meaning.
INSERT INTO conversations (uid, run_uid, agent_uid, kind, task_uid, open, resting, created_at)
  SELECT uid, run_uid, agent_uid, 'task', uid, phase IN ('Queued', 'Running', 'Blocked'), phase = 'Blocked', created_at FROM tasks;
UPDATE tasks SET phase = 'Running' WHERE phase = 'Queued';

ALTER TABLE messages RENAME TO turns;
ALTER TABLE turns RENAME COLUMN task_uid TO conversation_uid;
ALTER TABLE turns DROP CONSTRAINT messages_task_uid_fkey,
  ADD FOREIGN KEY (conversation_uid) REFERENCES conversations ON DELETE CASCADE;

ALTER TABLE ledger ADD COLUMN conversation_uid uuid;
UPDATE ledger SET conversation_uid = task_uid;
ALTER TABLE ledger ALTER COLUMN conversation_uid SET NOT NULL, ALTER COLUMN task_uid DROP NOT NULL;
CREATE INDEX ledger_conversation ON ledger (conversation_uid);

CREATE TABLE inbox (
  id                uuid PRIMARY KEY,                   -- chosen by the sender, so that a repeat is noticed
  run_uid           uuid NOT NULL REFERENCES runs ON DELETE CASCADE,
  number            bigint NOT NULL,                    -- what models call it: m12
  to_agent          uuid NOT NULL REFERENCES agents ON DELETE CASCADE,
  from_agent        uuid REFERENCES agents ON DELETE CASCADE, -- null for Specter
  kind              text NOT NULL CHECK (kind IN ('tell', 'ask', 'reply', 'notice')),
  type              text NOT NULL,
  body              json NOT NULL,
  thread            uuid NOT NULL,
  depth             int NOT NULL,
  reply_to          uuid REFERENCES inbox ON DELETE CASCADE,
  from_conversation uuid,
  conversation      uuid NOT NULL REFERENCES conversations ON DELETE CASCADE,
  deadline          timestamptz,
  state             text NOT NULL CHECK (state IN ('accepted', 'consumed', 'withdrawn', 'dead')),
  answered          boolean NOT NULL DEFAULT false,     -- an ask that needs no reply any more
  reason            text NOT NULL DEFAULT '',
  created_at        timestamptz NOT NULL,
  UNIQUE (run_uid, number)
);
CREATE INDEX inbox_conversation ON inbox (conversation, number);
CREATE INDEX inbox_to ON inbox (to_agent) WHERE state = 'accepted';
CREATE INDEX inbox_thread ON inbox (thread);
CREATE INDEX inbox_from ON inbox (from_conversation);

CREATE TABLE reviews (
  uid              uuid PRIMARY KEY,
  task_uid         uuid NOT NULL REFERENCES tasks ON DELETE CASCADE,
  round            int NOT NULL,
  agent_uid        uuid REFERENCES agents ON DELETE CASCADE, -- null until an agent can take it
  conversation_uid uuid REFERENCES conversations ON DELETE CASCADE,
  decision         text NOT NULL DEFAULT '',            -- approved or rejected
  reasons          text NOT NULL DEFAULT '',
  created_at       timestamptz NOT NULL,
  UNIQUE (task_uid, round)
);

CREATE TABLE timers (
  uid              uuid PRIMARY KEY,
  conversation_uid uuid NOT NULL REFERENCES conversations ON DELETE CASCADE,
  fire_at          timestamptz NOT NULL,
  note             text NOT NULL
);

GRANT SELECT, INSERT, UPDATE, DELETE ON conversations, turns, inbox, reviews, timers TO specter_app;
