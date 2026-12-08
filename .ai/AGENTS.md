# WebDeviceCable releases

- Treat a request to deploy or release a new desktop version as a request to publish the next stable GitHub release and mark it **Latest**, unless the maintainer explicitly requests a draft or prerelease.
- Start from current `main` and include the requested changes. Use an isolated worktree if another checkout has ongoing edits.
- Follow the notarized desktop release workflow in [docs/releases.md](../docs/releases.md#notarized-desktop-release-with-mac-automatic-updates). Sign the Apple silicon and Intel apps and installers with the existing Developer ID identities, notarize and staple the Mac downloads, and publish the verified Sparkle update feeds.
- Keep release signing keys and the notarization profile in their existing private storage. Verify the public release is marked **Latest** and that its assets match the signed checksums before reporting completion.
