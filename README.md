# WebDeviceCable

Connect your apps to Codex, Claude Code or OpenCode using the client installed on your computer.

WDC runs on **macOS, Windows and Linux**. It supports streaming text, structured JSON, continuing conversations, files and app tools. Codex also supports image generation and editing. OpenCode uses its configured model provider, billing and tool permissions.

[Website](https://thomasmikava.github.io/WebDeviceCable/) · [Download WDC](https://github.com/thomasmikava/WebDeviceCable/releases) · [Installation instructions](INSTALL.md) · [Testing checklist](docs/testing.md)

## Run

1. Install and configure **Codex**, **Claude Code** or **OpenCode**.
2. Install WDC and open it from Applications, the Start menu or your Linux applications menu. No Node.js or Python is needed.
3. In a supported app, click **Connect to WebDeviceCable**.
4. Approve the connection in WDC and choose its program. For OpenCode, first grant it access in the connection’s permissions. If launching fails, use invitation pairing instead.

WDC stays in your menu bar or system tray. Closing its control panel keeps it running; **Quit WebDeviceCable** stops it. Settings → **Run test** checks the connection without calling an AI model.

The Developer ID releases include notarized Mac downloads with automatic updates. Windows, Linux and earlier community Mac builds use manual updates. See the installation guide for OS approval steps. Native AI execution on Windows/Linux is still being tested by early users.

## Add WDC to your app

| Integration | npm package | Guide |
| --- | --- | --- |
| Browser → desktop directly | [`@webdevicecable/sdk`](https://www.npmjs.com/package/@webdevicecable/sdk) | [Browser integration](docs/integrate.md) |
| Backend → self-hosted relay → desktop | [`@webdevicecable/relay`](https://www.npmjs.com/package/@webdevicecable/relay) | [Backend integration and Docker setup](docs/relay.md) |

Both packages support ESM, CommonJS and TypeScript. One relay can serve multiple independently registered projects. Native provider credentials stay on the user's computer.

## Documentation

- [AI programs and profiles](docs/ai-programs.md) · [Capabilities and limits](docs/native-execution.md)
- [Permissions and security](docs/security.md) · [Privacy](PRIVACY.md)
- [Running, updating and troubleshooting](docs/operations.md)
- [Development and contributing](CONTRIBUTING.md) · [Building releases](docs/releases.md)

[MIT licensed](LICENSE). Native clients and provider services retain their own [terms and notices](THIRD_PARTY_NOTICES.md).
