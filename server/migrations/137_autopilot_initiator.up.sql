-- The person whose request scheduled runs of this autopilot carry. created_by
-- cannot serve: an autopilot created by an agent records the agent's token
-- owner there. NULL means unknown. Existing rows keep the creator.
ALTER TABLE autopilot ADD COLUMN initiator_user_id UUID;
UPDATE autopilot SET initiator_user_id = created_by_id WHERE created_by_type = 'member';
