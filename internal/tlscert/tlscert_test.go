package tlscert

import (
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var (
	testIPs = []net.IP{net.ParseIP("192.168.1.10"), net.ParseIP("127.0.0.1")}
	testDNS = []string{"localhost", "box", "box.local"}
)

func TestEnsureCreatesVerifiableChain(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	b, err := Ensure(dir, testIPs, testDNS, now)
	if err != nil {
		t.Fatal(err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b.CAPEM) {
		t.Fatal("CAPEM not parseable")
	}
	leaf := b.Cert.Leaf
	for _, host := range []string{"192.168.1.10", "box.local", "localhost"} {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: pool, CurrentTime: now}); err != nil {
			t.Errorf("verify for %s: %v", host, err)
		}
	}
	if leaf.IsCA {
		t.Error("leaf must not be a CA")
	}
	if len(b.CAFingerprint) != 32*3-1 {
		t.Errorf("fingerprint format: %q", b.CAFingerprint)
	}

	for _, name := range []string{"ca.key", "server.key", "ca.crt", "server.crt"} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s perm = %o, want 600", name, perm)
		}
	}
}

func TestEnsureReusesAndRotates(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	b1, err := Ensure(dir, testIPs, testDNS, now)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		ips         []net.IP
		at          time.Time
		wantNewLeaf bool
	}{
		{"same SANs reuses leaf", testIPs, now, false},
		{"IP change reissues leaf", []net.IP{net.ParseIP("10.0.0.5")}, now, true},
		{"near expiry reissues leaf", testIPs, now.Add(leafValidity - 24*time.Hour), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset to b1's state for each case.
			if _, err := Ensure(dir, testIPs, testDNS, now); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(filepath.Join(dir, "server.crt"))
			b2, err := Ensure(dir, tt.ips, testDNS, tt.at)
			if err != nil {
				t.Fatal(err)
			}
			after, _ := os.ReadFile(filepath.Join(dir, "server.crt"))
			if got := string(before) != string(after); got != tt.wantNewLeaf {
				t.Errorf("new leaf = %v, want %v", got, tt.wantNewLeaf)
			}
			if string(b2.CAPEM) != string(b1.CAPEM) {
				t.Error("CA must never change")
			}
		})
	}
}
