# WebDeviceCable 0.2.8

Connection owners can let an app search the web and open public pages, run
shell commands in an editable shared folder, and use selected MCP servers and
connectors from Codex or Claude Code. Shell internet access is a separate
setting and starts off when the coding folder changes. These grants apply to
requests that use App tools or Workspace mode.

Apps can preselect web access at pairing with `permissionDefaults.webAccess`.
The owner sees who suggested it and can clear the checkbox before connecting.
Existing connections can enable web access in **Access** without pairing again.

The Access editor summarizes grants and lets owners review or remove changed
integrations individually. Claude project MCP can use a shared read-only folder
with shell access off. Local integrations require separate confirmation, with
renewed approval when their working folder changes. Removing a folder revokes
its scoped grants. The editor previews those removals before saving.

The 0.2.8 browser and relay SDKs carry the optional pairing default. To use the
suggestion through a hosted relay, update that deployment as well as the SDK and
desktop. See [connection review](connection-review.md) and
[native execution](native-execution.md) for details.

The community downloads use manual installation and updates. macOS apps are
signed ad hoc, and Windows installers are unsigned. See [installation](../INSTALL.md).
