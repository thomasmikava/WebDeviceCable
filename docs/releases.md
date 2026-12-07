# Building and releasing WebDeviceCable

Distribution is through GitHub downloads. The first community test release supports manual installation with ad-hoc macOS signatures and unsigned Windows binaries. No paid developer account, personal signing name or email is required. The separate publisher-signed stable channel retains trusted certificates, macOS notarization and automatic updates. Source builds and previews remain supported. Apple/Microsoft store review is separate from code signing, and an independent security review is recommended rather than required to implement the product.

The browser and backend libraries have a separate [npm release procedure](npm.md), including local artifact checks, first publication and the protected publishing workflow. Their version comes from the same root manifest. Building desktop archives or finalizing update metadata never publishes npm packages.

## Preview builds

Use Python 3.12+, Go 1.27.4+, Node.js and npm. macOS packaging needs Xcode command-line tools. Building Windows installers also needs NSIS 3 (`makensis`); release verification reads their embedded manifests with 7-Zip. On macOS install both with `brew install makensis sevenzip`; on Windows use `choco install nsis 7zip --yes`; on Debian/Ubuntu use `apt-get install nsis p7zip-full`. `WDC_MAKENSIS` and `WDC_7ZIP` can select explicit executable paths.

```sh
npm ci --ignore-scripts
BRIDGE_GO=go python3 scripts/package.py --target darwin/arm64
```

Select any of the six documented targets. Windows and Linux can be cross-compiled; the macOS launcher requires a macOS build host. Packages use the WebDeviceCable name. Source/configuration directories and protocol identifiers retain their existing names for compatibility. The packaging script writes local output under `dist`. Preview builds have automatic updates disabled and cannot install official updates.

Downloads use readable OS/processor names: `Windows-x64-Setup.exe` (Intel/AMD), `Windows-ARM64-Setup.exe`, `macOS-Intel.pkg` / `.zip`, `macOS-Apple-Silicon.pkg` / `.zip`, and `Linux-x64.tar.gz` / `Linux-ARM64.tar.gz`. Each starts with `WebDeviceCable-VERSION-`. Go target arguments and embedded target IDs retain `amd64`, `arm64` and `darwin`; those internal names no longer appear in new download filenames. Do not rename or replace previously published release assets.

The NSIS setup wizard bundles the existing PowerShell installer and removal scripts. It installs for the current user without elevation, supports silent `/S` installation without opening WDC, and upgrades older ZIP/script installations in the same location. Start-menu shortcuts, URL registration, Installed Apps removal and retained private data use the same paths as before. Neither NSIS nor 7-Zip is needed on the user's PC.

## Community test release (manual updates)

Keep a persistent Ed25519 private key outside the checkout in a private directory. `keygen` creates it with owner-only permissions and refuses to overwrite it. Commit only its public PEM to `keys/community-release.pub`; this key authenticates download checksums, not an OS publisher identity. Back up the private key privately before relying on it for future releases.

```sh
node scripts/release.mjs keygen --private-key /private/location/community-release-private.pem
node scripts/release.mjs public-key --private-key /private/location/community-release-private.pem --pem > keys/community-release.pub
export WDC_RELEASE_PUBLIC_KEY="$(node scripts/release.mjs public-key --private-key /private/location/community-release-private.pem)"
BRIDGE_GO=go python3 scripts/package.py --community --out-dir .cache/community-release
node scripts/release.mjs prepare-community --dir .cache/community-release \
  --private-key /private/location/community-release-private.pem
node scripts/release.mjs verify-community --dir .cache/community-release \
  --public-key keys/community-release.pub
```

Build all six targets on macOS, where Xcode tools provide both native launcher architectures and `.pkg` creation. Commit the exact source before building/finalizing; embedded manifests bind that commit, version, target, manual-update policy and public release key. Community preparation requires two Windows EXE installers, two Linux archives, two macOS archives and two macOS installers, rejects mixed builds, and signs the complete checksum list. Windows community/preview builds produce no ZIP download. Verification reads each Windows EXE's embedded manifest without executing the installer; the verifier also accepts the original archive names for existing releases. It never generates `updates.json` or Sparkle feeds. Community binaries remain unable to install official updates, including when saved preferences previously enabled them. macOS signs each executable and the app ad hoc; Windows binaries and installers have no Authenticode signature. No machine-wide certificate trust changes are required or recommended.

Upload only the eight downloads listed above, `INSTALL.md`, `build-manifest.json`, `RELEASE_PUBLIC_KEY.pem`, `SHA256SUMS` and `SHA256SUMS.sig` to a **draft prerelease** tagged `vVERSION`. Do not upload staging folders, local caches or private keys. The npm packages are already distributed independently; this release does not republish them. Check the final download list and publish the prerelease when ready to invite testers. Keep Windows/Linux native-provider and clean-machine browser checks explicitly pending for [early-user testing](testing.md). The separate signed stable channel still requires its native acceptance checks below.

The [website](https://thomasmikava.github.io/WebDeviceCable/) links the latest release that is not a pre-release. Publishing, promoting, editing or deleting a release rebuilds it; the build fails, and the previous site stays up, if any of the six installers or `SHA256SUMS` is missing. To rebuild by hand, run `gh workflow run pages.yml --ref main`. `npm run preview:site` shows it locally from the saved release data in `scripts/testdata/`.

## Notarized desktop release with Mac automatic updates

This workflow distributes Developer ID-signed Apple silicon and Intel packages and ZIPs with automatic updates. Windows and Linux use manual updates. The release includes an Ed25519-signed checksum list and signed update metadata. Each Mac architecture has a signed Sparkle feed and a separate app-only update ZIP.

1. Push a fresh `vMAJOR.MINOR.PATCH` tag whose version matches `package.json`. Dispatch the draft workflow from `main`. GitHub Actions builds all six targets, saves the eight downloads and checksums as a 30-day Actions artifact, and creates the GitHub draft. Copy the run ID from the workflow summary.

   ```sh
   gh workflow run release-draft.yml --ref main -f tag=vVERSION
   ```

2. On the Mac, use a clean checkout of that tag and authenticate `gh` locally with permission to read the Actions run and manage releases. Install Xcode command-line tools, Python 3.12+, Node.js, and 7-Zip (`brew install sevenzip`). Select your installed **Developer ID Application** and **Developer ID Installer** identities, the existing `notarytool` Keychain profile, and the existing community checksum private key. Set these variables locally.

   ```sh
   export WDC_SIGN_IDENTITY='Developer ID Application: NAME (TEAMID)'
   export WDC_INSTALLER_IDENTITY='Developer ID Installer: NAME (TEAMID)'
   export WDC_NOTARY_PROFILE='your-existing-profile'
   export WDC_COMMUNITY_RELEASE_KEY='/private/location/community-release-private.pem'
   export WDC_SPARKLE_KEY_FILE='/private/location/sparkle-ed25519.key'
   python3 scripts/release-macos.py advance vVERSION --run-id RUN_ID --wait 120
   ```

   Set `WDC_NOTARY_KEYCHAIN` only if the profile is in a specific Keychain. Keep the two signing keys backed up privately and reuse the same keys for the next release. GitHub uses the committed public keys to build the candidate and a scoped token to create the draft.

3. Rerun `python3 scripts/release-macos.py advance vVERSION --wait 120` after a timeout or restart. The default private store is `~/Library/Application Support/WebDeviceCable/Releases/vVERSION`. Use `--state-dir /absolute/private/directory` before the command to select another persistent owner-only store, and keep it for the life of the release. Both signed installers are saved and hashed before submission. `release.json` records the draft, Actions run, submitted hashes, and Apple IDs. On an interrupted submission, the command looks up the unique saved filename in Apple history. If Apple has no record of the upload, `advance --retry-missing` resends the original bytes. If history has duplicate entries, select the matching Apple submission with `advance --recover-id arm64=UUID` or `advance --recover-id amd64=UUID`. Keep the original signed installers and Apple logs even after the stapled copies are ready.

4. Once Apple accepts both submissions, `advance` checks the logs against the original hashes, staples copies, runs Gatekeeper for both packages and apps, and signs the final checksums and update feeds. Then publish from the Mac.

   ```sh
   python3 scripts/release-macos.py publish vVERSION
   ```

   The command verifies the draft assets before making the tag the latest release. It then downloads each public link and checks its SHA-256. Rerun `publish` to resume a partial upload, or `verify` to retry the public checks. If a draft asset differs from the verified copy, the command stops for review. Read Apple diagnostics in the saved `notary-*.json` files.

[Apple notarization workflow](https://developer.apple.com/documentation/security/customizing-the-notarization-workflow) · [GitHub draft releases](https://cli.github.com/manual/gh_release_create)

## Desktop icons

The desktop assets use the control panel's WDC symbol and favicon. To regenerate the Mac app and installer assets and Windows executable resources on macOS, install librsvg, ImageMagick, and Go, then run `sh scripts/rebuild-desktop-icons.sh`. Commit the generated assets with the source artwork so release builds can use them directly.

## Signing keys

Publisher certificates, notary credentials, the WebDeviceCable release key and the Sparkle key are maintainer secrets. Store them outside the source repository, with restricted permissions and encrypted backups. Never pass private key material as a command-line argument, commit it, include it in an artifact or make it available to pull-request builds.

Generate the WebDeviceCable update key once using `node scripts/release.mjs keygen --private-key /private/location/release.pem`. The tool prints only the public key. Compile that value as `WDC_RELEASE_PUBLIC_KEY`. Use Sparkle's `generate_keys --account WebDeviceCable` for its independent key; export its private key to secure storage and use the printed public key for `WDC_SPARKLE_PUBLIC_KEY`. The Sparkle distribution is pinned to 2.10.1 and checked against GitHub's SHA-256 digest before extraction. Its full license is in the third-party notices.

Public update keys are expected to be public. Official builds pin them and do not accept replacement keys or feeds from websites. Keep old signing keys during a planned overlap release. Clients that miss a key transition may need to install a new verified package manually; losing the trusted private key never justifies disabling verification. Fork maintainers must change their public keys and the repository/feed constants in the update package, packaging script and release tool.

## Build signed downloads

Set `WDC_RELEASE_PUBLIC_KEY` on each native build host. Build Windows on Windows with `WDC_WINDOWS_CERTIFICATE` set to the thumbprint of a trusted Authenticode certificate. Build macOS on macOS with `WDC_SIGN_IDENTITY` (Developer ID Application), `WDC_INSTALLER_IDENTITY` (Developer ID Installer), `WDC_NOTARY_PROFILE` (an existing notarytool keychain profile), and `WDC_SPARKLE_PUBLIC_KEY`.

Run `python3 scripts/package.py --release --target OS/ARCH` for each target. Missing signing configuration fails the official build. Build both macOS architectures on macOS and both Windows architectures on Windows. Linux needs the update public key but has no additional OS signing certificate requirement.

The script builds, signs nested executables/frameworks and outer bundles, creates archives/installers, submits macOS software for notarization, staples tickets and verifies final artifacts before hashing them. The `.pkg` payload is copied from the final signed/stapled app. Windows executable and installer-script signatures are checked before bundling, then the final setup EXE is signed and checked. Signing changes bytes: never reuse checksums from a previous preview or modify signed files afterward.

Only publisher-signed `--release` builds additionally produce `Windows-x64-Update.zip` and `Windows-ARM64-Update.zip` for the existing automatic updater. These are machine update payloads; users install `Setup.exe`. Community builds do not produce them. Keep these payloads when preparing the signed channel: older updater binaries require the ZIP format. The release tool binds each setup EXE to its matching update payload's source and target manifest before hashing both.

Collect the eight user downloads, both Windows automatic-update payloads and the SDK tarball in one local release directory. Finalize on macOS:

```sh
node scripts/release.mjs prepare --dir dist \
  --private-key /private/location/release.pem \
  --sparkle-dir .cache/sparkle-2.10.1 \
  --sparkle-key-file /private/location/sparkle.key
```

This verifies the archive manifests/version/public key, produces signed architecture-specific Sparkle feeds, signs `updates.json`, and writes final checksums. Keep build/validation evidence from each native signing host: finalization does not rerun Windows certificate checks on macOS. Review the exact files before manually creating a GitHub release tagged `vVERSION`. Upload the archives/installers, SDK tarball, `updates.json`, both appcast XML files and `SHA256SUMS` together before publishing. Never repoint an existing version to different bytes.

## Acceptance before publishing

Run the existing non-inference checks plus update tests. On native/clean OS environments, verify install, URL launch, one tray icon, idle update, busy-session deferral, explicit cancellation, restart, recovery and uninstall. Test Windows Installed Apps and macOS authorization cancellation. Test supported browsers' HTTPS/local-network behavior. Cross-compilation does not establish these results. Publisher credentials and actual notarization/signature results are external release requirements; CI simulations must never be described as real signatures.

Review current provider distribution conditions separately. Open-sourcing WebDeviceCable does not grant every integrating website unrestricted subscription-routing rights. No release should read provider credentials, disguise API billing or promise unsupported capabilities.
