-- The person whose request led an agent to create an issue. creator_id cannot
-- serve: it names the agent. Automatic restarts act for this person. No row
-- means unknown, or a member-created issue, whose creator is the requester.
-- user_id has no foreign key: a deleted user must stay known, not unknown.
CREATE TABLE issue_requester (
    issue_id UUID PRIMARY KEY REFERENCES issue(id) ON DELETE CASCADE,
    user_id UUID NOT NULL
);

-- Existing issues: keep the role limit where an earlier run shows it applies.
INSERT INTO issue_requester (issue_id, user_id)
SELECT DISTINCT ON (i.id) i.id, t.initiator_user_id
FROM issue i
JOIN agent_task_queue t ON t.issue_id = i.id
JOIN member m ON m.workspace_id = i.workspace_id AND m.user_id = t.initiator_user_id
WHERE i.creator_type = 'agent' AND m.role = 'general_user'
ORDER BY i.id, t.created_at;
