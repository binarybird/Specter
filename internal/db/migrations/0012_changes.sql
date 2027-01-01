-- What changed, for those who watch. Triggers write it, so that no statement
-- can forget to. There is one row for each object and transaction.
CREATE TABLE changes (
  uid     uuid NOT NULL,                -- of an object; what belongs to a run counts as the run
  xid     xid8 NOT NULL DEFAULT pg_current_xact_id(),
  kind    text,                         -- this and the next two only if the object itself changed
  project text,
  name    text,
  at      timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (xid, uid)
);
CREATE INDEX changes_at ON changes (at);

-- The newest transaction whose changes were forgotten.
-- Transactions are numbered by the server, so positions are only good on the one
-- where they were made, and within one history of it.
CREATE TABLE changes_forgotten (xid xid8 NOT NULL, history uuid NOT NULL, server text NOT NULL);
INSERT INTO changes_forgotten VALUES ('0', gen_random_uuid(), '');

GRANT SELECT, INSERT, UPDATE, DELETE ON changes TO specter_app;
GRANT SELECT, UPDATE ON changes_forgotten TO specter_app;

CREATE FUNCTION note_change(changed uuid) RETURNS void LANGUAGE sql AS
  $$ INSERT INTO changes (uid) SELECT changed WHERE changed IS NOT NULL ON CONFLICT DO NOTHING $$;

CREATE FUNCTION object_changed() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE o objects := coalesce(NEW, OLD);
BEGIN
  INSERT INTO changes (uid, kind, project, name) VALUES (o.uid, o.kind, o.project, o.name)
    ON CONFLICT (xid, uid) DO UPDATE SET kind = excluded.kind, project = excluded.project, name = excluded.name;
  RETURN NULL;
END $$;
CREATE TRIGGER changed AFTER INSERT OR UPDATE OR DELETE ON objects FOR EACH ROW EXECUTE FUNCTION object_changed();

-- For tables with the column uid, run_uid or run.
CREATE FUNCTION uid_changed() RETURNS trigger LANGUAGE plpgsql AS
  $$ BEGIN PERFORM note_change(coalesce(NEW.uid, OLD.uid)); RETURN NULL; END $$;
CREATE FUNCTION run_uid_changed() RETURNS trigger LANGUAGE plpgsql AS
  $$ BEGIN PERFORM note_change(coalesce(NEW.run_uid, OLD.run_uid)); RETURN NULL; END $$;
CREATE FUNCTION run_changed() RETURNS trigger LANGUAGE plpgsql AS
  $$ BEGIN PERFORM note_change(coalesce(NEW.run, OLD.run)); RETURN NULL; END $$;

-- *<> compares rows as they are stored, since json has no equality.
CREATE TRIGGER changed AFTER INSERT OR DELETE ON runs FOR EACH ROW EXECUTE FUNCTION uid_changed();
CREATE TRIGGER updated AFTER UPDATE ON runs FOR EACH ROW WHEN (OLD.* *<> NEW.*) EXECUTE FUNCTION uid_changed();
CREATE TRIGGER changed AFTER INSERT OR UPDATE OR DELETE ON secret_values FOR EACH ROW EXECUTE FUNCTION uid_changed();

CREATE TRIGGER changed AFTER INSERT OR DELETE ON tasks FOR EACH ROW EXECUTE FUNCTION run_uid_changed();
CREATE TRIGGER updated AFTER UPDATE ON tasks FOR EACH ROW WHEN (OLD.* *<> NEW.*) EXECUTE FUNCTION run_uid_changed();
CREATE TRIGGER changed AFTER INSERT OR DELETE ON agents FOR EACH ROW EXECUTE FUNCTION run_uid_changed();
CREATE TRIGGER updated AFTER UPDATE OF epoch, state, reason, message, restarts, limit_reached ON agents FOR EACH ROW
  WHEN ((OLD.epoch, OLD.state, OLD.reason, OLD.message, OLD.restarts, OLD.limit_reached) IS DISTINCT FROM (NEW.epoch, NEW.state, NEW.reason, NEW.message, NEW.restarts, NEW.limit_reached))
  EXECUTE FUNCTION run_uid_changed();
-- From these follows whether an agent is idle or only waits.
CREATE TRIGGER changed AFTER INSERT OR DELETE ON conversations FOR EACH ROW EXECUTE FUNCTION run_uid_changed();
CREATE TRIGGER updated AFTER UPDATE OF open, resting, waiting_for ON conversations FOR EACH ROW
  WHEN ((OLD.open, OLD.resting, OLD.waiting_for) IS DISTINCT FROM (NEW.open, NEW.resting, NEW.waiting_for))
  EXECUTE FUNCTION run_uid_changed();
CREATE TRIGGER changed AFTER INSERT OR DELETE ON inbox FOR EACH ROW EXECUTE FUNCTION run_uid_changed();
CREATE TRIGGER updated AFTER UPDATE OF state, answered, conversation ON inbox FOR EACH ROW EXECUTE FUNCTION run_uid_changed();
CREATE TRIGGER changed AFTER INSERT OR UPDATE OR DELETE ON ledger FOR EACH ROW EXECUTE FUNCTION run_uid_changed();
CREATE TRIGGER changed AFTER INSERT OR DELETE ON escalations FOR EACH ROW EXECUTE FUNCTION run_uid_changed();

CREATE FUNCTION timer_changed() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
  PERFORM note_change((SELECT run_uid FROM conversations WHERE uid = coalesce(NEW.conversation_uid, OLD.conversation_uid))); RETURN NULL;
END $$;
CREATE TRIGGER changed AFTER INSERT OR DELETE ON timers FOR EACH ROW EXECUTE FUNCTION timer_changed();
CREATE FUNCTION review_changed() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
  PERFORM note_change((SELECT run_uid FROM tasks WHERE uid = coalesce(NEW.task_uid, OLD.task_uid))); RETURN NULL;
END $$;
CREATE TRIGGER changed AFTER INSERT OR UPDATE OR DELETE ON reviews FOR EACH ROW EXECUTE FUNCTION review_changed();

CREATE TRIGGER changed AFTER INSERT OR DELETE ON commits FOR EACH ROW EXECUTE FUNCTION run_changed();
CREATE TRIGGER changed AFTER INSERT OR DELETE ON artifacts FOR EACH ROW EXECUTE FUNCTION run_changed();
CREATE TRIGGER changed AFTER INSERT OR UPDATE OR DELETE ON work_items FOR EACH ROW EXECUTE FUNCTION run_changed();
CREATE TRIGGER changed AFTER INSERT OR UPDATE OR DELETE ON records FOR EACH ROW EXECUTE FUNCTION run_changed();
-- A record that another run changed last counts for that run too.
CREATE FUNCTION record_edited() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
  PERFORM note_change(r.uid) FROM objects w JOIN objects r ON r.project = w.project AND r.kind = 'TeamRun'
    AND r.name IN (split_part(NEW.editor, '/', 1), split_part(OLD.editor, '/', 1)) WHERE w.uid = NEW.workspace_uid;
  RETURN NULL;
END $$;
CREATE TRIGGER edited AFTER UPDATE ON records FOR EACH ROW WHEN (NEW.editor <> OLD.editor) EXECUTE FUNCTION record_edited();

-- Which transaction wrote a turn, for those who follow a transcript.
ALTER TABLE turns ADD COLUMN xid xid8 NOT NULL DEFAULT pg_current_xact_id();

-- What a person said. It is not lost when the task that it was about ends.
ALTER TABLE inbox ADD COLUMN by_operator boolean NOT NULL DEFAULT false;

CREATE INDEX runs_newest ON runs (created_at DESC, uid DESC);
