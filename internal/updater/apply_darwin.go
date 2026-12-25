//go:build darwin

package updater

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const darwinBundleName = "DragZone.app"

// bundleFromExe derives the enclosing .app bundle path from an executable path
// of the form <...>/DragZone.app/Contents/MacOS/<binary>.
func bundleFromExe(exe string) (string, error) {
	exeDir := filepath.Dir(exe)      // .../Contents/MacOS
	contents := filepath.Dir(exeDir) // .../Contents
	bundle := filepath.Dir(contents) // .../DragZone.app
	if filepath.Base(exeDir) != "MacOS" || filepath.Base(contents) != "Contents" ||
		!strings.HasSuffix(bundle, ".app") || bundle == ".app" {
		return "", fmt.Errorf("%w: DragZone isn't running from an application bundle", ErrCannotInstall)
	}
	return bundle, nil
}

func currentBundle() (exe, bundle string, err error) {
	exe, err = os.Executable()
	if err != nil {
		return "", "", err
	}
	if resolved, e := filepath.EvalSymlinks(exe); e == nil {
		exe = resolved
	}
	exe = filepath.Clean(exe)
	bundle, err = bundleFromExe(exe)
	if err != nil {
		return exe, "", err
	}
	return exe, bundle, nil
}

// InstallabilityCheck reports whether this running copy can be replaced in
// place (it must be a real .app bundle in a writable folder, not a
// Gatekeeper App Translocation copy).
func InstallabilityCheck() error {
	exe, bundle, err := currentBundle()
	if err != nil {
		return err
	}
	if strings.Contains(exe, "/AppTranslocation/") || strings.Contains(bundle, "/AppTranslocation/") {
		return fmt.Errorf("%w: DragZone is running from a temporary App Translocation folder. Move DragZone.app to Applications and reopen it once to enable one-click updates", ErrCannotInstall)
	}
	parent := filepath.Dir(bundle)
	f, err := os.CreateTemp(parent, ".dz-update-check-*")
	if err != nil {
		return fmt.Errorf("%w: %s isn't writable. Move DragZone.app to Applications or another folder you own to enable one-click updates", ErrCannotInstall, parent)
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	if _, err := exec.LookPath("sh"); err != nil {
		return fmt.Errorf("%w: no shell is available for the relaunch helper", ErrCannotInstall)
	}
	return nil
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildApplyScript returns the detached helper script that waits for the old
// process to exit, swaps the bundles (with rollback on failure), relaunches
// and cleans up.
//
// Relaunching normally uses LaunchServices (`open`). If DRAGZONE_* override
// variables are present in the environment (QA harness or power users), the
// new binary is executed directly so those overrides survive the restart.
func buildApplyScript(pid int, bundle, newBundle, staging, exeRel string) string {
	return fmt.Sprintf(`#!/bin/sh
# DragZone self-update helper (generated automatically).
PID=%s
BUNDLE=%s
NEW=%s
STAGING=%s
BACKUP="$BUNDLE.updating-backup"
EXE="$BUNDLE/%s"
relaunch() {
  HAS_ENV=0
  for v in DRAGZONE_CONFIG_DIR DRAGZONE_DOWNLOAD_DIR DRAGZONE_QA_CONTROL DRAGZONE_UPDATE_API DRAGZONE_UPDATE_REPO DRAGZONE_LISTEN DRAGZONE_PORT DRAGZONE_DISCOVERY_PORT; do
    eval "val=\${$v-}"
    if [ -n "$val" ]; then HAS_ENV=1; fi
  done
  if [ "$HAS_ENV" = "1" ] && [ -x "$EXE" ]; then
    nohup "$EXE" >/dev/null 2>&1 &
  else
    open "$BUNDLE"
  fi
}
i=0
while kill -0 "$PID" 2>/dev/null && [ "$i" -lt 300 ]; do sleep 0.1; i=$((i+1)); done
sleep 0.4
rm -rf "$BACKUP"
if mv "$BUNDLE" "$BACKUP"; then
  if mv "$NEW" "$BUNDLE"; then
    xattr -dr com.apple.quarantine "$BUNDLE" >/dev/null 2>&1 || true
    relaunch
    sleep 1
    rm -rf "$BACKUP" >/dev/null 2>&1
    rm -rf "$STAGING" >/dev/null 2>&1
    rm -f "$0" >/dev/null 2>&1
    exit 0
  fi
  mv "$BACKUP" "$BUNDLE"
fi
relaunch
rm -f "$0" >/dev/null 2>&1
exit 1
`, shQuote(strconv.Itoa(pid)), shQuote(bundle), shQuote(newBundle), shQuote(staging), exeRel)
}

// Apply installs the downloaded update zip: it extracts and verifies the new
// bundle, then starts a detached helper that swaps bundles after this process
// exits and relaunches DragZone. The caller should quit the app after Apply
// returns nil.
func Apply(info *UpdateInfo, zipPath, workDir string, progress func(phase string)) error {
	if info == nil || info.LatestVersion == "" {
		return ErrNoUpdate
	}
	if err := InstallabilityCheck(); err != nil {
		return err
	}
	exe, bundle, err := currentBundle()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return err
	}
	if progress != nil {
		progress("extracting")
	}
	staging := filepath.Join(workDir, fmt.Sprintf("v%s-%d", info.LatestVersion, os.Getpid()))
	_ = os.RemoveAll(staging)
	if err := extractZip(zipPath, staging, maxExtractTotal, maxExtractFiles); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	newBundle := filepath.Join(staging, darwinBundleName)
	newExe := filepath.Join(newBundle, "Contents", "MacOS", filepath.Base(exe))
	if st, serr := os.Stat(newExe); serr != nil || st.IsDir() {
		_ = os.RemoveAll(staging)
		return errors.New("the update package does not contain DragZone.app")
	}
	// Verify the new bundle's code signature before trusting it.
	if out, cerr := exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", newBundle).CombinedOutput(); cerr != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("the downloaded update failed signature verification (%s)", strings.TrimSpace(string(out)))
	}
	if progress != nil {
		progress("installing")
	}
	exeRel, rerr := filepath.Rel(bundle, exe)
	if rerr != nil || strings.HasPrefix(exeRel, "..") {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("%w: unexpected executable location", ErrCannotInstall)
	}
	scriptPath := filepath.Join(workDir, "apply-"+info.LatestVersion+".sh")
	script := buildApplyScript(os.Getpid(), bundle, newBundle, staging, exeRel)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	cmd := exec.Command("/bin/sh", scriptPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	devNull, _ := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if devNull != nil {
		cmd.Stdout = devNull
		cmd.Stderr = devNull
	}
	if err := cmd.Start(); err != nil {
		if devNull != nil {
			_ = devNull.Close()
		}
		_ = os.RemoveAll(staging)
		return fmt.Errorf("couldn't start the update helper: %w", err)
	}
	go func() {
		_ = cmd.Wait()
		if devNull != nil {
			_ = devNull.Close()
		}
	}()
	if progress != nil {
		progress("restarting")
	}
	return nil
}

// CleanupLeftovers removes a stale backup bundle left by an interrupted swap.
func CleanupLeftovers() {
	_, bundle, err := currentBundle()
	if err != nil {
		return
	}
	_ = os.RemoveAll(bundle + ".updating-backup")
}
