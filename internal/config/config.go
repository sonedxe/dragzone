// Package config persists DragZone settings and the list of explicitly
// trusted (paired) peer devices. No transfer content or history is persisted.
package config

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"dragzone/internal/fsutil"
)

const (
	// DefaultPort is the default TCP listening port for transfers.
	DefaultPort = 47833
	// DefaultDiscoveryPort is the default UDP port for broadcast discovery
	// probes and announcements.
	DefaultDiscoveryPort = 47834
	// AppDirName is the per-user application directory name.
	AppDirName = "DragZone"

	configFile = "config.json"
	peersFile  = "peers.json"
)

// Appearance values.
const (
	AppearanceSystem = "system"
	AppearanceDark   = "dark"
	AppearanceLight  = "light"
)

// Config holds user-facing settings.
type Config struct {
	DeviceName        string `json:"device_name"`
	DownloadDir       string `json:"download_dir"`
	Port              int    `json:"port"`
	AutoAcceptTrusted bool   `json:"auto_accept_trusted"`
	Appearance        string `json:"appearance"`
	// CheckForUpdates controls the automatic update check at startup. Nil
	// means "not configured yet" and behaves like true.
	CheckForUpdates *bool `json:"check_for_updates,omitempty"`
}

// AutoCheckUpdates reports whether the app should check GitHub Releases for a
// newer version at startup (default true).
func (c Config) AutoCheckUpdates() bool {
	return c.CheckForUpdates == nil || *c.CheckForUpdates
}

// BoolPtr returns a pointer to b (helper for optional boolean settings).
func BoolPtr(b bool) *bool { return &b }

// TrustedPeer is a device whose key was verified through pairing.
type TrustedPeer struct {
	DeviceID  string    `json:"device_id"`
	Name      string    `json:"name"`
	PublicKey string    `json:"public_key"` // base64 raw Ed25519 public key
	PairedAt  time.Time `json:"paired_at"`
}

// Store is a concurrency-safe settings and trust store.
type Store struct {
	mu    sync.RWMutex
	dir   string
	cfg   Config
	peers map[string]TrustedPeer
}

type peersFileFormat struct {
	Version int                    `json:"version"`
	Peers   map[string]TrustedPeer `json:"peers"`
}

// DefaultDir returns the per-user config directory, honoring
// DRAGZONE_CONFIG_DIR when set.
func DefaultDir() string {
	if env := strings.TrimSpace(os.Getenv("DRAGZONE_CONFIG_DIR")); env != "" {
		return env
	}
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return filepath.Join(".", ".dragzone")
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, AppDirName)
}

// DefaultPortFromEnv returns DRAGZONE_PORT when valid, otherwise DefaultPort.
func DefaultPortFromEnv() int {
	if v := strings.TrimSpace(os.Getenv("DRAGZONE_PORT")); v != "" {
		var p int
		if _, err := fmt.Sscanf(v, "%d", &p); err == nil && p > 0 && p <= 65535 {
			return p
		}
	}
	return DefaultPort
}

func defaultDeviceName() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return "DragZone Device"
	}
	if i := strings.IndexByte(host, '.'); i > 0 {
		host = host[:i]
	}
	host = strings.TrimSpace(strings.ReplaceAll(host, "_", " "))
	if host == "" || strings.EqualFold(host, "localhost") {
		return "DragZone Device"
	}
	return truncateRunes(host, 48)
}

func defaultDownloadDir() string {
	if env := strings.TrimSpace(os.Getenv("DRAGZONE_DOWNLOAD_DIR")); env != "" {
		return env
	}
	docs, err := fsutil.DocumentsDir()
	if err != nil || docs == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return filepath.Join(".", "DragZone Downloads")
		}
		docs = filepath.Join(home, "Documents")
	}
	return filepath.Join(docs, AppDirName)
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// expandDir expands a leading "~" and converts the path to an absolute path.
func expandDir(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				p = home
			} else {
				p = filepath.Join(home, p[2:])
			}
		}
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

// normalize validates and canonicalizes a Config.
func normalize(c *Config) error {
	c.DeviceName = strings.TrimSpace(c.DeviceName)
	if c.DeviceName == "" {
		return errors.New("device name cannot be empty")
	}
	if utf8.RuneCountInString(c.DeviceName) > 48 || len(c.DeviceName) > 120 {
		return errors.New("device name is too long (maximum 48 characters)")
	}
	if fsutil.HasControlRunes(c.DeviceName) {
		return errors.New("device name contains control characters")
	}
	c.DownloadDir = strings.TrimSpace(c.DownloadDir)
	if c.DownloadDir == "" {
		c.DownloadDir = defaultDownloadDir()
	}
	c.DownloadDir = expandDir(c.DownloadDir)
	if c.Port == 0 {
		c.Port = DefaultPortFromEnv()
	}
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	switch c.Appearance {
	case AppearanceSystem, AppearanceDark, AppearanceLight:
	default:
		c.Appearance = AppearanceSystem
	}
	return nil
}

// Prepare validates and canonicalizes a Config copy.
func Prepare(c Config) (Config, error) {
	if err := normalize(&c); err != nil {
		return Config{}, err
	}
	return c, nil
}

func defaultConfig() Config {
	return Config{
		DeviceName:        defaultDeviceName(),
		DownloadDir:       defaultDownloadDir(),
		Port:              DefaultPortFromEnv(),
		AutoAcceptTrusted: false,
		Appearance:        AppearanceSystem,
	}
}

// Load opens (or initializes) the store in dir.
func Load(dir string) (*Store, error) {
	if dir == "" {
		dir = DefaultDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("config: create directory %s: %w", dir, err)
	}
	s := &Store{dir: dir, cfg: defaultConfig(), peers: map[string]TrustedPeer{}}

	cfgPath := filepath.Join(dir, configFile)
	data, err := os.ReadFile(cfgPath)
	switch {
	case err == nil:
		var c Config
		if jerr := json.Unmarshal(data, &c); jerr != nil {
			// Preserve a corrupt file for debugging and continue with defaults.
			_ = os.Rename(cfgPath, cfgPath+".corrupt")
			if werr := s.saveConfigLocked(); werr != nil {
				return nil, werr
			}
		} else {
			if nerr := normalize(&c); nerr != nil {
				c = defaultConfig()
				_ = normalize(&c)
			}
			s.cfg = c
		}
	case errors.Is(err, os.ErrNotExist):
		if nerr := normalize(&s.cfg); nerr != nil {
			return nil, nerr
		}
		if werr := s.saveConfigLocked(); werr != nil {
			return nil, werr
		}
	default:
		return nil, fmt.Errorf("config: read %s: %w", cfgPath, err)
	}
	// Environment overrides for the download directory (not persisted unless
	// the user later changes settings).
	if env := strings.TrimSpace(os.Getenv("DRAGZONE_DOWNLOAD_DIR")); env != "" {
		s.cfg.DownloadDir = expandDir(env)
	}

	peersPath := filepath.Join(dir, peersFile)
	pdata, perr := os.ReadFile(peersPath)
	switch {
	case perr == nil:
		var pf peersFileFormat
		if jerr := json.Unmarshal(pdata, &pf); jerr == nil {
			for id, p := range pf.Peers {
				if _, err := base64.StdEncoding.DecodeString(p.PublicKey); err != nil || len(p.PublicKey) == 0 {
					continue
				}
				if p.DeviceID != "" && p.DeviceID != id {
					continue
				}
				p.DeviceID = id
				s.peers[id] = p
			}
		}
	case errors.Is(perr, os.ErrNotExist):
		// no trusted peers yet
	default:
		return nil, fmt.Errorf("config: read %s: %w", peersPath, perr)
	}
	return s, nil
}

// Dir returns the config directory.
func (s *Store) Dir() string { return s.dir }

// ConfigPath returns the config file path.
func (s *Store) ConfigPath() string { return filepath.Join(s.dir, configFile) }

// PeersPath returns the trusted peers file path.
func (s *Store) PeersPath() string { return filepath.Join(s.dir, peersFile) }

// Config returns a copy of the current configuration.
func (s *Store) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// Update applies fn to a copy of the configuration, validates it, persists it,
// and returns the new value.
func (s *Store) Update(fn func(*Config) error) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cfg
	if err := fn(&next); err != nil {
		return s.cfg, err
	}
	if err := normalize(&next); err != nil {
		return s.cfg, err
	}
	prev := s.cfg
	s.cfg = next
	if err := s.saveConfigLocked(); err != nil {
		s.cfg = prev
		return prev, err
	}
	return next, nil
}

func (s *Store) saveConfigLocked() error {
	b, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := fsutil.AtomicWriteFile(s.ConfigPath(), append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("config: save: %w", err)
	}
	return nil
}

// Trusted returns the trusted peers sorted by name.
func (s *Store) Trusted() []TrustedPeer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]TrustedPeer, 0, len(s.peers))
	for _, p := range s.peers {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].DeviceID < out[j].DeviceID
	})
	return out
}

// IsTrusted returns the trust record for deviceID, if present.
func (s *Store) IsTrusted(deviceID string) (TrustedPeer, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.peers[deviceID]
	return p, ok
}

// Trust records deviceID as a trusted peer, binding its name and public key.
// Re-trusting an existing device updates the stored record (callers must only
// do this after a successful pairing confirmation).
func (s *Store) Trust(deviceID, name string, pub []byte) (TrustedPeer, error) {
	if len(pub) != 32 {
		return TrustedPeer{}, errors.New("config: invalid public key length")
	}
	if name == "" {
		name = "Device " + strings.ToUpper(deviceID)
	}
	p := TrustedPeer{
		DeviceID:  deviceID,
		Name:      name,
		PublicKey: base64.StdEncoding.EncodeToString(pub),
		PairedAt:  time.Now().UTC(),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peers[deviceID] = p
	if err := s.savePeersLocked(); err != nil {
		return p, err
	}
	return p, nil
}

// Untrust removes a device from the trust store.
func (s *Store) Untrust(deviceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.peers[deviceID]; !ok {
		return nil
	}
	delete(s.peers, deviceID)
	return s.savePeersLocked()
}

func (s *Store) savePeersLocked() error {
	pf := peersFileFormat{Version: 1, Peers: s.peers}
	b, err := json.MarshalIndent(pf, "", "  ")
	if err != nil {
		return err
	}
	if err := fsutil.AtomicWriteFile(s.PeersPath(), append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("config: save peers: %w", err)
	}
	return nil
}

// EnsureDownloadDir creates the configured download directory and its
// partial-transfer subdirectory, returning both paths.
func EnsureDownloadDir(downloadDir string) (partialDir string, err error) {
	dir := expandDir(downloadDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("cannot create download folder %s: %w", dir, err)
	}
	partialDir = filepath.Join(dir, ".dragzone-partial")
	if err := os.MkdirAll(partialDir, 0o700); err != nil {
		return "", fmt.Errorf("cannot create working folder %s: %w", partialDir, err)
	}
	return partialDir, nil
}
