-- The budget limit that an agent paused at.
ALTER TABLE agents ADD COLUMN limit_reached jsonb;
