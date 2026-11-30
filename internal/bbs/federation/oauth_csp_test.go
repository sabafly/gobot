package federation

import "testing"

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
