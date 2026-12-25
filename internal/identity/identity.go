// Package identity manages the device's long-term Ed25519 identity key,
// self-signed TLS certificate, device identifiers, and pairing-code derivation.
//
// Security model:
//   - Each device owns one Ed25519 key pair generated on first launch and stored
//     with 0600 permissions in the app config directory.
//   - The device ID is the first 16 bytes of SHA-256(public key), hex encoded.
//   - Peers authenticate by proving possession of the private key during a
//     TLS 1.3 handshake using a self-signed certificate derived from that key.
//     There is no PKI; trust is established explicitly through pairing (SAS).
package identity

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"dragzone/internal/fsutil"
)

const (
	// DeviceIDBytes is the number of SHA-256 bytes used in a device ID.
	DeviceIDBytes = 16
	// identityFile is the name of the persisted identity file.
	identityFile = "identity.json"
)

// Identity is the long-term cryptographic identity of the local device.
type Identity struct {
	DeviceID   string // 32 lowercase hex chars
	ShortID    string // human display form, e.g. "A1B2-C3D4"
	PublicKey  ed25519.PublicKey
	PrivateKey ed25519.PrivateKey
	cert       tls.Certificate
}

type storedIdentity struct {
	Version    int    `json:"version"`
	PrivateKey string `json:"private_key"`
	CreatedAt  string `json:"created_at"`
}

// LoadOrCreate loads the identity stored in dir, generating a new one on first run.
func LoadOrCreate(dir string) (*Identity, error) {
	if dir == "" {
		return nil, errors.New("identity: empty config directory")
	}
	path := filepath.Join(dir, identityFile)
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		var st storedIdentity
		if jerr := json.Unmarshal(data, &st); jerr != nil {
			return nil, fmt.Errorf("identity: parse %s: %w", path, jerr)
		}
		seed, derr := base64.StdEncoding.DecodeString(st.PrivateKey)
		if derr != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("identity: %s contains an invalid private key", path)
		}
		return newFromSeed(seed)
	case errors.Is(err, os.ErrNotExist):
		seed := make([]byte, ed25519.SeedSize)
		if _, rerr := rand.Read(seed); rerr != nil {
			return nil, fmt.Errorf("identity: generate key: %w", rerr)
		}
		id, nerr := newFromSeed(seed)
		if nerr != nil {
			return nil, nerr
		}
		st := storedIdentity{
			Version:    1,
			PrivateKey: base64.StdEncoding.EncodeToString(seed),
			CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		}
		out, merr := json.MarshalIndent(st, "", "  ")
		if merr != nil {
			return nil, merr
		}
		if werr := fsutil.AtomicWriteFile(path, out, 0o600); werr != nil {
			return nil, fmt.Errorf("identity: persist key: %w", werr)
		}
		return id, nil
	default:
		return nil, fmt.Errorf("identity: read %s: %w", path, err)
	}
}

// NewFromSeed builds a deterministic identity from a 32-byte Ed25519 seed.
func NewFromSeed(seed []byte) (*Identity, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("identity: seed must be %d bytes", ed25519.SeedSize)
	}
	return newFromSeed(seed)
}

func newFromSeed(seed []byte) (*Identity, error) {
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	id := &Identity{
		DeviceID:   DeviceIDFromPublicKey(pub),
		ShortID:    FormatShortID(DeviceIDFromPublicKey(pub)),
		PublicKey:  pub,
		PrivateKey: priv,
	}
	cert, err := selfSignedCertificate(id)
	if err != nil {
		return nil, err
	}
	id.cert = cert
	return id, nil
}

// DeviceIDFromPublicKey returns the 32-char hex device ID for an Ed25519 public key.
func DeviceIDFromPublicKey(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:DeviceIDBytes])
}

// FormatShortID renders the first 8 hex chars of a device ID as "XXXX-XXXX".
func FormatShortID(deviceID string) string {
	s := strings.ToUpper(deviceID)
	if len(s) >= 8 {
		return s[:4] + "-" + s[4:8]
	}
	return s
}

// ParseShortID accepts "XXXX-XXXX" or 8 hex chars and returns the normalized short ID.
func ParseShortID(s string) (string, bool) {
	clean := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), "-", ""))
	if len(clean) != 8 {
		return "", false
	}
	for _, r := range clean {
		if !strings.ContainsRune("0123456789ABCDEF", r) {
			return "", false
		}
	}
	return clean[:4] + "-" + clean[4:], true
}

func selfSignedCertificate(id *Identity) (tls.Certificate, error) {
	serialHash := sha256.Sum256(append([]byte("dragzone-cert-v1:"), id.PublicKey...))
	serial := new(big.Int).SetBytes(serialHash[:16])
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "dragzone:" + id.DeviceID, Organization: []string{"DragZone"}},
		NotBefore:             time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2074, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, id.PublicKey, id.PrivateKey)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("identity: create certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("identity: parse certificate: %w", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  id.PrivateKey,
		Leaf:        leaf,
	}, nil
}

// Certificate returns the device's self-signed TLS certificate.
func (id *Identity) Certificate() tls.Certificate { return id.cert }

// ParsePeerCertificate validates a peer's self-signed certificate chain and
// returns the authenticated device ID and public key.
//
// A certificate is accepted only when it is a single self-signed Ed25519
// certificate whose subject CN is "dragzone:<device id>" and whose device ID is
// derived from the certified public key.
func ParsePeerCertificate(rawCerts [][]byte) (deviceID string, pub ed25519.PublicKey, err error) {
	if len(rawCerts) != 1 {
		return "", nil, errors.New("identity: expected exactly one peer certificate")
	}
	cert, err := x509.ParseCertificate(rawCerts[0])
	if err != nil {
		return "", nil, fmt.Errorf("identity: parse peer certificate: %w", err)
	}
	if cert.PublicKeyAlgorithm != x509.Ed25519 {
		return "", nil, errors.New("identity: peer certificate is not Ed25519")
	}
	edPub, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok {
		return "", nil, errors.New("identity: unexpected public key type")
	}
	if err := cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature); err != nil {
		return "", nil, fmt.Errorf("identity: peer certificate is not self-signed: %w", err)
	}
	// Reject CA-style certificates that could sign other certificates.
	if cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign != 0 {
		return "", nil, errors.New("identity: peer certificate must not be a CA")
	}
	id := DeviceIDFromPublicKey(edPub)
	if cert.Subject.CommonName != "dragzone:"+id {
		return "", nil, errors.New("identity: peer certificate identity mismatch")
	}
	return id, edPub, nil
}

// BaseTLSConfig returns a TLS 1.3 config that requests and verifies the peer's
// raw self-signed certificate. PKI verification is intentionally replaced by
// ParsePeerCertificate; trust decisions happen at the application layer.
func BaseTLSConfig(id *Identity) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		Certificates:       []tls.Certificate{id.cert},
		NextProtos:         []string{"dragzone/1"},
		ClientAuth:         tls.RequireAnyClientCert,
		InsecureSkipVerify: true, // verification is performed by VerifyPeerCertificate
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			_, _, err := ParsePeerCertificate(rawCerts)
			return err
		},
	}
}

// CloneTLSConfigForServer returns a server-role TLS config.
func (id *Identity) ServerTLSConfig() *tls.Config {
	cfg := BaseTLSConfig(id)
	cfg.ServerName = ""
	return cfg
}

// ClientTLSConfig returns a client-role TLS config.
func (id *Identity) ClientTLSConfig() *tls.Config {
	return BaseTLSConfig(id)
}

// PairingCode derives the 6-digit Short Authentication String shown on both
// devices during pairing. exporter must come from the TLS 1.3 exporter of the
// connection being paired, so a man-in-the-middle terminating two TLS sessions
// produces two different codes.
func PairingCode(exporter []byte, initiatorID, responderID string) string {
	mac := hmac.New(sha256.New, exporter)
	mac.Write([]byte("dragzone-pair-code-v1|" + initiatorID + "|" + responderID))
	sum := mac.Sum(nil)
	n := uint32(sum[0])<<24 | uint32(sum[1])<<16 | uint32(sum[2])<<8 | uint32(sum[3])
	n %= 1000000
	return fmt.Sprintf("%03d %03d", n/1000, n%1000)
}

// PairingExporterLabel is the TLS exporter label used for pairing codes.
const PairingExporterLabel = "dragzone/pairing/v1"

// PairingExporterContext binds the exporter output to both device IDs.
func PairingExporterContext(initiatorID, responderID string) []byte {
	return []byte(initiatorID + "|" + responderID)
}
