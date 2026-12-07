import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch
from urllib.parse import urlparse
import uuid
import zipfile


spec = importlib.util.spec_from_file_location("release_macos", Path(__file__).with_name("release-macos.py"))
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


class Fixture:
    def __init__(self, directory):
        self.directory = directory
        self.tag = "v8.7.6"
        self.commit = "a" * 40
        self.assets = {}
        self.starter = None
        self.submissions = {}
        self.draft = True
        self.draft_tag = "untagged-0500416f51425f02e0b9"
        self.latest = "v8.7.5"
        self.lost_response = False
        self.partial_upload = False
        self.reject_gatekeeper = False
        self.corrupt_download = False
        self.uploaded = []
        self.signed = {}

    def release(self):
        fixture = self

        class Release(module.Release):
            def gh(self, *args, **kwargs):
                return fixture.gh(self, *args)

            def api(self, path):
                return fixture.api(path)

            def check_checkout(self, commit):
                if commit != fixture.commit:
                    raise AssertionError("Wrong pinned commit")

            def notary(self, operation, *args, **kwargs):
                return fixture.notary(operation, *args)

        return Release(self.tag, self.directory)

    def gh(self, release, kind, action, selector, *args):
        if (kind, action) == ("run", "download"):
            directory = args[args.index("--dir") + 1]
            self.build(directory, release.names)
        elif action == "view":
            return json.dumps({
                "id": "pinned-draft", "tagName": self.tag, "isDraft": self.draft,
                "url": f"https://github.com/{module.REPO}/releases/tag/{self.draft_tag if self.draft else self.tag}",
                "isPrerelease": False, "assets": [self.metadata(name) for name in self.assets]
                + ([self.starter] if self.starter else []),
            })
        elif action == "upload":
            assert self.draft
            for path in args:
                assert path.name not in self.assets
                self.uploaded.append(path.name)
                self.assets[path.name] = path.read_bytes()
                if self.partial_upload:
                    self.partial_upload = False
                    self.starter = {
                        "name": args[1].name, "state": "starter", "size": 0, "digest": "",
                        "apiUrl": f"https://api.github.com/repos/{module.REPO}/releases/assets/123",
                    }
                    raise subprocess.TimeoutExpired("gh", 600)
        elif action == "edit":
            assert self.draft and "--latest" in args and "--draft=false" in args
            assert self.assets.keys() == release.public_names()
            self.latest, self.draft = self.tag, False
        else:
            raise AssertionError((kind, action))

    def api(self, path):
        if path.startswith("actions/runs/"):
            return {"conclusion": "success", "event": "workflow_dispatch", "path": ".github/workflows/release-draft.yml"}
        if path == "releases/latest":
            return {"tag_name": self.latest}
        return {"sha": self.commit}

    def build(self, directory, names):
        arches = {"macOS-Apple-Silicon": "arm64", "macOS-Intel": "amd64"}
        for name in names:
            path = directory / name
            if name.endswith(".zip"):
                arch = next(arch for label, arch in arches.items() if label in name)
                stem = f"WebDeviceCable-{self.tag[1:]}-darwin-{arch}"
                with zipfile.ZipFile(path, "w") as archive:
                    archive.writestr(f"{stem}/WebDeviceCable.app/Contents/Resources/WebDeviceCable", arch)
            else:
                path.write_bytes(name.encode())
        sums = module.asset_digests(directory, names)
        (directory / "SHA256SUMS").write_text("".join(f"{sha}  {name}\n" for name, sha in sums.items()))
        module.write_json(directory / "build-manifest.json", {
            "version": self.tag[1:], "sourceCommit": self.commit, "distribution": "community",
            "automaticUpdates": False, "targets": list(module.NAMES), "artifacts": sorted(names),
        })

    def metadata(self, name):
        return {
            "name": name, "state": "uploaded", "size": len(self.assets[name]),
            "digest": "sha256:" + module.hashlib.sha256(self.assets[name]).hexdigest(),
            "url": f"https://github.com/{module.REPO}/releases/download/{self.draft_tag if self.draft else self.tag}/{name}",
        }

    def notary(self, operation, *args):
        if operation == "submit":
            package = args[0]
            assert len(list(self.directory.glob("signed-*/*.pkg"))) == 2, "Both packages must be saved before submission"
            journal = json.loads((self.directory / "release.json").read_text())
            receipt = next(receipt for receipt in journal["submissions"].values() if receipt["name"] == package.name)
            sha = module.digest(package)
            assert sha == receipt["sha256"]
            identifier = str(uuid.uuid4())
            self.submissions[identifier] = {
                "name": package.name, "id": identifier, "sha256": sha, "status": "In Progress", "jobId": identifier,
            }
            if self.lost_response:
                self.lost_response = False
                raise subprocess.TimeoutExpired("xcrun", 600)
            return {"id": identifier}
        if operation == "history":
            return {"history": list(self.submissions.values())}
        return self.submissions[args[0]]

    def run(self, *args, **kwargs):
        if args[:3] == ("ditto", "-x", "-k"):
            with zipfile.ZipFile(args[3]) as archive:
                archive.extractall(args[4])
        elif args[0] == "lipo":
            return "arm64" if "-darwin-arm64" in str(args[-1]) else "x86_64"
        elif args[0] == "pkgbuild":
            args[-1].write_bytes(b"fixture component")
        elif args[0] == "productbuild":
            distribution = args[args.index("--distribution") + 1]
            assert 'file="macos-installer.png"' in distribution.read_text()
            assert (args[args.index("--resources") + 1] / "macos-installer.png").is_file()
            assert "--sign" in args
            package = args[-1]
            package.write_bytes(b"fixture signing " + package.name.encode())
            self.signed[package.name] = package.read_bytes()
        elif args[:3] == ("xcrun", "stapler", "staple") and args[-1].suffix == ".pkg":
            with args[-1].open("ab") as package:
                package.write(b" fixture ticket")
        elif args[0] == "spctl" and self.reject_gatekeeper and "install" in args and "Intel" in args[-1].name:
            raise subprocess.CalledProcessError(1, args[0])
        elif args[:3] == ("ditto", "-c", "-k"):
            stage, output = args[-2:]
            with zipfile.ZipFile(output, "w") as archive:
                for path in stage.rglob("*"):
                    if path.is_file():
                        archive.write(path, Path(stage.name) / path.relative_to(stage))
        elif args[0] == "node" and args[2] == "prepare-community":
            directory = args[4]
            for name in ("INSTALL.md", "RELEASE_PUBLIC_KEY.pem", "SHA256SUMS", "SHA256SUMS.sig"):
                (directory / name).write_bytes(name.encode())
        elif args[0] == "curl":
            name = Path(urlparse(args[-1]).path).name
            downloaded = args[args.index("--output") + 1]
            downloaded.write_bytes(self.assets[name] if not self.corrupt_download else b"changed")
        elif args[:2] == ("gh", "api") and "DELETE" in args:
            assert args[-1].endswith("/123") and self.draft and self.starter
            self.starter = None

    def accept(self):
        for receipt in self.submissions.values():
            receipt["status"] = "Accepted"


class ReleaseTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.fixture = Fixture(Path(self.temporary.name))
        self.enterContext(patch.object(module, "run", self.fixture.run))
        key = self.fixture.directory / "key"
        key.write_bytes(b"fixture key")
        self.enterContext(patch.dict(os.environ, {
            "WDC_SIGN_IDENTITY": "Application fixture", "WDC_INSTALLER_IDENTITY": "Installer fixture",
            "WDC_NOTARY_PROFILE": "Keychain fixture", "WDC_COMMUNITY_RELEASE_KEY": str(key),
        }))

    def test_resume_after_lost_submission_and_partial_upload(self):
        self.fixture.lost_response = True
        with self.assertRaises(subprocess.TimeoutExpired):
            self.fixture.release().advance("101", 0, False)
        first = self.fixture.release().state["submissions"]["arm64"]
        self.assertNotIn("id", first)
        self.fixture.release().advance(None, 0, False)
        self.assertEqual(len(self.fixture.submissions), 2)
        with self.assertRaisesRegex(module.ReleaseError, "Complete advance"):
            self.fixture.release().publish()
        self.assertEqual(self.fixture.assets, {})
        self.fixture.accept()
        ready = self.fixture.release()
        ready.advance(None, 0, False)
        for original in ready.directory.glob("signed-*/*.pkg"):
            self.assertEqual(original.read_bytes(), self.fixture.signed[original.name])
        for final in ready.final.glob("*.pkg"):
            self.assertTrue(final.read_bytes().endswith(b" fixture ticket"))
        self.fixture.partial_upload = True
        with self.assertRaises(subprocess.TimeoutExpired):
            self.fixture.release().publish()
        self.assertTrue(self.fixture.draft)
        self.fixture.release().publish()
        self.assertFalse(self.fixture.draft)
        self.assertEqual(self.fixture.latest, self.fixture.tag)
        self.assertCountEqual(self.fixture.uploaded, ready.public_names())
        self.fixture.corrupt_download = True
        with self.assertRaisesRegex(module.ReleaseError, "Public download checksum mismatch"):
            self.fixture.release().verify()

    def test_apple_log_mismatch_blocks_publication(self):
        self.fixture.release().advance("101", 0, False)
        self.fixture.accept()
        for result in self.fixture.submissions.values():
            result["sha256"] = "bad hash"
        with self.assertRaisesRegex(module.ReleaseError, "does not match the saved signed package"):
            self.fixture.release().advance(None, 0, False)
        self.assertFalse(self.fixture.release().final.exists())
        self.assertTrue(self.fixture.draft)

    def test_gatekeeper_rejection_blocks_final_checksums_and_upload(self):
        self.fixture.release().advance("101", 0, False)
        self.fixture.accept()
        self.fixture.reject_gatekeeper = True
        with self.assertRaises(subprocess.CalledProcessError):
            self.fixture.release().advance(None, 0, False)
        self.assertFalse(self.fixture.release().final.exists())
        with self.assertRaisesRegex(module.ReleaseError, "Complete advance"):
            self.fixture.release().publish()
        self.assertEqual(self.fixture.assets, {})

    def test_changed_signed_bytes_cannot_be_submitted_again(self):
        self.fixture.release().advance("101", 0, False)
        package = next(self.fixture.directory.glob("signed-arm64/*.pkg"))
        package.chmod(0o600)
        package.write_bytes(b"changed")
        with self.assertRaisesRegex(module.ReleaseError, "original signed arm64 package changed"):
            self.fixture.release().advance(None, 0, False)
        self.assertEqual(len(self.fixture.submissions), 2)

    def test_no_history_needs_explicit_retry(self):
        self.fixture.lost_response = True
        with self.assertRaises(subprocess.TimeoutExpired):
            self.fixture.release().advance("101", 0, False)
        original = self.fixture.release().state["submissions"]["arm64"]
        self.fixture.submissions.clear()
        with self.assertRaisesRegex(module.ReleaseError, "Apple history has no entry"):
            self.fixture.release().advance(None, 0, False)
        self.assertEqual(self.fixture.submissions, {})
        self.fixture.release().advance(None, 0, True)
        recovered = self.fixture.release().state["submissions"]["arm64"]
        self.assertEqual(recovered["name"], original["name"])
        self.assertEqual(recovered["sha256"], original["sha256"])

    def test_conflicting_draft_asset_is_preserved_and_blocks_publish(self):
        self.fixture.release().advance("101", 0, False)
        self.fixture.accept()
        self.fixture.release().advance(None, 0, False)
        self.fixture.assets["SHA256SUMS"] = b"unexpected"
        with self.assertRaisesRegex(module.ReleaseError, "mismatched GitHub asset"):
            self.fixture.release().publish()
        self.assertEqual(self.fixture.assets["SHA256SUMS"], b"unexpected")
        self.assertTrue(self.fixture.draft)

    def test_preexisting_public_release_is_never_modified(self):
        self.fixture.draft = False
        with self.assertRaisesRegex(module.ReleaseError, "empty draft"):
            self.fixture.release().advance("101", 0, False)
        self.assertFalse((self.fixture.directory / "release.json").exists())
