package federation

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConsentFormActionCSP(t *testing.T) {
	tests := []struct {
		name        string
		redirectURI string
		want        string
	}{
		{
			name:        "https cross-origin redirect allowed alongside self",
			redirectURI: "https://peer.example.com/api/v1/bbs/federation/oauth/callback?foo=bar",
			want:        "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https://peer.example.com",
		},
		{
			name:        "http with explicit port allowed alongside self",
			redirectURI: "http://localhost:8090/callback",
			want:        "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' http://localhost:8090",
		},
		{
			name:        "IDN hostname converted to ASCII punycode preserving port",
			redirectURI: "https://bücher.example:8443/callback",
			want:        "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https://xn--bcher-kva.example:8443",
		},
		{
			name:        "IDN hostname without port converted to ASCII punycode",
			redirectURI: "https://bücher.example/callback",
			want:        "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https://xn--bcher-kva.example",
		},
		{
			name:        "IPv6 literal is omitted from CSP host-source",
			redirectURI: "http://[::1]:8090/callback",
			want:        "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'",
		},
		{
			name:        "IPv4 literal is allowed alongside self",
			redirectURI: "http://127.0.0.1:8090/callback",
			want:        "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' http://127.0.0.1:8090",
		},
		{
			name:        "non-http scheme falls back to self only",
			redirectURI: "javascript:alert(1)",
			want:        "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'",
		},
		{
			name:        "empty redirect URI falls back to self only",
			redirectURI: "",
			want:        "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := consentFormActionCSP(tc.redirectURI); got != tc.want {
				t.Fatalf("consentFormActionCSP(%q) = %q, want %q", tc.redirectURI, got, tc.want)
			}
		})
	}
}

func TestRedirectFromConsent_IPv6UsesSameOriginLinkPage(t *testing.T) {
	// DNS target uses standard 302 redirect.
	reqDNS := httptest.NewRequest(http.MethodPost, "/api/v1/bbs/federation/oauth/consent", nil)
	recDNS := httptest.NewRecorder()
	redirectFromConsent(recDNS, reqDNS, "https://peer.example.com/callback?code=abc&state=xyz")
	if recDNS.Code != http.StatusFound {
		t.Fatalf("expected 302 for DNS redirect, got %d", recDNS.Code)
	}
	if loc := recDNS.Header().Get("Location"); loc != "https://peer.example.com/callback?code=abc&state=xyz" {
		t.Fatalf("unexpected Location header: %q", loc)
	}

	// IPv6 target returns 200 OK same-origin handoff page with standard link.
	reqV6 := httptest.NewRequest(http.MethodPost, "/api/v1/bbs/federation/oauth/consent", nil)
	recV6 := httptest.NewRecorder()
	targetV6 := "http://[::1]:8090/callback?code=abc&state=xyz"
	redirectFromConsent(recV6, reqV6, targetV6)
	if recV6.Code != http.StatusOK {
		t.Fatalf("expected 200 OK handoff page for IPv6 redirect, got %d", recV6.Code)
	}
	if loc := recV6.Header().Get("Location"); loc != "" {
		t.Fatalf("expected no Location header for IPv6 handoff page, got %q", loc)
	}
	body := recV6.Body.String()
	if !strings.Contains(body, `href="http://[::1]:8090/callback?code=abc&amp;state=xyz"`) {
		t.Fatalf("expected handoff page to contain callback link, got %s", body)
	}
}
