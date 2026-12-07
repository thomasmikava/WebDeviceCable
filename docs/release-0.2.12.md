# WebDeviceCable 0.2.12

Turn on **Allow subagents** under **Connection → Access** and select **Save changes** to let Codex, Claude Code, or OpenCode delegate text tasks. It defaults to Off and is independent of the connection's web and file settings.

- Codex and Claude Code use WDC-managed child sessions with the parent connection's permissions. Stopping the parent stops its children.
- OpenCode uses its native subagents and the agents and permissions you configured in OpenCode. WDC tracks child sessions and stops them with the parent.

Saving a change to this setting ends active text requests and sessions for these programs. Start a new request to apply the new setting.
