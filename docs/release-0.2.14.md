# WebDeviceCable 0.2.14

- Codex returns the completed final answer as the job output. Commentary remains visible while the job runs, and JSON schema validation uses the final answer.
- Claude Code uses the terminal result even when it is empty, so earlier streamed text cannot become the completed answer.
- OpenCode returns the final assistant message without including text from earlier tool steps.
