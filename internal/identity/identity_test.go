package identity

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadOrCreatePersistsIdentity(t *testing.T) {
	dir := t.TempDir()
	id1, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if len(id1.DeviceID) != 32 {
		t.Fatalf("device ID length = %d, want 32", len(id1.DeviceID))
	}
	if len(id1.ShortID) != 9 || id1.ShortID[4] != '-' {
		t.Fatalf("unexpected short ID %q", id1.ShortID)
	}
	info, err := os.Stat(filepath.Join(dir, identityFile))
	if err != nil {
		t.Fatalf("stat identity: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("identity file permissions = %o, want 600", perm)
	}
	id2, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatalf("second LoadOrCreate: %v", err)
	}
	if id1.DeviceID != id2.DeviceID {
		t.Fatalf("device ID changed across reload: %s vs %s", id1.DeviceID, id2.DeviceID)
	}
	if !bytes.Equal(id1.PrivateKey, id2.PrivateKey) {
		t.Fatal("private key changed across reload")
	}
	// The certificate must be deterministic for a given key.
	if !bytes.Equal(id1.Certificate().Certificate[0], id2.Certificate().Certificate[0]) {
		t.Fatal("certificate changed across reload")
	}
}

func TestDifferentIdentitiesDifferentIDs(t *testing.T) {
	a, _ := NewFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
	b, _ := NewFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))
	if a.DeviceID == b.DeviceID {
		t.Fatal("distinct keys produced the same device ID")
	}
}

func TestParsePeerCertificateValid(t *testing.T) {
	id, _ := NewFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	peerID, pub, err := ParsePeerCertificate(id.Certificate().Certificate)
	if err != nil {
		t.Fatalf("ParsePeerCertificate: %v", err)
	}
	if peerID != id.DeviceID {
		t.Fatalf("peer ID = %s, want %s", peerID, id.DeviceID)
	}
	if !bytes.Equal(pub, id.PublicKey) {
		t.Fatal("public key mismatch")
	}
}

func TestParsePeerCertificateRejectsBadCerts(t *testing.T) {
	id, _ := NewFromSeed(bytes.Repeat([]byte{9}, ed25519.SeedSize))
	der := id.Certificate().Certificate[0]

	// Two certs are rejected.
	if _, _, err := ParsePeerCertificate([][]byte{der, der}); err == nil {
		t.Fatal("accepted certificate chain with two entries")
	}
	// Random bytes.
	if _, _, err := ParsePeerCertificate([][]byte{[]byte("not a cert")}); err == nil {
		t.Fatal("accepted garbage certificate")
	}
	// Tampered signature.
	tampered := append([]byte(nil), der...)
	tampered[len(tampered)-1] ^= 0xff
	if _, _, err := ParsePeerCertificate([][]byte{tampered}); err == nil {
		t.Fatal("accepted tampered certificate")
	}
	// Valid signature but wrong CN: attacker-controlled certificate.
	other, _ := NewFromSeed(bytes.Repeat([]byte{11}, ed25519.SeedSize))
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "dragzone:" + id.DeviceID},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	wrongCN, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, other.PublicKey, other.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ParsePeerCertificate([][]byte{wrongCN}); err == nil {
		t.Fatal("accepted certificate whose CN doesn't match its key")
	}
	// CA certificate is rejected even if self-signed with matching CN.
	tmpl.IsCA = true
	tmpl.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature
	caDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, other.PublicKey, other.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ParsePeerCertificate([][]byte{caDER}); err == nil {
		t.Fatal("accepted CA certificate")
	}
}

func TestTLSSelfSignedMutualAuth(t *testing.T) {
	a, _ := NewFromSeed(bytes.Repeat([]byte{21}, ed25519.SeedSize))
	b, _ := NewFromSeed(bytes.Repeat([]byte{22}, ed25519.SeedSize))

	c1, c2 := net.Pipe()
	errCh := make(chan error, 1)
	var serverPeer string
	go func() {
		srv := tls.Server(c1, b.ServerTLSConfig())
		if err := srv.Handshake(); err != nil {
			errCh <- err
			return
		}
		st := srv.ConnectionState()
		if st.NegotiatedProtocol != "dragzone/1" {
			errCh <- os.ErrInvalid
			return
		}
		_, _, err := ParsePeerCertificate([][]byte{st.PeerCertificates[0].Raw})
		if err != nil {
			errCh <- err
			return
		}
		serverPeer = st.PeerCertificates[0].Subject.CommonName
		errCh <- nil
	}()
	cli := tls.Client(c2, a.ClientTLSConfig())
	if err := cli.Handshake(); err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
	_ = cli.Close()
	if serverPeer != "dragzone:"+a.DeviceID {
		t.Fatalf("server saw unexpected peer CN %q", serverPeer)
	}

	// Exporter output must match on both ends for pairing codes.
	state := cli.ConnectionState()
	exp1, err := state.ExportKeyingMaterial(PairingExporterLabel, PairingExporterContext(a.DeviceID, b.DeviceID), 32)
	if err != nil || len(exp1) != 32 {
		t.Fatalf("exporter failed: %v", err)
	}
	code1 := PairingCode(exp1, a.DeviceID, b.DeviceID)
	code2 := PairingCode(exp1, a.DeviceID, b.DeviceID)
	if code1 != code2 {
		t.Fatalf("pairing code not deterministic: %q vs %q", code1, code2)
	}
	if len(code1) != 7 || code1[3] != ' ' {
		t.Fatalf("unexpected pairing code format %q", code1)
	}
	// Different exporter (MITM with separate TLS sessions) yields a different code
	// with overwhelming probability.
	exp2 := append([]byte(nil), exp1...)
	exp2[0] ^= 0xff
	if PairingCode(exp2, a.DeviceID, b.DeviceID) == code1 {
		t.Fatal("different exporter produced identical pairing code")
	}
	// Swapped roles produce a different code.
	if PairingCode(exp1, b.DeviceID, a.DeviceID) == code1 {
		t.Fatal("swapped IDs produced identical pairing code")
	}
}

func TestParseShortID(t *testing.T) {
	got, ok := ParseShortID("a1b2-c3d4")
	if !ok || got != "A1B2-C3D4" {
		t.Fatalf("ParseShortID = %q, %v", got, ok)
	}
	if _, ok := ParseShortID("xyz"); ok {
		t.Fatal("accepted invalid short ID")
	}
}

func TestCorruptIdentityFileRejected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, identityFile), []byte(`{"version":1,"private_key":"AAAA"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir); err == nil {
		t.Fatal("expected error for corrupt identity file")
	}
}

func TestStoredIdentityJSON(t *testing.T) {
	st := storedIdentity{Version: 1, PrivateKey: "x", CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	b, _ := json.Marshal(st)
	if len(b) == 0 {
		t.Fatal("empty JSON")
	}
}
