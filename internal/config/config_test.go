package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadCreatesDefaults(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cfg")
	st, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg := st.Config()
	if cfg.DeviceName == "" || len([]rune(cfg.DeviceName)) > 48 {
		t.Fatalf("bad default device name %q", cfg.DeviceName)
	}
	if cfg.Port != DefaultPort {
		t.Fatalf("default port = %d", cfg.Port)
	}
	if cfg.AutoAcceptTrusted {
		t.Fatal("auto accept must default to off")
	}
	if cfg.Appearance != AppearanceSystem {
		t.Fatalf("default appearance = %q", cfg.Appearance)
	}
	if !strings.HasSuffix(cfg.DownloadDir, "DragZone") {
		t.Fatalf("default download dir = %q", cfg.DownloadDir)
	}
	if _, err := os.Stat(filepath.Join(dir, configFile)); err != nil {
		t.Fatalf("config file not written: %v", err)
	}
	info, _ := os.Stat(filepath.Join(dir, configFile))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config permissions = %o", info.Mode().Perm())
	}
}

func TestUpdatePersistsAndValidates(t *testing.T) {
	dir := t.TempDir()
	st, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	dl := filepath.Join(t.TempDir(), "Downloads Folder")
	got, err := st.Update(func(c *Config) error {
		c.DeviceName = "  Studio Mac  "
		c.DownloadDir = dl
		c.AutoAcceptTrusted = true
		c.Appearance = AppearanceDark
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got.DeviceName != "Studio Mac" || got.DownloadDir != dl || !got.AutoAcceptTrusted || got.Appearance != AppearanceDark {
		t.Fatalf("unexpected updated config: %+v", got)
	}
	// Reload from disk.
	st2, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg2 := st2.Config()
	if cfg2.DeviceName != "Studio Mac" || cfg2.DownloadDir != dl || !cfg2.AutoAcceptTrusted || cfg2.Appearance != AppearanceDark {
		t.Fatalf("reloaded config mismatch: %+v", cfg2)
	}
	// Invalid updates must not be persisted.
	if _, err := st.Update(func(c *Config) error { c.DeviceName = "   "; return nil }); err == nil {
		t.Fatal("accepted empty device name")
	}
	if _, err := st.Update(func(c *Config) error { c.DeviceName = strings.Repeat("x", 49); return nil }); err == nil {
		t.Fatal("accepted overlong device name")
	}
	if _, err := st.Update(func(c *Config) error { c.DeviceName = "bad\nname"; return nil }); err == nil {
		t.Fatal("accepted control character in device name")
	}
	if _, err := st.Update(func(c *Config) error { c.Port = 70000; return nil }); err == nil {
		t.Fatal("accepted invalid port")
	}
	if st.Config().DeviceName != "Studio Mac" {
		t.Fatalf("failed update mutated config: %q", st.Config().DeviceName)
	}
}

func TestCorruptConfigRecovers(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, configFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Load(dir)
	if err != nil {
		t.Fatalf("Load with corrupt config: %v", err)
	}
	if st.Config().DeviceName == "" {
		t.Fatal("defaults not applied after corrupt config")
	}
	if _, err := os.Stat(filepath.Join(dir, configFile+".corrupt")); err != nil {
		t.Fatalf("corrupt file not preserved: %v", err)
	}
}

func TestTrustStore(t *testing.T) {
	dir := t.TempDir()
	st, _ := Load(dir)
	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(i)
	}
	id := strings.Repeat("ab", 16)
	if _, ok := st.IsTrusted(id); ok {
		t.Fatal("fresh store has trusted peer")
	}
	if _, err := st.Trust(id, "Work PC", pub[:10]); err == nil {
		t.Fatal("accepted short public key")
	}
	p, err := st.Trust(id, "Work PC", pub)
	if err != nil {
		t.Fatalf("Trust: %v", err)
	}
	if p.Name != "Work PC" || p.DeviceID != id || p.PairedAt.IsZero() {
		t.Fatalf("bad trust record: %+v", p)
	}
	// Persisted across reload with 0600 permissions.
	st2, _ := Load(dir)
	got, ok := st2.IsTrusted(id)
	if !ok || got.Name != "Work PC" || got.PublicKey != p.PublicKey {
		t.Fatalf("trust not persisted: %+v %v", got, ok)
	}
	info, _ := os.Stat(filepath.Join(dir, peersFile))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("peers file permissions = %o", info.Mode().Perm())
	}
	if err := st2.Untrust(id); err != nil {
		t.Fatal(err)
	}
	st3, _ := Load(dir)
	if _, ok := st3.IsTrusted(id); ok {
		t.Fatal("untrust did not persist")
	}
}

func TestCorruptPeersFileIgnored(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, peersFile), []byte("{broken"), 0o600)
	st, err := Load(dir)
	if err != nil {
		t.Fatalf("Load with corrupt peers: %v", err)
	}
	if len(st.Trusted()) != 0 {
		t.Fatal("corrupt peers file produced trusted entries")
	}
}

func TestEnvOverrides(t *testing.T) {
	t.Setenv("DRAGZONE_DOWNLOAD_DIR", filepath.Join(t.TempDir(), "env-dl"))
	t.Setenv("DRAGZONE_PORT", "49111")
	st, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.Config()
	if cfg.Port != 49111 {
		t.Fatalf("env port not applied: %d", cfg.Port)
	}
	if !strings.HasSuffix(cfg.DownloadDir, "env-dl") {
		t.Fatalf("env download dir not applied: %q", cfg.DownloadDir)
	}
}

func TestEnsureDownloadDir(t *testing.T) {
	dl := filepath.Join(t.TempDir(), "Nested", "DragZone")
	partial, err := EnsureDownloadDir(dl)
	if err != nil {
		t.Fatal(err)
	}
	if partial != filepath.Join(dl, ".dragzone-partial") {
		t.Fatalf("partial dir = %q", partial)
	}
	info, err := os.Stat(partial)
	if err != nil || !info.IsDir() {
		t.Fatalf("partial dir missing: %v", err)
	}
}

func TestCheckForUpdatesSetting(t *testing.T) {
	dir := t.TempDir()
	st, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Config().AutoCheckUpdates() {
		t.Fatal("automatic update checks should default to on")
	}
	if _, err := st.Update(func(c *Config) error { c.CheckForUpdates = BoolPtr(false); return nil }); err != nil {
		t.Fatal(err)
	}
	if st.Config().AutoCheckUpdates() {
		t.Fatal("AutoCheckUpdates should be false after disabling")
	}
	st2, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Config().AutoCheckUpdates() {
		t.Fatal("disabled update check did not persist")
	}
	if _, err := st2.Update(func(c *Config) error { c.CheckForUpdates = BoolPtr(true); return nil }); err != nil {
		t.Fatal(err)
	}
	st3, _ := Load(dir)
	if !st3.Config().AutoCheckUpdates() {
		t.Fatal("re-enabled update check did not persist")
	}
}
