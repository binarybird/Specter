-- A reason is always one of Specter's own words. What an agent says when it
-- blocks its task is kept apart from it.

ALTER TABLE tasks ADD COLUMN note text NOT NULL DEFAULT '';
UPDATE tasks SET note = reason, reason = 'AgentBlocked' WHERE phase = 'Blocked'
  AND reason NOT IN ('AgentFailed', 'ReviewStalled', 'ReviewRejected', 'NoProgress')
  AND NOT (reason = 'BudgetExceeded' AND limit_reached IS NOT NULL);
