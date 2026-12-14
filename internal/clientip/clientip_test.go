package clientip

import (
	"net/http"
	"testing"
)

func req(remote string, headers map[string]string) *http.Request {
	r := &http.Request{RemoteAddr: remote, Header: make(http.Header)}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

func TestFromRequest(t *testing.T) {
	cases := []struct {
		name    string
		r       *http.Request
		trusted string
		want    string
	}{
		{
			name: "direct ignores forged forwarded headers",
			r: req("203.0.113.9:1234", map[string]string{
				"X-Forwarded-For": "198.51.100.1",
				"X-Real-IP":       "198.51.100.2",
			}),
			want: "203.0.113.9",
		},
		{
			name:    "trusted proxy uses forwarded for",
			r:       req("10.0.0.2:1234", map[string]string{"X-Forwarded-For": "203.0.113.9"}),
			trusted: "10.0.0.2",
			want:    "203.0.113.9",
		},
		{
			name:    "trusted cidr chain strips trusted hops and ignores spoofed left side",
			r:       req("10.0.0.3:1234", map[string]string{"X-Forwarded-For": "192.0.2.99, 203.0.113.9, 10.0.0.2"}),
			trusted: "10.0.0.0/8",
			want:    "203.0.113.9",
		},
		{
			name:    "untrusted intermediate stops chain",
			r:       req("10.0.0.3:1234", map[string]string{"X-Forwarded-For": "192.0.2.99, 198.51.100.7"}),
			trusted: "10.0.0.0/8",
			want:    "198.51.100.7",
		},
		{
			name:    "trusted proxy falls back to real ip",
			r:       req("10.0.0.2:1234", map[string]string{"X-Real-IP": "203.0.113.10"}),
			trusted: "10.0.0.2",
			want:    "203.0.113.10",
		},
		{
			name:    "malformed forwarded chain returns remote",
			r:       req("10.0.0.2:1234", map[string]string{"X-Forwarded-For": "203.0.113.9, not-an-ip"}),
			trusted: "10.0.0.2",
			want:    "10.0.0.2",
		},
		{
			name:    "ipv6 trusted cidr",
			r:       req("[2001:db8::2]:1234", map[string]string{"X-Forwarded-For": "2001:db8:1::9"}),
			trusted: "2001:db8::/32",
			want:    "2001:db8:1::9",
		},
		{
			name:    "invalid trusted config does not trust headers",
			r:       req("10.0.0.2:1234", map[string]string{"X-Forwarded-For": "203.0.113.9"}),
			trusted: "proxy.example.com",
			want:    "10.0.0.2",
		},
		{
			name: "auto trusts docker gateway forwarded for",
			r:    req("172.17.0.1:1234", map[string]string{"X-Forwarded-For": "203.0.113.9"}),
			want: "203.0.113.9",
		},
		{
			name: "auto trusts loopback real ip",
			r:    req("127.0.0.1:1234", map[string]string{"X-Real-IP": "203.0.113.10"}),
			want: "203.0.113.10",
		},
		{
			name: "auto private proxy shows lan client",
			r:    req("192.168.1.1:1234", map[string]string{"X-Forwarded-For": "192.168.1.50"}),
			want: "192.168.1.50",
		},
		{
			name: "auto chain strips docker hop and ignores spoofed left side",
			r:    req("172.17.0.1:1234", map[string]string{"X-Forwarded-For": "198.51.100.99, 203.0.113.9, 172.17.0.1"}),
			want: "203.0.113.9",
		},
		{
			name: "auto does not trust cgnat source",
			r:    req("100.64.0.1:1234", map[string]string{"X-Forwarded-For": "203.0.113.9"}),
			want: "100.64.0.1",
		},
		{
			name: "auto trusts ipv6 ula proxy",
			r:    req("[fd00::1]:1234", map[string]string{"X-Forwarded-For": "2001:db8:1::9"}),
			want: "2001:db8:1::9",
		},
		{
			name:    "explicit config overrides auto trust",
			r:       req("172.17.0.1:1234", map[string]string{"X-Forwarded-For": "203.0.113.9"}),
			trusted: "10.0.0.2",
			want:    "172.17.0.1",
		},
		{
			name:    "none disables auto trust",
			r:       req("172.17.0.1:1234", map[string]string{"X-Forwarded-For": "203.0.113.9"}),
			trusted: "none",
			want:    "172.17.0.1",
		},
		{
			name: "auto private direct without headers shows remote",
			r:    req("192.168.1.50:1234", nil),
			want: "192.168.1.50",
		},
		{
			name: "remote without port",
			r:    req("203.0.113.11", nil),
			want: "203.0.113.11",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := FromRequest(c.r, c.trusted); got != c.want {
				t.Fatalf("FromRequest()=%q, want %q", got, c.want)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(""); err != nil {
		t.Fatalf("empty trusted proxies should be valid: %v", err)
	}
	if err := Validate("127.0.0.1, 172.16.0.0/12, ::1"); err != nil {
		t.Fatalf("valid trusted proxies rejected: %v", err)
	}
	if err := Validate("none"); err != nil {
		t.Fatalf("none trusted proxies should be valid: %v", err)
	}
	if err := Validate("proxy.example.com"); err == nil {
		t.Fatal("hostname trusted proxy should be rejected")
	}
}
