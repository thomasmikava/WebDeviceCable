#!/usr/bin/env python3
"""Sign a GitHub Actions desktop candidate on a maintainer's Mac."""

import argparse
from contextlib import contextmanager
import fcntl
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import plistlib
import posixpath
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import uuid
from xml.etree import ElementTree
import zipfile


ROOT = Path(__file__).resolve().parent.parent
REPO = "thomasmikava/WebDeviceCable"
ARCHES = {"arm64": "arm64", "amd64": "x86_64"}
SPARKLE_NS = "{http://www.andymatuschak.org/xml-namespaces/sparkle}"
NAMES = json.loads((ROOT / "scripts/download-names.json").read_text())
DEFAULT_STATE = Path.home() / "Library/Application Support/WebDeviceCable/Releases"
MAX_ASSET_BYTES = 256 << 20


class ReleaseError(Exception):
    pass


def run(*args, timeout=120, capture=False, cwd=ROOT):
    result = subprocess.run(
        list(map(str, args)), cwd=cwd, check=True, timeout=timeout, text=True,
        stdout=subprocess.PIPE if capture else None,
    )
    return result.stdout.strip() if capture else None


def sync(path):
    with os.fdopen(os.open(path, os.O_RDONLY), "rb") as handle:
        os.fsync(handle.fileno())


def sync_directory(path):
    descriptor = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(descriptor)
    finally:
        os.close(descriptor)


def write_json(path, value):
    fd, name = tempfile.mkstemp(dir=path.parent, prefix=".json-")
    temporary = Path(name)
    try:
        with os.fdopen(fd, "w") as handle:
            json.dump(value, handle, indent=2)
            handle.write("\n")
            handle.flush()
            os.fsync(handle.fileno())
        temporary.replace(path)
        sync_directory(path.parent)
    finally:
        temporary.unlink(missing_ok=True)


@contextmanager
def commit_directory(destination):
    """Expose a checkpoint only after its files are complete."""
    with tempfile.TemporaryDirectory(dir=destination.parent, prefix=".stage-") as scratch:
        pending = Path(scratch) / "ready"
        pending.mkdir()
        yield pending
        pending.rename(destination)
        sync_directory(destination.parent)


def digest(path):
    metadata = path.lstat()
    if not stat.S_ISREG(metadata.st_mode) or not 0 < metadata.st_size <= MAX_ASSET_BYTES:
        raise ReleaseError(f"Unexpected size or file type: {path.name}")
    with path.open("rb") as handle:
        return hashlib.file_digest(handle, "sha256").hexdigest()


def asset_digests(directory, names):
    return {name: digest(directory / name) for name in sorted(names)}


def required_env(name):
    value = os.environ.get(name)
    if not value:
        raise ReleaseError(f"Set {name} on this Mac.")
    return value


def submission_id(value):
    if not isinstance(value, str) or str(uuid.UUID(value)) != value.lower():
        raise ReleaseError("Apple did not return a valid submission ID.")
    return value.lower()


def check_pkg(path, notarized):
    run("pkgutil", "--check-signature", path)
    if notarized:
        run("xcrun", "stapler", "validate", path)
        run("spctl", "--assess", "--type", "install", "--verbose=2", path)


def check_app(path, arch, notarized):
    for binary in ("MacOS/wdc-launcher", "Resources/WebDeviceCable"):
        architectures = run("lipo", "-archs", path / "Contents" / binary, capture=True)
        if architectures != ARCHES[arch]:
            raise ReleaseError(f"{binary} has the wrong architecture for {arch}.")
    run("codesign", "--verify", "--deep", "--strict", path)
    if notarized:
        run("xcrun", "stapler", "validate", path)
        run("spctl", "--assess", "--type", "execute", "--verbose=2", path)


def extract_candidate(archive, directory, stem):
    # Sparkle's versioned framework uses relative links confined to the bundle.
    framework = f"{stem}/WebDeviceCable.app/Contents/Frameworks/Sparkle.framework/"
    with zipfile.ZipFile(archive) as source:
        for member in source.infolist():
            path = PurePosixPath(member.filename)
            root = path.parts[:1] == (stem,) or path.parts[:2] == ("__MACOSX", stem) or path.parts == ("__MACOSX",)
            if not root or ".." in path.parts:
                raise ReleaseError(f"Unexpected path in {archive.name}.")
            if stat.S_ISLNK(member.external_attr >> 16):
                if member.file_size > 1024:
                    raise ReleaseError("Unexpected symbolic link size in the Mac candidate.")
                target = source.read(member).decode()
                resolved = posixpath.normpath(posixpath.join(str(path.parent), target))
                if not str(path).startswith(framework) or not resolved.startswith(framework):
                    raise ReleaseError(f"A symbolic link in {archive.name} escapes the Sparkle framework.")
    run("ditto", "-x", "-k", archive, directory)
    return directory / stem


class Release:
    def __init__(self, tag, directory):
        self.tag = tag
        self.version = tag[1:]
        self.directory = directory
        self.journal = directory / "release.json"
        self.candidate = directory / "candidate"
        self.final = directory / "final"
        self.state = json.loads(self.journal.read_text()) if self.journal.exists() else None
        self.names = {
            f"WebDeviceCable-{self.version}-{name}{extension}"
            for target, name in NAMES.items()
            for extension in (
                (".pkg", ".zip") if target.startswith("darwin/") else
                ("-Setup.exe",) if target.startswith("windows/") else (".tar.gz",)
            )
        }

    def gh(self, *args, timeout=180, capture=True):
        return run("gh", *args, "--repo", REPO, timeout=timeout, capture=capture)

    def api(self, path):
        return json.loads(run("gh", "api", "--hostname", "github.com", f"repos/{REPO}/{path}", capture=True))

    def remote(self):
        return json.loads(self.gh(
            "release", "view", self.tag, "--json", "id,tagName,isDraft,isPrerelease,url,assets",
        ))

    def pin(self, run_id):
        remote = self.remote()
        if remote["tagName"] != self.tag or remote["isPrerelease"]:
            raise ReleaseError("Expected a stable desktop release for this tag.")
        if self.state is None:
            if not run_id or not remote["isDraft"] or remote["assets"]:
                raise ReleaseError("Start with --run-id and the empty draft created by GitHub Actions.")
            actions = self.api(f"actions/runs/{run_id}")
            if (actions["conclusion"] != "success" or actions["event"] != "workflow_dispatch"
                    or actions["path"].split("@")[0] != ".github/workflows/release-draft.yml"):
                raise ReleaseError("The Actions run must be a successful Build desktop release draft run.")
            commit = self.api(f"commits/refs%2Ftags%2F{self.tag}")["sha"]
            self.check_checkout(commit)
            self.state = {"tag": self.tag, "commit": commit, "releaseId": remote["id"],
                          "runId": run_id, "submissions": {}}
            self.save()
        if remote["id"] != self.state["releaseId"] or self.state["tag"] != self.tag:
            raise ReleaseError("GitHub's release differs from the pinned draft.")
        if run_id and run_id != self.state["runId"]:
            raise ReleaseError("Use the original Actions run for this checkpoint.")
        self.check_checkout(self.state["commit"])
        if self.api(f"commits/refs%2Ftags%2F{self.tag}")["sha"] != self.state["commit"]:
            raise ReleaseError("The GitHub tag moved after the release was pinned.")
        return remote

    def check_checkout(self, commit):
        if (run("git", "rev-parse", "HEAD", capture=True) != commit
                or json.loads((ROOT / "package.json").read_text())["version"] != self.version
                or run("git", "status", "--porcelain", "--untracked-files=no", capture=True)):
            raise ReleaseError("Run from a clean checkout of the exact release tag.")

    def save(self):
        write_json(self.journal, self.state)

    def validate_candidate(self, directory):
        names = self.names | {"build-manifest.json", "SHA256SUMS"}
        if {path.name for path in directory.iterdir()} != names:
            raise ReleaseError("The candidate must contain all eight desktop downloads and their manifests.")
        assets = asset_digests(directory, names)
        expected = "".join(f"{assets[name]}  {name}\n" for name in sorted(self.names))
        checksums = (directory / "SHA256SUMS").read_text()
        if sorted(checksums.splitlines()) != sorted(expected.splitlines()):
            raise ReleaseError("The Actions candidate checksums differ from the downloaded files.")
        report = json.loads((directory / "build-manifest.json").read_text())
        mac_updates = report["distribution"] == "macos-updates"
        if (report["version"] != self.version or report["sourceCommit"] != self.state["commit"]
                or report["distribution"] not in {"community", "macos-updates"}
                or report["automaticUpdates"] is not mac_updates
                or (mac_updates and sorted(report.get("automaticUpdateTargets", [])) != ["darwin/amd64", "darwin/arm64"])
                or sorted(report["artifacts"]) != sorted(self.names)
                or sorted(report["targets"]) != sorted(NAMES)):
            raise ReleaseError("The candidate manifest differs from the tagged desktop release.")
        return assets

    def import_candidate(self):
        if not self.candidate.exists():
            if "candidate" in self.state:
                raise ReleaseError("Restore the pinned candidate from private storage.")
            with commit_directory(self.candidate) as pending:
                self.gh("run", "download", self.state["runId"], "--name", f"wdc-candidate-{self.tag}",
                        "--dir", pending, timeout=600, capture=False)
                self.validate_candidate(pending)
                run("node", ROOT / "scripts/release.mjs", "verify-community-build", "--dir", pending)
                for path in pending.iterdir():
                    sync(path)
                sync_directory(pending)
        assets = self.validate_candidate(self.candidate)
        if self.state.setdefault("candidate", assets) != assets:
            raise ReleaseError("The private copy of the Actions candidate changed.")
        report = json.loads((self.candidate / "build-manifest.json").read_text())
        self.state["macUpdates"] = report["distribution"] == "macos-updates"
        self.save()

    def check_sparkle_app(self, app, arch):
        if not self.state.get("macUpdates"):
            return
        info = plistlib.loads((app / "Contents/Info.plist").read_bytes())
        public_key = (ROOT / "keys/sparkle-update.pub").read_text().strip()
        feed = f"https://github.com/{REPO}/releases/latest/download/appcast-darwin-{arch}.xml"
        if (info.get("SUPublicEDKey") != public_key or info.get("SUFeedURL") != feed
                or info.get("CFBundleVersion") != self.version or info.get("CFBundleShortVersionString") != self.version
                or info.get("SURequireSignedFeed") is not True or info.get("SUVerifyUpdateBeforeExtraction") is not True
                or not (app / "Contents/Frameworks/Sparkle.framework/Sparkle").is_file()):
            raise ReleaseError(f"The {arch} app does not match the pinned Sparkle update configuration.")

    def check_sparkle_feeds(self, directory):
        if not self.state.get("macUpdates"):
            return
        for arch in ARCHES:
            asset = self.update_archive_name(arch)
            items = ElementTree.parse(directory / f"appcast-darwin-{arch}.xml").findall("./channel/item")
            if len(items) != 1:
                raise ReleaseError(f"The {arch} Sparkle feed must contain exactly one release.")
            item = items[0]
            enclosure = item.find("enclosure")
            url = f"https://github.com/{REPO}/releases/download/{self.tag}/{asset}"
            if (enclosure is None or enclosure.get("url") != url
                    or enclosure.get("length") != str((directory / asset).stat().st_size)
                    or not enclosure.get(SPARKLE_NS + "edSignature")
                    or item.findtext(SPARKLE_NS + "version") != self.version
                    or item.findtext(SPARKLE_NS + "shortVersionString") != self.version):
                raise ReleaseError(f"The {arch} Sparkle feed does not match its signed update archive.")

    def update_archive_name(self, arch):
        return f"WebDeviceCable-{self.version}-{NAMES[f'darwin/{arch}']}-Update.zip"

    def prepare(self, arch):
        signed = self.directory / f"signed-{arch}"
        stem = f"WebDeviceCable-{self.version}-darwin-{arch}"
        name = f"WebDeviceCable-{self.version}-{NAMES[f'darwin/{arch}']}"
        previous = self.state["submissions"].get(arch)
        if not signed.exists():
            if previous:
                raise ReleaseError(f"Restore the original signed {arch} package before resuming.")
            installer = required_env("WDC_INSTALLER_IDENTITY")
            required_env("WDC_SIGN_IDENTITY")
            with commit_directory(signed) as pending:
                stage = extract_candidate(self.candidate / (name + ".zip"), pending, stem)
                app = stage / "WebDeviceCable.app"
                self.check_sparkle_app(app, arch)
                run("sh", ROOT / "scripts/sign-macos.sh", app, timeout=300)
                check_app(app, arch, notarized=False)
                shutil.copy2(app / "Contents/Resources/WebDeviceCable", stage / "WebDeviceCable")
                payload = pending.parent / "payload/Applications"
                payload.mkdir(parents=True)
                shutil.copytree(app, payload / app.name, symlinks=True)
                # The unique upload name lets history recover a submission whose response was lost.
                package = pending / f"{name}-{uuid.uuid4().hex}.pkg"
                run("pkgbuild", "--root", payload.parent, "--identifier", f"org.webdevicecable.local.{arch}",
                    "--version", self.version, "--install-location", "/", "--sign", installer, package, timeout=300)
                check_pkg(package, notarized=False)
                package.chmod(0o400)
                sync(package)
                write_json(pending / "package.json", {"name": package.name, "sha256": digest(package)})
        metadata = json.loads((signed / "package.json").read_text())
        if not re.fullmatch(re.escape(name) + r"-[a-f0-9]{32}\.pkg", metadata["name"]):
            raise ReleaseError("Unexpected filename in the signing checkpoint.")
        package = signed / metadata["name"]
        if digest(package) != metadata["sha256"] or previous and (
            previous["name"] != package.name or previous["sha256"] != metadata["sha256"]
        ):
            raise ReleaseError(f"The original signed {arch} package changed.")
        return package, signed / stem, name

    def notary(self, operation, *args, timeout=90):
        profile = required_env("WDC_NOTARY_PROFILE")
        keychain = os.environ.get("WDC_NOTARY_KEYCHAIN")
        options = ["--keychain-profile", profile]
        if keychain:
            options += ["--keychain", keychain]
        if operation != "log":
            options += ["--output-format", "json"]
        return json.loads(run("xcrun", "notarytool", operation, *args, *options, timeout=timeout, capture=True))

    def submit(self, arch, package, retry_missing, recover_id=None):
        receipts = self.state["submissions"]
        if recover_id:
            receipt = receipts.get(arch)
            if not receipt or receipt.get("id", recover_id) != recover_id:
                raise ReleaseError(f"Recovery requires an unresolved submission for {arch}.")
            info = self.notary("info", recover_id)
            if info["name"] != package.name or submission_id(info["id"]) != recover_id:
                raise ReleaseError("The supplied Apple ID belongs to a different upload.")
            receipt["id"] = recover_id
            self.save()
            return recover_id
        if arch in receipts:
            receipt = receipts[arch]
            if receipt.get("id"):
                return submission_id(receipt["id"])
            history = self.notary("history")["history"]
            matches = [record["id"] for record in history if record["name"] == package.name]
            if len(matches) == 1:
                receipt["id"] = submission_id(matches[0])
                self.save()
                print(f"{arch}: recovered Apple submission {receipt['id']}", flush=True)
                return receipt["id"]
            if len(matches) > 1:
                raise ReleaseError(f"Apple lists multiple submissions for {package.name}. "
                                   f"Review history and use --recover-id {arch}=SUBMISSION_ID.")
            if not retry_missing:
                raise ReleaseError(f"Apple history has no entry yet for {package.name}. Rerun to check again. "
                                   "If Apple did not receive it, run advance --retry-missing to resend the saved bytes.")
        else:
            required_env("WDC_NOTARY_PROFILE")
            receipt = receipts[arch] = {"name": package.name, "sha256": digest(package)}
            self.save()
        response = self.notary("submit", package, "--no-wait", timeout=600)
        receipt["id"] = submission_id(response["id"])
        self.save()
        print(f"{arch}: Apple submission {receipt['id']}", flush=True)
        return receipt["id"]

    def verify_notary_log(self, arch, identifier, status):
        receipt = self.state["submissions"][arch]
        log_path = self.directory / f"notary-{arch}.json"
        evidence = self.notary("log", identifier)
        write_json(log_path, evidence)
        if evidence.get("sha256") != receipt["sha256"] or evidence.get("jobId", identifier) != identifier:
            raise ReleaseError(f"Apple's {arch} log does not match the saved signed package.")
        if status != "Accepted" or evidence.get("status") != "Accepted":
            raise ReleaseError(f"Apple rejected {arch} submission {identifier}. See {log_path}.")
        receipt["accepted"] = True
        self.save()

    def wait(self, seconds):
        deadline = time.monotonic() + seconds
        while True:
            pending = []
            for arch, receipt in self.state["submissions"].items():
                if receipt.get("accepted"):
                    continue
                identifier = receipt["id"]
                info = self.notary("info", identifier)
                if submission_id(info["id"]) != identifier:
                    raise ReleaseError("Apple responded with a different submission ID.")
                status = info["status"]
                print(f"{arch}: {status} ({identifier})", flush=True)
                if status in {"Accepted", "Invalid", "Rejected"}:
                    self.verify_notary_log(arch, identifier, status)
                elif status == "In Progress":
                    pending.append(arch)
                else:
                    raise ReleaseError(f"Unknown Apple notarization status: {status}")
            if not pending:
                return True
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                print("Apple is still processing the saved packages. Rerun advance with the same tag.")
                return False
            time.sleep(min(30, remaining))

    def finish(self, prepared):
        if self.final.exists():
            self.check_final()
            return
        with commit_directory(self.final) as output:
            for name in self.names:
                if "-macOS-" not in name:
                    shutil.copyfile(self.candidate / name, output / name)
            shutil.copyfile(self.candidate / "build-manifest.json", output / "build-manifest.json")
            for arch, (package, stage, name) in prepared.items():
                final_pkg = output / (name + ".pkg")
                shutil.copyfile(package, final_pkg)
                run("xcrun", "stapler", "staple", final_pkg)
                check_pkg(final_pkg, notarized=True)
                # Apple notarizes the signed app inside the installer as well.
                # Staple a copy for the standalone ZIP distribution.
                stage_copy = output.parent / stage.name
                shutil.copytree(stage, stage_copy, symlinks=True)
                app = stage_copy / "WebDeviceCable.app"
                run("xcrun", "stapler", "staple", app)
                check_app(app, arch, notarized=True)
                run("ditto", "-c", "-k", "--keepParent", stage_copy, output / (name + ".zip"))
                if self.state.get("macUpdates"):
                    run("ditto", "-c", "-k", "--keepParent", app, output / self.update_archive_name(arch))
            key = Path(required_env("WDC_COMMUNITY_RELEASE_KEY")).expanduser().resolve(strict=True)
            options = []
            if self.state.get("macUpdates"):
                from package import sparkle
                sparkle_key = Path(required_env("WDC_SPARKLE_KEY_FILE")).expanduser().resolve(strict=True)
                options = ["--sparkle-dir", sparkle(), "--sparkle-key-file", sparkle_key]
            run("node", ROOT / "scripts/release.mjs", "prepare-community", "--dir", output, "--private-key", key, *options)
            self.check_sparkle_feeds(output)
            run("node", ROOT / "scripts/release.mjs", "verify-community", "--dir", output)
            for file in output.iterdir():
                sync(file)
            sync_directory(output)
            # Save the verified file set before making the final checkpoint visible.
            self.state["final"] = asset_digests(output, self.public_names())
            self.save()

    def public_names(self):
        names = self.names | {"build-manifest.json", "INSTALL.md", "RELEASE_PUBLIC_KEY.pem", "SHA256SUMS", "SHA256SUMS.sig"}
        if self.state.get("macUpdates"):
            names |= {"updates.json", *(f"appcast-darwin-{arch}.xml" for arch in ARCHES)}
            names.update(self.update_archive_name(arch) for arch in ARCHES)
        return names

    def check_final(self):
        if not self.final.exists() or set(self.state["submissions"]) != set(ARCHES) or not all(
            receipt.get("accepted") for receipt in self.state["submissions"].values()
        ) or self.state.get("final") != asset_digests(self.final, self.public_names()):
            raise ReleaseError("The verified final file set is missing or changed. Complete advance before publishing.")
        run("node", ROOT / "scripts/release.mjs", "verify-community", "--dir", self.final)
        self.check_sparkle_feeds(self.final)
        for arch in ARCHES:
            self.prepare(arch)

    def advance(self, run_id, wait, retry_missing, recovery=None):
        if not self.pin(run_id)["isDraft"]:
            raise ReleaseError("The release is already public. Use verify to check its downloads.")
        self.import_candidate()
        prepared = {arch: self.prepare(arch) for arch in ARCHES}
        for arch, (package, _, _) in prepared.items():
            self.submit(arch, package, retry_missing, (recovery or {}).get(arch))
        if self.wait(wait):
            self.finish(prepared)
            print(f"{self.tag}: both architectures verified. Ready for the local publish command.")

    def check_remote_assets(self, remote, require_all):
        expected = self.state["final"]
        assets = {}
        download_tags = {self.tag}
        if remote["isDraft"]:
            # GitHub assigns a draft an untagged URL until it is published.
            draft_tag = remote["url"].removeprefix(f"https://github.com/{REPO}/releases/tag/")
            if re.fullmatch(r"untagged-[0-9a-f]{12,64}", draft_tag):
                download_tags.add(draft_tag)
        for asset in remote["assets"]:
            name = asset["name"]
            urls = {f"https://github.com/{REPO}/releases/download/{tag}/{name}" for tag in download_tags}
            if (name not in expected or name in assets or asset["state"] != "uploaded"
                    or asset["digest"] != f"sha256:{expected[name]}"
                    or asset["size"] != (self.final / name).stat().st_size
                    or asset["url"] not in urls):
                raise ReleaseError(f"Unexpected or mismatched GitHub asset: {name}. Review the draft before publishing.")
            assets[name] = asset
        if require_all and assets.keys() != expected.keys():
            raise ReleaseError("The GitHub release is missing verified assets.")
        return assets

    def clear_incomplete_uploads(self, remote):
        attempted = set(self.state.get("uploading", [])) & self.public_names()
        removed = False
        for asset in remote["assets"]:
            # GitHub can leave an empty starter asset after an interrupted upload.
            if asset["name"] not in attempted or asset["state"] != "starter" or asset["size"] != 0 or asset.get("digest"):
                continue
            prefix = f"https://api.github.com/repos/{REPO}/releases/assets/"
            asset_id = asset["apiUrl"].removeprefix(prefix)
            if not re.fullmatch(r"[0-9]+", asset_id):
                raise ReleaseError("GitHub returned an unexpected upload ID.")
            run("gh", "api", "--hostname", "github.com", "--method", "DELETE", f"repos/{REPO}/releases/assets/{asset_id}")
            removed = True
        return self.pin(None) if removed else remote

    def publish(self):
        if self.state is None:
            raise ReleaseError("Complete advance before publishing.")
        remote = self.pin(None)
        self.check_final()
        if remote["isDraft"]:
            for package in sorted(self.final.glob("*.pkg")):
                check_pkg(package, notarized=True)
            remote = self.clear_incomplete_uploads(remote)
            stored = self.check_remote_assets(remote, require_all=not remote["isDraft"])
            missing = sorted(self.public_names() - stored.keys())
            if missing:
                self.state["uploading"] = missing
                self.save()
                self.gh("release", "upload", self.tag, *(self.final / name for name in missing),
                        timeout=600, capture=False)
            remote = self.pin(None)
            self.check_remote_assets(remote, require_all=True)
            if remote["isDraft"]:
                self.gh("release", "edit", self.tag, "--verify-tag", "--draft=false", "--latest", capture=False)
        self.verify()

    def verify(self):
        if self.state is None:
            raise ReleaseError("Use the private checkpoint from advance and publish.")
        remote = self.pin(None)
        self.check_final()
        latest = self.api("releases/latest")
        if remote["isDraft"] or latest["tag_name"] != self.tag:
            raise ReleaseError("GitHub does not report this tag as the latest public release.")
        assets = self.check_remote_assets(remote, require_all=True)
        with tempfile.TemporaryDirectory(dir=self.directory) as scratch:
            downloaded = Path(scratch) / "asset"
            for name, asset in sorted(assets.items()):
                run("curl", "--disable", "--fail", "--location", "--silent", "--show-error",
                    "--proto", "=https", "--proto-redir", "=https", "--retry", "2", "--max-time", "180",
                    "--max-filesize", MAX_ASSET_BYTES, "--output", downloaded, "--", asset["url"], timeout=200)
                if digest(downloaded) != self.state["final"][name]:
                    raise ReleaseError(f"Public download checksum mismatch: {name}")
        print(f"Verified latest release and all public downloads for {self.tag}.")


def private_directory(base, tag):
    base = base.expanduser().resolve()
    temporary = tuple(Path(path).resolve() for path in ("/tmp", "/var/tmp", tempfile.gettempdir()))
    if base.is_relative_to(ROOT) or any(base.is_relative_to(path) for path in temporary):
        raise ReleaseError("Choose persistent private storage outside the checkout and temporary directories.")
    directory = base / tag
    for path in (base, directory):
        path.mkdir(mode=0o700, parents=True, exist_ok=True)
        metadata = path.lstat()
        if not stat.S_ISDIR(metadata.st_mode) or metadata.st_uid != os.getuid() or metadata.st_mode & 0o077:
            raise ReleaseError(f"Use an owner-only release directory (mode 0700): {path}")
    return directory


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--state-dir", type=Path, default=DEFAULT_STATE, help="Persistent local release storage")
    commands = parser.add_subparsers(dest="command", required=True)
    for name in ("advance", "publish", "verify"):
        command = commands.add_parser(name)
        command.add_argument("tag")
        if name == "advance":
            command.add_argument("--run-id", help="Successful draft workflow run ID, required on first use")
            command.add_argument("--wait", type=int, default=0, metavar="SECONDS", help="Time to poll Apple")
            command.add_argument("--retry-missing", action="store_true", help="Resend saved bytes if Apple has no record")
            command.add_argument("--recover-id", action="append", default=[], metavar="ARCH=UUID",
                                 help="Recover a specific Apple upload when history is ambiguous")
    args = parser.parse_args()
    if sys.platform != "darwin":
        parser.error("Run the signing workflow on macOS.")
    if not re.fullmatch(r"v\d+\.\d+\.\d+", args.tag, re.ASCII):
        parser.error("Expected a release tag in vMAJOR.MINOR.PATCH form.")
    if args.command == "advance" and (args.wait < 0 or args.run_id and not re.fullmatch(r"[0-9]+", args.run_id)):
        parser.error("Use a nonnegative wait and an Actions run ID made up of digits.")
    os.umask(0o077)
    try:
        directory = private_directory(args.state_dir, args.tag)
        descriptor = os.open(directory / ".lock", os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
        with os.fdopen(descriptor, "r+") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError as error:
                raise ReleaseError("Another process is using this release checkpoint.") from error
            release = Release(args.tag, directory)
            if args.command == "advance":
                recovery = {}
                for entry in args.recover_id:
                    arch, _, identifier = entry.partition("=")
                    if arch not in ARCHES or arch in recovery:
                        raise ReleaseError("Use --recover-id arm64=UUID or --recover-id amd64=UUID once per architecture.")
                    recovery[arch] = submission_id(identifier)
                release.advance(args.run_id, args.wait, args.retry_missing, recovery)
            elif args.command == "publish":
                release.publish()
            else:
                release.verify()
    except (OSError, ValueError, KeyError, ReleaseError, subprocess.SubprocessError) as error:
        # Command lines can contain local paths, certificate names and Keychain profile names.
        if isinstance(error, subprocess.SubprocessError):
            command = error.cmd[0]
            if isinstance(error, subprocess.TimeoutExpired):
                error = f"{command} timed out. Resume with the same tag and state directory."
            else:
                error = f"{command} failed with exit status {error.returncode}. See the tool output above."
        sys.exit(f"Release stopped: {error}")


if __name__ == "__main__":
    main()
