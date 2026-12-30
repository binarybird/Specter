-- For counting what each agent of a run did in its workspaces.
CREATE INDEX commits_by ON commits (run);
CREATE INDEX artifacts_by ON artifacts (run);
CREATE INDEX records_by ON records (run);
CREATE INDEX work_items_by ON work_items (run);
CREATE INDEX records_changed ON records (editor text_pattern_ops) WHERE editor <> author;
