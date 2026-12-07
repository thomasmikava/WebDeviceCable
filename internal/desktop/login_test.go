package desktop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoginItemAbstractionPersistence(t *testing.T) {
	// The only writes in this test are to its disposable directory.
	item := fileLoginItem{path: filepath.Join(t.TempDir(), "autostart", "fixture.desktop"), content: "fixture startup"}
	if s := LoginItemStatus(item, ""); !s.Supported || s.Enabled {
		t.Fatal(s)
	}
	if e := SetLoginItem(item, true); e != nil {
		t.Fatal(e)
	}
	if s := LoginItemStatus(fileLoginItem{item.path, item.content}, ""); !s.Enabled {
		t.Fatal(s)
	}
	if e := SetLoginItem(item, false); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(item.path); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	if e := SetLoginItem(item, false); e != nil {
		t.Fatal(e)
	}
}
func TestLoginPlatformsAndInstalledPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "share"))
	if item, why := installedLoginItem("darwin", "/fixture/app", home, "", "", ""); item != nil || why == "" {
		t.Fatal("macOS must explain missing helper")
	}
	if item, _ := installedLoginItem("linux", "/fixture/app", home, "", "", ""); item != nil {
		t.Fatal("source build offered login item")
	}
	exe := filepath.Join(home, "bin", "WebDeviceCable")
	entry := filepath.Join(home, "share", "applications", "webdevicecable.desktop")
	os.MkdirAll(filepath.Dir(entry), 0700)
	// Desktop entries escape backslashes, which Windows temp paths contain.
	os.WriteFile(entry, []byte("Exec=\""+strings.ReplaceAll(exe, `\`, `\\`)+"\" desktop %u\n"), 0600)
	item, why := installedLoginItem("linux", exe, home, "", "", filepath.Join(home, "config"))
	if item == nil || why != "" {
		t.Fatal(why)
	}
	if _, e := os.Stat(filepath.Join(home, "config", "autostart")); !os.IsNotExist(e) {
		t.Fatal("detection wrote a login item")
	}
	// Exercise Windows path generation with fixture paths on any host.
	local := filepath.Join(home, "local")
	roaming := filepath.Join(home, "roaming")
	dir := filepath.Join(local, "Programs", "WebDeviceCable")
	os.MkdirAll(dir, 0700)
	os.WriteFile(filepath.Join(dir, "WebDeviceCable Launcher.exe"), nil, 0600)
	item, why = installedLoginItem("windows", filepath.Join(dir, "WebDeviceCable.exe"), home, local, roaming, "")
	if item == nil || why != "" {
		t.Fatal(why)
	}
	item, why = installedLoginItem("windows", filepath.Join(dir, "WebDeviceCable Launcher.exe"), home, local, roaming, "")
	if item == nil || why != "" {
		t.Fatalf("Windows GUI launcher could not manage its startup entry: %q", why)
	}
	if _, e := os.Stat(roaming); !os.IsNotExist(e) {
		t.Fatal("Windows detection wrote a login item")
	}
}

func TestFileLoginDefaultRespectsManualAndExistingSettings(t *testing.T) {
	data := t.TempDir()
	item := fileLoginItem{path: filepath.Join(t.TempDir(), "autostart", "fixture"), content: "fixture startup"}
	if err := ApplyLoginDefault(item, data); err != nil {
		t.Fatal(err)
	}
	if status := LoginItemStatus(item, ""); !status.Enabled {
		t.Fatalf("initial startup entry is disabled: %+v", status)
	}
	if err := SetLoginItem(item, false); err != nil {
		t.Fatal(err)
	}
	if err := ApplyLoginDefault(item, data); err != nil {
		t.Fatal(err)
	}
	if status := LoginItemStatus(item, ""); status.Enabled {
		t.Fatalf("startup was re-enabled after opt-out: %+v", status)
	}

	const customizedEntry = "a user-modified startup entry"
	if err := os.WriteFile(item.path, []byte(customizedEntry), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyLoginDefault(item, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if contents, err := os.ReadFile(item.path); err != nil || string(contents) != customizedEntry {
		t.Fatalf("startup entry changed on upgrade: %q, %v", contents, err)
	}
}

func TestLoginItemRecognizesRunnerDataDirectory(t *testing.T) {
	root := t.TempDir()
	current := filepath.Join(root, "webdevicecable")
	legacy := filepath.Join(root, "ai-bridge")
	if !isDefaultDataDirectory(root, current) {
		t.Fatal("fresh installation should offer Start at login")
	}
	if err := os.Mkdir(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	if !isDefaultDataDirectory(root, legacy) {
		t.Fatal("existing installation using its original directory should offer Start at login")
	}
	if err := os.Mkdir(current, 0700); err != nil {
		t.Fatal(err)
	}
	if !isDefaultDataDirectory(root, current) || isDefaultDataDirectory(root, legacy) {
		t.Fatal("only the runner's selected default directory should offer Start at login")
	}
}

func TestMacLoginItemRequiresInstalledHelper(t *testing.T) {
	home := t.TempDir()
	applications := filepath.Join(home, "Applications")
	contents := filepath.Join(applications, "WebDeviceCable.app", "Contents")
	exe := filepath.Join(contents, "Resources", "WebDeviceCable")
	launcher := filepath.Join(contents, "MacOS", "wdc-launcher")
	helper := filepath.Join(contents, "Library", "LoginItems", "WebDeviceCableLogin.app", "Contents", "Info.plist")
	for _, path := range []string{exe, launcher, helper} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	item, why := installedLoginItem("darwin", exe, home, "", "", "")
	if mac, ok := item.(macLoginItem); !ok || why != "" || !strings.EqualFold(filepath.Base(mac.launcher), "wdc-launcher") {
		t.Fatalf("installed macOS bundle did not provide a login item: %v, %q", item, why)
	}
	if err := os.Remove(helper); err != nil {
		t.Fatal(err)
	}
	if item, why := installedLoginItem("darwin", exe, home, "", "", ""); item != nil || !strings.Contains(why, "missing") {
		t.Fatalf("bundle without helper offered startup: %v, %q", item, why)
	}
	if err := os.Rename(applications, filepath.Join(home, "Downloads")); err != nil {
		t.Fatal(err)
	}
	exe = filepath.Join(home, "Downloads", "WebDeviceCable.app", "Contents", "Resources", "WebDeviceCable")
	if item, why := installedLoginItem("darwin", exe, home, "", "", ""); item != nil || !strings.Contains(why, "in Applications") {
		t.Fatalf("downloaded app offered startup: %v, %q", item, why)
	}
}
