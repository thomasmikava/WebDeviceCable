package desktop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// LoginItem is injected by the runner; tests never alter this user's login items.
type LoginItem interface {
	Status() (LoginStatus, error)
	Set(bool) error
}
type LoginStatus struct {
	Supported        bool   `json:"supported"`
	Enabled          bool   `json:"enabled"`
	ApprovalRequired bool   `json:"approvalRequired,omitempty"`
	Reason           string `json:"reason,omitempty"`
}
type fileLoginItem struct{ path, content string }

func (l fileLoginItem) Status() (LoginStatus, error) {
	status := LoginStatus{Supported: true}
	b, e := os.ReadFile(l.path)
	if os.IsNotExist(e) {
		return status, nil
	}
	if e != nil {
		return status, e
	}
	status.Enabled = string(b) == l.content
	return status, nil
}
func (l fileLoginItem) Set(on bool) error {
	if !on {
		e := os.Remove(l.path)
		if os.IsNotExist(e) {
			return nil
		}
		return e
	}
	if e := os.MkdirAll(filepath.Dir(l.path), 0700); e != nil {
		return e
	}
	return os.WriteFile(l.path, []byte(l.content), 0600)
}

// ApplyLoginDefault initializes the Windows and Linux startup entries once.
// The runner holds its data directory lock, and the marker survives app updates
// and removal of the startup entry by WDC or the operating system.
func ApplyLoginDefault(item LoginItem, dataDir string) error {
	fileItem, ok := item.(fileLoginItem)
	if !ok {
		return nil
	}
	marker, err := os.OpenFile(filepath.Join(dataDir, "login-default-applied"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := marker.Close(); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(fileItem.path), 0700); err != nil {
		return err
	}
	startup, err := os.OpenFile(fileItem.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		// An existing desktop entry may carry a system or user preference.
		return nil
	}
	if err != nil {
		return err
	}
	_, writeErr := startup.WriteString(fileItem.content)
	if err := errors.Join(writeErr, startup.Close()); err != nil {
		return errors.Join(err, os.Remove(fileItem.path))
	}
	return nil
}

// DetectLoginItem only reads paths. It never registers or removes anything.
// Source builds and alternate data directories cannot change desktop startup.
func DetectLoginItem(dataDir string) (LoginItem, string) {
	exe, e := os.Executable()
	if e != nil {
		return nil, "The installed desktop app could not be located."
	}
	home, e := os.UserHomeDir()
	if e != nil {
		return nil, "The user profile could not be located."
	}
	config, e := os.UserConfigDir()
	if e != nil {
		return nil, "The user configuration directory could not be located."
	}
	if !isDefaultDataDirectory(config, dataDir) {
		return nil, "Start at login is available only in the installed desktop app with its default data directory."
	}
	return installedLoginItem(runtime.GOOS, exe, home, os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA"), os.Getenv("XDG_CONFIG_HOME"))
}

// DefaultDataDirectory preserves the existing runner identity after a rename.
func DefaultDataDirectory(root string) string {
	current := filepath.Join(root, "webdevicecable")
	if _, err := os.Lstat(current); !errors.Is(err, os.ErrNotExist) {
		return current
	}
	legacy := filepath.Join(root, "ai-bridge")
	if info, err := os.Lstat(legacy); err == nil && info.IsDir() {
		return legacy
	}
	return current
}

func isDefaultDataDirectory(root, dataDir string) bool {
	expected := DefaultDataDirectory(root)
	if filepath.Clean(dataDir) == filepath.Clean(expected) {
		return true
	}
	actualInfo, actualErr := os.Stat(dataDir)
	expectedInfo, expectedErr := os.Stat(expected)
	return actualErr == nil && expectedErr == nil && os.SameFile(actualInfo, expectedInfo)
}

func installedLoginItem(platform, exe, home, local, roaming, xdg string) (LoginItem, string) {
	switch platform {
	case "linux":
		// Require the installer-created desktop entry and exact executable path.
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			data = filepath.Join(home, ".local", "share")
		}
		entry, e := os.ReadFile(filepath.Join(data, "applications", "webdevicecable.desktop"))
		quoted := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "%", "%%", "`", "\\`", "$", "\\$").Replace(exe)
		if e != nil || !strings.Contains(string(entry), `Exec="`+quoted+`" desktop %u`) {
			return nil, "Install the desktop app to enable start at login."
		}
		if xdg == "" {
			xdg = filepath.Join(home, ".config")
		}
		return fileLoginItem{filepath.Join(xdg, "autostart", "webdevicecable.desktop"), fmt.Sprintf("[Desktop Entry]\nType=Application\nName=WebDeviceCable\nExec=\"%s\" desktop --no-open\nTerminal=false\n", quoted)}, ""
	case "windows":
		if local == "" || roaming == "" {
			return nil, "The Windows user profile is unavailable."
		}
		dir := filepath.Join(local, "Programs", "WebDeviceCable")
		launcher := filepath.Join(dir, "WebDeviceCable Launcher.exe")
		binary := filepath.Join(dir, "WebDeviceCable.exe")
		exe = filepath.Clean(exe)
		if !strings.EqualFold(exe, binary) && !strings.EqualFold(exe, launcher) {
			return nil, "Install the desktop app to enable start at login."
		}
		if _, e := os.Stat(launcher); e != nil {
			return nil, "The desktop launcher is unavailable."
		}
		// Startup runs through the installed GUI launcher, with no console or panel.
		if strings.ContainsAny(launcher, "\r\n\"%") {
			return nil, "This installation path cannot be used for startup."
		}
		return fileLoginItem{filepath.Join(roaming, "Microsoft", "Windows", "Start Menu", "Programs", "Startup", "WebDeviceCable.vbs"), "CreateObject(\"WScript.Shell\").Run \"\"\"" + launcher + "\"\" desktop --no-open\", 0, False\r\n"}, ""
	case "darwin":
		return installedMacLoginItem(exe, home)
	}
	return nil, "Start at login is unavailable on this platform."
}
func LoginItemStatus(item LoginItem, reason string) LoginStatus {
	if item == nil {
		return LoginStatus{Reason: reason}
	}
	s, e := item.Status()
	if e != nil {
		return LoginStatus{Reason: e.Error()}
	}
	return s
}
func SetLoginItem(item LoginItem, on bool) error {
	if item == nil {
		return errors.New("start at login is unavailable")
	}
	return item.Set(on)
}
