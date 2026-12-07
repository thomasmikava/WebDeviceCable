"""Build the same branded macOS installer in CI and for local signing."""

from pathlib import Path
import shutil
import tempfile


BACKGROUND = Path(__file__).resolve().parent.parent / "assets/brand/desktop/macos-installer.png"


def build_macos_installer(run, payload, output, arch, version, signing_identity=None):
    identifier = f"org.webdevicecable.local.{arch}"
    with tempfile.TemporaryDirectory(prefix="wdc-installer-", dir=output.parent) as folder:
        work = Path(folder)
        component = work / "WebDeviceCable-component.pkg"
        resources = work / "Resources"
        resources.mkdir()
        shutil.copyfile(BACKGROUND, resources / BACKGROUND.name)
        distribution = work / "Distribution.xml"
        distribution.write_text(f"""<?xml version="1.0" encoding="utf-8"?>
<installer-gui-script minSpecVersion="2">
  <title>WebDeviceCable</title>
  <background file="{BACKGROUND.name}" mime-type="image/png" alignment="bottomleft" scaling="none"/>
  <background-darkAqua file="{BACKGROUND.name}" mime-type="image/png" alignment="bottomleft" scaling="none"/>
  <options customize="never" require-scripts="false"/>
  <domains enable_anywhere="false" enable_currentUserHome="false" enable_localSystem="true"/>
  <choices-outline>
    <line choice="webdevicecable"/>
  </choices-outline>
  <choice id="webdevicecable" visible="false">
    <pkg-ref id="{identifier}"/>
  </choice>
  <pkg-ref id="{identifier}">{component.name}</pkg-ref>
</installer-gui-script>
""", encoding="utf-8")
        run("pkgbuild", "--root", payload, "--identifier", identifier,
            "--version", version, "--install-location", "/", component)
        command = ["productbuild", "--distribution", distribution, "--resources", resources,
                   "--package-path", work]
        if signing_identity:
            command += ["--sign", signing_identity]
        run(*command, output)
