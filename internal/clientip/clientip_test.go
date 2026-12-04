package clientip

import "testing"

func TestParse(t *testing.T) {
	tests := []struct{ in, key, group string }{
		{"192.168.1.5:5000", "192.168.1.5", "192.168.1.5"},
		{"192.168.1.5", "192.168.1.5", "192.168.1.5"},
		{"[::ffff:10.0.0.1]:80", "10.0.0.1", "10.0.0.1"},
		{"[2001:db8:1:2:aaaa::1]:443", "2001:db8:1:2:aaaa::1", "2001:db8:1:2::/64"},
		{"[2001:db8:1:2:bbbb::9]:443", "2001:db8:1:2:bbbb::9", "2001:db8:1:2::/64"},
		{"[fe80::1%en0]:443", "fe80::1", "fe80::/64"},
		{"[fe80::1%eth1]:443", "fe80::1", "fe80::/64"}, // zone ignored
		{"not-an-ip", "not-an-ip", "not-an-ip"},
	}
	for _, tt := range tests {
		got := Parse(tt.in)
		if got.Key != tt.key || got.Group != tt.group {
			t.Errorf("Parse(%q) = %+v, want {%s %s}", tt.in, got, tt.key, tt.group)
		}
	}
}
