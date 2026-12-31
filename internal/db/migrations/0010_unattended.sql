-- Whether a run may wait for a person. Those that exist already do.
ALTER TABLE runs ADD COLUMN interactive boolean NOT NULL DEFAULT true;
ALTER TABLE runs ALTER COLUMN interactive SET DEFAULT false;
ALTER TABLE tasks ADD COLUMN blocks int NOT NULL DEFAULT 0; -- how often it was blocked
ALTER TABLE agents ADD COLUMN paused_at timestamptz;
