//go:build darwin

package updater

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBundleFromExe(t *testing.T) {
	bundle, err := bundleFromExe("/Applications/DragZone.app/Contents/MacOS/DragZone")
	if err != nil || bundle != "/Applications/DragZone.app" {
		t.Fatalf("bundleFromExe = %q, %v", bundle, err)
	}
	for _, bad := range []string{
		"/usr/local/bin/dragzone-cli",
		"/Applications/DragZone.app/Contents/DragZone",
		"/tmp/DragZone.app",
	} {
		if _, err := bundleFromExe(bad); !errors.Is(err, ErrCannotInstall) {
			t.Errorf("bundleFromExe(%q) error = %v, want ErrCannotInstall", bad, err)
		}
	}
}

func TestShQuote(t *testing.T) {
	if got := shQuote("plain"); got != "'plain'" {
		t.Fatalf("shQuote plain = %q", got)
	}
	if got := shQuote("it's a $test"); got != `'it'\''s a $test'` {
		t.Fatalf("shQuote quote = %q", got)
	}
	// The quoted value must survive a real shell round-trip unchanged.
	s := "Mina's DragZone $HOME `x` \"y\""
	out, err := exec.Command("/bin/sh", "-c", "printf %s "+shQuote(s)).Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != s {
		t.Fatalf("round-trip = %q, want %q", out, s)
	}
}

func TestBuildApplyScriptSyntax(t *testing.T) {
	script := buildApplyScript(12345, "/Applications/My Apps/DragZone.app", "/tmp/stage/DragZone.app", "/tmp/stage", "Contents/MacOS/DragZone")
	path := filepath.Join(t.TempDir(), "apply.sh")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/sh", "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("script has a syntax error: %v\n%s", err, out)
	}
	for _, want := range []string{"PID='12345'", "BUNDLE='/Applications/My Apps/DragZone.app'", "NEW='/tmp/stage/DragZone.app'", "xattr -dr com.apple.quarantine", "EXE=\"$BUNDLE/Contents/MacOS/DragZone\"", "nohup \"$EXE\"", "open \"$BUNDLE\""} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q", want)
		}
	}
}

func TestInstallabilityCheckOutsideBundle(t *testing.T) {
	// The test binary is not inside a .app bundle, so in-place installation
	// must be refused with a clear error rather than attempting a swap.
	if err := InstallabilityCheck(); !errors.Is(err, ErrCannotInstall) {
		t.Fatalf("InstallabilityCheck in test binary = %v, want ErrCannotInstall", err)
	}
	info := &UpdateInfo{LatestVersion: "9.9.9"}
	if err := Apply(info, "/nonexistent.zip", t.TempDir(), nil); !errors.Is(err, ErrCannotInstall) {
		t.Fatalf("Apply outside bundle = %v, want ErrCannotInstall", err)
	}
}
