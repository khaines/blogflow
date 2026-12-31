package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewClientIPResolver_InvalidCIDR(t *testing.T) {
	_, err := NewClientIPResolver([]string{"not-a-cidr"})
	if err == nil {
		t.Fatal("expected error for invalid CIDR, got nil")
	}
}

func TestClientIP_NoTrustedProxies(t *testing.T) {
	resolver, err := NewClientIPResolver(nil)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.50:12345"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("X-Real-IP", "5.6.7.8")

	got := resolver.ClientIP(req)
	if got != "203.0.113.50" {
		t.Errorf("ClientIP = %q, want %q (should ignore forwarded headers)", got, "203.0.113.50")
	}
}

func TestClientIP_TrustedProxy_XForwardedFor(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.50, 10.0.0.5")

	got := resolver.ClientIP(req)
	if got != "203.0.113.50" {
		t.Errorf("ClientIP = %q, want %q", got, "203.0.113.50")
	}
}

func TestClientIP_TrustedProxy_XRealIP(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:1234"
	req.Header.Set("X-Real-IP", "203.0.113.99")

	got := resolver.ClientIP(req)
	if got != "203.0.113.99" {
		t.Errorf("ClientIP = %q, want %q", got, "203.0.113.99")
	}
}

func TestClientIP_TrustedProxy_XFFPreferredOverXRealIP(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.1")
	req.Header.Set("X-Real-IP", "203.0.113.99")

	got := resolver.ClientIP(req)
	if got != "198.51.100.1" {
		t.Errorf("ClientIP = %q, want %q (XFF should take precedence)", got, "198.51.100.1")
	}
}

func TestClientIP_TrustedProxy_AllXFFTrusted_ReturnsLeftmost(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8", "172.16.0.0/12"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "10.0.0.2, 172.16.0.5")
	req.Header.Set("X-Real-IP", "203.0.113.77")

	// X-Real-IP is ignored whenever X-Forwarded-For is present, so a
	// client-supplied X-Real-IP cannot override the proxy chain.
	got := resolver.ClientIP(req)
	if got != "10.0.0.2" {
		t.Errorf("ClientIP = %q, want %q (all XFF trusted, should return left-most hop)", got, "10.0.0.2")
	}
}

func TestClientIP_TrustedProxy_NoHeaders_FallsToRemoteAddr(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:1234"

	got := resolver.ClientIP(req)
	if got != "10.0.0.1" {
		t.Errorf("ClientIP = %q, want %q", got, "10.0.0.1")
	}
}

func TestClientIP_UntrustedProxy(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.168.1.1:5555"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")

	got := resolver.ClientIP(req)
	if got != "192.168.1.1" {
		t.Errorf("ClientIP = %q, want %q (proxy not trusted)", got, "192.168.1.1")
	}
}

func TestClientIP_IPv6(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"fd00::/8"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "[fd00::1]:8080"
	req.Header.Set("X-Forwarded-For", "2001:db8::1")

	got := resolver.ClientIP(req)
	if got != "2001:db8::1" {
		t.Errorf("ClientIP = %q, want %q", got, "2001:db8::1")
	}
}

func TestClientIP_MultipleXFF_SkipsTrusted(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.1, 10.0.0.2, 10.0.0.3")

	got := resolver.ClientIP(req)
	if got != "203.0.113.1" {
		t.Errorf("ClientIP = %q, want %q (should skip trusted proxies right-to-left)", got, "203.0.113.1")
	}
}

func TestExtractIP(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"1.2.3.4:5678", "1.2.3.4"},
		{"[::1]:80", "::1"},
		{"1.2.3.4", "1.2.3.4"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			if got := extractIP(tt.input); got != tt.want {
				t.Errorf("extractIP(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestClientIP_TrustedProxy_MultipleXFFHeaderLines(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name  string
		lines []string
		want  string
	}{
		// The proxy adds a line of its own to the one that the client sent.
		{"right-most untrusted across the lines", []string{"6.6.6.6", "203.0.113.9"}, "203.0.113.9"},
		{"the walk stops across lines", []string{"6.6.6.6", "unknown"}, "10.0.0.5"},
		{"trusted last line", []string{"203.0.113.9", "10.0.0.2"}, "203.0.113.9"},
		{"empty line between two others", []string{"203.0.113.9", "", "10.0.0.2"}, "203.0.113.9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "10.0.0.5:1234"
			for _, line := range tt.lines {
				req.Header.Add("X-Forwarded-For", line)
			}
			if got := resolver.ClientIP(req); got != tt.want {
				t.Fatalf("ClientIP(XFF=%q) = %q, want %q", tt.lines, got, tt.want)
			}
		})
	}
}

// The sender chooses how many commas the header holds, so the walk must build no
// list or joined copy from them; an empty entry costs no allocation. #435
func TestClientIPDoesNotAllocatePerComma(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.5:1234"
	allocs := func() float64 { return testing.AllocsPerRun(100, func() { resolver.ClientIP(req) }) }
	without := allocs()
	req.Header.Add("X-Forwarded-For", strings.Repeat(",", 1024))
	req.Header.Add("X-Forwarded-For", strings.Repeat(",", 1024))
	if with := allocs(); with != without {
		t.Fatalf("allocations with two lines of commas = %v, want %v as without the header", with, without)
	}
}

func TestClientIP_TrustedProxy_RejectsNonIPValues(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		header string
		value  string
		want   string
	}{
		{"xff garbage", "X-Forwarded-For", "not-an-ip", "10.0.0.5"},
		{"xff garbage left of trusted", "X-Forwarded-For", "not-an-ip, 10.0.0.9", "10.0.0.9"},
		{"xff garbage right of client", "X-Forwarded-For", "203.0.113.9, unknown", "10.0.0.5"},
		{"x-real-ip garbage", "X-Real-IP", "not-an-ip", "10.0.0.5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "10.0.0.5:1234"
			req.Header.Set(tt.header, tt.value)
			if got := resolver.ClientIP(req); got != tt.want {
				t.Fatalf("ClientIP = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClientIP_TrustedProxy_NormalizesHops(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name  string
		value string
		want  string
	}{
		{"ipv4 with port", "203.0.113.9:4711", "203.0.113.9"},
		{"bracketed ipv6 with port", "[2001:db8::1]:4711", "2001:db8::1"},
		{"bracketed ipv6", "[2001:db8::1]", "2001:db8::1"},
		{"ipv6 zone", "fe80::1%eth0", "fe80::1"},
		{"ipv4-mapped ipv6", "::ffff:203.0.113.9", "203.0.113.9"},
		{"trailing comma", "203.0.113.9,", "203.0.113.9"},
		{"trailing comma and space", "203.0.113.9, ", "203.0.113.9"},
		{"empty middle element", "203.0.113.9, , 10.0.0.2", "203.0.113.9"},
		{"trusted hop with port", "203.0.113.9, 10.0.0.2:80", "203.0.113.9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "10.0.0.5:1234"
			req.Header.Set("X-Forwarded-For", tt.value)
			if got := resolver.ClientIP(req); got != tt.want {
				t.Fatalf("ClientIP(XFF=%q) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}
}

func TestClientIP_TrustedProxy_XRealIPWithPort(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.5:1234"
	req.Header.Set("X-Real-IP", "203.0.113.9:4711")
	if got := resolver.ClientIP(req); got != "203.0.113.9" {
		t.Fatalf("ClientIP = %q, want 203.0.113.9", got)
	}
}

func TestClientIP_TrustedProxy_XRealIPIgnoredWhenXFFPresent(t *testing.T) {
	resolver, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "10.0.0.2")
	req.Header.Set("X-Real-IP", "6.6.6.6")

	// Compare against the address the resolver must return, not merely against
	// the X-Real-IP value: a resolver that answered with the peer address, or
	// with anything else but the XFF peer, would pass a != check.
	if got := resolver.ClientIP(req); got != "10.0.0.2" {
		t.Errorf("ClientIP = %q, want 10.0.0.2: the XFF peer wins and the client-supplied X-Real-IP must not override it", got)
	}
}

func TestClientIP_EmptyXFFFallsBackToXRealIP(t *testing.T) {
	t.Parallel()

	res, err := NewClientIPResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	for _, xff := range []string{"", " , "} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.0.0.1:1234"
		req.Header.Set("X-Forwarded-For", xff)
		req.Header.Set("X-Real-IP", "203.0.113.9")
		if got := res.ClientIP(req); got != "203.0.113.9" {
			t.Errorf("XFF %q: ClientIP = %q, want 203.0.113.9", xff, got)
		}
	}
}
