-- An agent may have another general conversation once the last one has ended.
DROP INDEX conversations_general;
CREATE UNIQUE INDEX conversations_general ON conversations (agent_uid) WHERE kind = 'general' AND open;
