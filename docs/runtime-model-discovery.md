# Runtime model catalog (NEX-3431)

Codex uses the local binary's `debug models --bundled` catalog, keyed by
binary path/version and cached for 60 seconds. New IDs and advertised
effort levels require no source edit. A missing/empty/malformed catalog
is an explicit error, not an invented capability. The bundled catalog
does not guarantee account entitlement. Existing model labels are retained
where available. Use an explicit model for a non-default effort; default
model selection in the CLI itself remains unchanged.

Claude Code's installed help exposes effort tokens and model aliases/full
names, but no machine-readable per-model list. For confirmed new models,
set this **daemon environment** JSON mapping (example fixture only):

    MULTICA_CLAUDE_MODEL_EFFORTS='{"claude-future-fixture":["high"]}'

An entry overrides the baseline model's effort list or adds a new model.
An empty array declares no effort control. Operators must confirm model
and effort support using their installed CLI before configuring it.
Unknown Claude models without configured effort remain manually selectable
with effort unset; unsupported or unverifiable explicit effort fails
rather than silently being dropped. Cross-provider model checks remain intact.
No production changes are performed by this PR.

Rollback after a future approved deployment: revert the PR, rebuild the
server and daemon from the previous approved SHA, drain tasks before
replacing the daemon, and remove the optional env setting. Compare model
list and a fixture task before restoring availability. No DB schema/data
migration is required.
