package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type macLoginItem struct{ launcher string }

func installedMacLoginItem(exe, home string) (LoginItem, string) {
	const installHint = "Install WebDeviceCable in Applications to enable Start at login."
	exe, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return nil, installHint
	}
	resources := filepath.Dir(exe)
	contents := filepath.Dir(resources)
	app := filepath.Dir(contents)
	if filepath.Base(exe) != "WebDeviceCable" || filepath.Base(resources) != "Resources" ||
		filepath.Base(contents) != "Contents" || filepath.Ext(app) != ".app" {
		return nil, installHint
	}
	systemApplications, _ := filepath.EvalSymlinks("/Applications")
	userApplications, _ := filepath.EvalSymlinks(filepath.Join(home, "Applications"))
	if dir := filepath.Dir(app); dir != systemApplications && dir != userApplications {
		return nil, installHint
	}
	launcher := filepath.Join(contents, "MacOS", "wdc-launcher")
	helper := filepath.Join(contents, "Library", "LoginItems", "WebDeviceCableLogin.app", "Contents", "Info.plist")
	for _, path := range []string{launcher, helper} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return nil, "The WebDeviceCable login helper is missing. Reinstall the desktop app to enable Start at login."
		}
	}
	return macLoginItem{launcher: launcher}, ""
}

func (l macLoginItem) Status() (LoginStatus, error) {
	out, err := l.command("status")
	if err != nil {
		return LoginStatus{}, err
	}
	var status LoginStatus
	if err := json.Unmarshal(out, &status); err != nil {
		return LoginStatus{}, errors.New("WebDeviceCable could not read the macOS login item status.")
	}
	return status, nil
}

func (l macLoginItem) Set(on bool) error {
	operation := "disable"
	if on {
		operation = "enable"
	}
	_, err := l.command(operation)
	return err
}

func (l macLoginItem) command(operation string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.launcher, "--wdc-login-item", operation)
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, errors.New("macOS did not respond to the login item request.")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if detail := strings.TrimSpace(string(exit.Stderr)); detail != "" {
			return nil, fmt.Errorf("Start at login: %s", detail)
		}
	}
	if err != nil {
		return nil, errors.New("WebDeviceCable could not run the macOS login item command.")
	}
	return out, nil
}
