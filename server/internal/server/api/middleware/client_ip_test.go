package middleware

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestClientIP(t *testing.T) {
	trusted := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("192.0.2.1/32"),
		netip.MustParsePrefix("2001:db8:1::/48"),
	}
	for _, tc := range []struct {
		name      string
		trusted   []netip.Prefix
		peer      string
		forwarded []string
		headers   map[string]string
		want      string
	}{
		{name: "no trusted proxies", peer: "10.0.0.1:1234", forwarded: []string{"203.0.113.9"}, want: "10.0.0.1:1234"},
		{name: "untrusted peer spoofs forwarded", trusted: trusted, peer: "198.51.100.7:1234", forwarded: []string{"203.0.113.9"}, want: "198.51.100.7:1234"},
		{name: "untrusted peer spoofs loopback", trusted: trusted, peer: "198.51.100.7:1234", forwarded: []string{"127.0.0.1"}, want: "198.51.100.7:1234"},
		{name: "real ip headers ignored", trusted: trusted, peer: "10.0.0.1:1234", headers: map[string]string{"X-Real-IP": "203.0.113.9", "True-Client-IP": "203.0.113.10"}, want: "10.0.0.1:1234"},
		{name: "trusted peer", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"203.0.113.9"}, want: "203.0.113.9:0"},
		{name: "right-most untrusted hop", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"1.1.1.1, 203.0.113.9"}, want: "203.0.113.9:0"},
		{name: "chained trusted proxies", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"198.51.100.1, 203.0.113.9, 192.0.2.1, 10.0.0.2"}, want: "203.0.113.9:0"},
		{name: "header lines join in order", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"198.51.100.1", "203.0.113.9, 10.0.0.2"}, want: "203.0.113.9:0"},
		{name: "every hop trusted", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"10.0.0.3, 10.0.0.2"}, want: "10.0.0.3:0"},
		{name: "malformed last hop", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"203.0.113.9, unknown"}, want: "10.0.0.1:1234"},
		{name: "malformed hop after trusted hop", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"203.0.113.9, unknown, 10.0.0.2"}, want: "10.0.0.2:0"},
		{name: "empty hop", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"203.0.113.9,,10.0.0.2"}, want: "10.0.0.2:0"},
		{name: "empty header", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{""}, want: "10.0.0.1:1234"},
		{name: "hop with port", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"203.0.113.9:4711"}, want: "203.0.113.9:0"},
		{name: "zoned hop", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"fe80::1%eth0"}, want: "10.0.0.1:1234"},
		{name: "IPv4-mapped hop", trusted: trusted, peer: "10.0.0.1:1234", forwarded: []string{"::ffff:203.0.113.9"}, want: "203.0.113.9:0"},
		{name: "IPv6 client", trusted: trusted, peer: "[2001:db8:1::5]:443", forwarded: []string{"2001:db8:ffff::9"}, want: "[2001:db8:ffff::9]:0"},
		{name: "IPv6 hop with port", trusted: trusted, peer: "[2001:db8:1::5]:443", forwarded: []string{"[2001:db8:ffff::9]:4711, 2001:db8:1::6"}, want: "[2001:db8:ffff::9]:0"},
		{name: "IPv6 untrusted peer", trusted: trusted, peer: "[2001:db8:2::5]:443", forwarded: []string{"2001:db8:ffff::9"}, want: "[2001:db8:2::5]:443"},
		{name: "unparseable peer", trusted: trusted, peer: "pipe", forwarded: []string{"203.0.113.9"}, want: "pipe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			handler := ClientIP(tc.trusted)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.RemoteAddr
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.peer
			for _, value := range tc.forwarded {
				req.Header.Add("X-Forwarded-For", value)
			}
			for name, value := range tc.headers {
				req.Header.Set(name, value)
			}
			handler.ServeHTTP(httptest.NewRecorder(), req)
			if got != tc.want {
				t.Fatalf("RemoteAddr = %q, want %q", got, tc.want)
			}
		})
	}
}
