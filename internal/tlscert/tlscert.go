// Package tlscert creates and persists a local CA and a server certificate
// for the machine's LAN addresses, using only the standard library.
//
// Files in dir (all 0600): ca.crt, ca.key, server.crt, server.key.
// The CA is created once; the server cert is re-issued whenever the wanted
// SANs change (e.g. a new DHCP lease), it nears expiry, or it no longer
// chains to the CA.
package tlscert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	caValidity     = 10 * 365 * 24 * time.Hour
	leafValidity   = 397 * 24 * time.Hour // stays under Apple's 398-day limit
	leafRenewAhead = 30 * 24 * time.Hour
)

// Bundle is the loaded certificate material.
type Bundle struct {
	// CAPEM is the CA certificate, PEM-encoded, served at /ca.crt.
	CAPEM []byte
	// CAFingerprint is the SHA-256 of the CA's DER bytes, colon-separated hex.
	CAFingerprint string
	// Cert is the server certificate chain + key for tls.Config.
	Cert tls.Certificate
	// IPs and DNSNames are the server certificate's SANs.
	IPs      []net.IP
	DNSNames []string
}

// TLSConfig returns a server tls.Config using the bundle's certificate.
func (b *Bundle) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{b.Cert},
		NextProtos:   []string{"h2", "http/1.1"},
	}
}

// DefaultSANs returns the LAN IPs (all up, non-loopback, non-link-local
// interface addresses plus 127.0.0.1 and ::1) and DNS names (localhost,
// hostname, hostname.local) the server should be reachable as.
func DefaultSANs() (ips []net.IP, dns []string) {
	ips = []net.IP{net.IPv4(127, 0, 0, 1).To4(), net.IPv6loopback}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				ipn, ok := a.(*net.IPNet)
				if !ok || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() {
					continue
				}
				ip := ipn.IP
				if v4 := ip.To4(); v4 != nil {
					ip = v4
				}
				ips = append(ips, ip)
			}
		}
	}
	dns = []string{"localhost"}
	if h, err := os.Hostname(); err == nil && h != "" {
		h = strings.ToLower(strings.TrimSuffix(h, ".local"))
		dns = append(dns, h, h+".local")
	}
	return normalizeIPs(ips), normalizeDNS(dns)
}

// LANIPs returns the non-loopback IPs from ips, for printing URLs.
func LANIPs(ips []net.IP) []net.IP {
	var out []net.IP
	for _, ip := range ips {
		if !ip.IsLoopback() {
			out = append(out, ip)
		}
	}
	return out
}

// Ensure loads or creates the CA and server certificate in dir for the given SANs.
func Ensure(dir string, ips []net.IP, dns []string, now time.Time) (*Bundle, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create cert dir: %w", err)
	}
	ips, dns = normalizeIPs(ips), normalizeDNS(dns)

	caCert, caKey, err := loadOrCreateCA(dir, now)
	if err != nil {
		return nil, err
	}

	leafPath, keyPath := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	leaf, leafKey, err := loadPair(leafPath, keyPath)
	if err != nil || !leafUsable(leaf, caCert, ips, dns, now) {
		leaf, leafKey, err = issueLeaf(caCert, caKey, ips, dns, now)
		if err != nil {
			return nil, err
		}
		if err := writePair(leafPath, keyPath, leaf, leafKey); err != nil {
			return nil, err
		}
	}

	sum := sha256.Sum256(caCert.Raw)
	hexSum := strings.ToUpper(hex.EncodeToString(sum[:]))
	var fp strings.Builder
	for i := 0; i < len(hexSum); i += 2 {
		if i > 0 {
			fp.WriteByte(':')
		}
		fp.WriteString(hexSum[i : i+2])
	}

	return &Bundle{
		CAPEM:         pemCert(caCert),
		CAFingerprint: fp.String(),
		Cert: tls.Certificate{
			Certificate: [][]byte{leaf.Raw, caCert.Raw},
			PrivateKey:  leafKey,
			Leaf:        leaf,
		},
		IPs:      ips,
		DNSNames: dns,
	}, nil
}

func loadOrCreateCA(dir string, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certPath, keyPath := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	cert, key, err := loadPair(certPath, keyPath)
	if err == nil && cert.IsCA && now.Before(cert.NotAfter) {
		return cert, key, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("load CA (delete %s to regenerate): %w", dir, err)
	}

	key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate CA key: %w", err)
	}
	host, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "tnchi-chat local CA (" + host + ")", Organization: []string{"tnchi-chat"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(caValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("create CA cert: %w", err)
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("parse CA cert: %w", err)
	}
	if err := writePair(certPath, keyPath, cert, key); err != nil {
		return nil, nil, err
	}
	// A new CA invalidates any old server cert.
	_ = os.Remove(filepath.Join(dir, "server.crt"))
	_ = os.Remove(filepath.Join(dir, "server.key"))
	return cert, key, nil
}

func issueLeaf(ca *x509.Certificate, caKey *ecdsa.PrivateKey, ips []net.IP, dns []string, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate server key: %w", err)
	}
	cn := "localhost"
	if len(dns) > 1 {
		cn = dns[1]
	}
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"tnchi-chat"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(leafValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		IPAddresses:           ips,
		DNSNames:              dns,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("create server cert: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("parse server cert: %w", err)
	}
	return cert, key, nil
}

func leafUsable(leaf, ca *x509.Certificate, ips []net.IP, dns []string, now time.Time) bool {
	if leaf.CheckSignatureFrom(ca) != nil {
		return false
	}
	if now.Add(leafRenewAhead).After(leaf.NotAfter) {
		return false
	}
	return slices.EqualFunc(normalizeIPs(leaf.IPAddresses), ips, net.IP.Equal) &&
		slices.Equal(normalizeDNS(leaf.DNSNames), dns)
}

func loadPair(certPath, keyPath string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, err
	}
	cb, _ := pem.Decode(certPEM)
	kb, _ := pem.Decode(keyPEM)
	if cb == nil || kb == nil {
		return nil, nil, fmt.Errorf("invalid PEM in %s or %s", certPath, keyPath)
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", certPath, err)
	}
	k, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", keyPath, err)
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, nil, fmt.Errorf("%s: not an ECDSA key", keyPath)
	}
	return cert, key, nil
}

func writePair(certPath, keyPath string, cert *x509.Certificate, key *ecdsa.PrivateKey) error {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("marshal key: %w", err)
	}
	if err := writeFile0600(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
		return err
	}
	return writeFile0600(certPath, pemCert(cert))
}

// writeFile0600 writes atomically via a temp file + rename.
func writeFile0600(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer os.Remove(tmp.Name()) // no-op after successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}

func pemCert(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

func randomSerial() *big.Int {
	// 128 random bits; crypto/rand.Int does not fail on supported platforms.
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	return n
}

func normalizeIPs(ips []net.IP) []net.IP {
	out := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		if !slices.ContainsFunc(out, ip.Equal) {
			out = append(out, ip)
		}
	}
	slices.SortFunc(out, func(a, b net.IP) int { return bytes.Compare(a.To16(), b.To16()) })
	return out
}

func normalizeDNS(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.ToLower(n)
		if n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	// Keep "localhost" first (used for CN fallback ordering), sort the rest.
	slices.Sort(out)
	if i := slices.Index(out, "localhost"); i > 0 {
		out = append([]string{"localhost"}, slices.Delete(out, i, i+1)...)
	}
	return out
}
