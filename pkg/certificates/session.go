package certificates

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/kubev2v/forklift/pkg/nbd/announce"
)

// sessionLifetime outlasts any single inspection run; the material is never stored.
const sessionLifetime = 7 * 24 * time.Hour

// SessionTLS is the mutual-TLS material for one deep-inspection run, all PEM:
// a CA and the agent's client leaf. Each helper gets its own server leaf from
// ServerFor. The CA key stays in memory and never leaves this process.
type SessionTLS struct {
	CA         []byte
	ClientCert []byte
	ClientKey  []byte

	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
}

// NewSessionTLS creates a CA and the client leaf it signs.
func NewSessionTLS() (*SessionTLS, error) {
	ca, caKey, err := issue(&x509.Certificate{
		Subject:               pkix.Name{Organization: []string{"Red Hat"}, CommonName: "oma-inspection-ca"},
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("creating the session CA: %w", err)
	}
	client, clientKey, err := issue(leaf("oma-agent", x509.ExtKeyUsageClientAuth), ca, caKey)
	if err != nil {
		return nil, fmt.Errorf("creating the agent certificate: %w", err)
	}
	s := &SessionTLS{CA: certPEM(ca), ClientCert: certPEM(client), ca: ca, caKey: caKey}
	if s.ClientKey, err = keyPEM(clientKey); err != nil {
		return nil, err
	}
	return s, nil
}

// ServerFor issues a helper's server leaf, naming announce.ServerName and the
// helper's IP. libnbd before 1.22 ignores tls-hostname and checks the address
// it dials, so the IP has to be in the certificate.
func (s *SessionTLS) ServerFor(ip string) (cert, key []byte, err error) {
	addr := net.ParseIP(ip)
	if addr == nil {
		return nil, nil, fmt.Errorf("invalid helper IP %q", ip)
	}
	tmpl := leaf(announce.ServerName, x509.ExtKeyUsageServerAuth)
	tmpl.IPAddresses = []net.IP{addr}
	c, k, err := issue(tmpl, s.ca, s.caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("creating the helper certificate: %w", err)
	}
	if key, err = keyPEM(k); err != nil {
		return nil, nil, err
	}
	return certPEM(c), key, nil
}

// WriteClientDir writes the client half in the layout nbdkit's nbd plugin,
// qemu and announce clients read: ca-cert.pem, client-cert.pem, client-key.pem.
func (s *SessionTLS) WriteClientDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for name, data := range map[string][]byte{
		announce.CACert:     s.CA,
		announce.ClientCert: s.ClientCert,
		announce.ClientKey:  s.ClientKey,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func leaf(name string, usage x509.ExtKeyUsage) *x509.Certificate {
	return &x509.Certificate{
		Subject:     pkix.Name{CommonName: name},
		DNSNames:    []string{name},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
}

// issue signs tmpl with parent, or self-signs it when parent is nil.
func issue(tmpl, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	if tmpl.SerialNumber, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127)); err != nil {
		return nil, nil, err
	}
	// Backdated so a helper whose clock runs behind the agent's still accepts the chain.
	tmpl.NotBefore = time.Now().Add(-time.Hour)
	tmpl.NotAfter = time.Now().Add(sessionLifetime)
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, key, err
}

func certPEM(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

func keyPEM(k *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}
