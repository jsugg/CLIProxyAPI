package claude

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func signInAuth(t *testing.T, field string) *ClaudeAuth {
	t.Helper()
	return &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != TokenURL {
			return jsonResponse(req, `{}`), nil
		}
		return jsonResponse(req, fmt.Sprintf(`{"access_token":"access","refresh_token":"rotated","expires_in":28800%s}`, field)), nil
	})}}
}

func TestSignInEndIsKeptAndNeverBreaksATokenAnswer(t *testing.T) {
	month := 28 * 24 * time.Hour
	for name, test := range map[string]struct {
		field string
		known bool
	}{
		"seconds":  {fmt.Sprintf(`,"refresh_token_expires_in":%d`, int(month.Seconds())), true},
		"absent":   {"", false},
		"null":     {`,"refresh_token_expires_in":null`, false},
		"text":     {`,"refresh_token_expires_in":"soon"`, false},
		"object":   {`,"refresh_token_expires_in":{}`, false},
		"zero":     {`,"refresh_token_expires_in":0`, false},
		"too long": {`,"refresh_token_expires_in":1e300`, false},
	} {
		t.Run(name, func(t *testing.T) {
			auth := signInAuth(t, test.field)
			check := func(got string) {
				t.Helper()
				if !test.known {
					if got != "" {
						t.Fatalf("sign-in end = %q, want none", got)
					}
					return
				}
				end, err := time.Parse(time.RFC3339, got)
				if off := time.Until(end) - month; err != nil || off < -time.Minute || off > time.Minute {
					t.Fatalf("sign-in end = %q (%v), want about %v from now", got, err, month)
				}
			}
			bundle, err := auth.ExchangeCodeForTokens(t.Context(), "code", "state", &PKCECodes{CodeVerifier: "verifier"})
			if err != nil {
				t.Fatal(err)
			}
			check(auth.CreateTokenStorage(bundle).SignInExpiresAt)
			refreshed, err := auth.RefreshTokens(t.Context(), "refresh-"+name)
			if err != nil || refreshed.RefreshToken != "rotated" {
				t.Fatalf("refresh = %+v, %v", refreshed, err)
			}
			check(refreshed.SignInExpiresAt)
		})
	}
}

func TestRefreshNeverExtendsASignIn(t *testing.T) {
	const early, late = "2027-01-01T00:00:00Z", "2027-02-01T00:00:00Z"
	for _, test := range []struct{ stored, renewed, want string }{
		{early, late, early},
		{late, early, early},
		{early, "", early},
		{"", late, ""},
	} {
		storage := &ClaudeTokenStorage{SignInExpiresAt: test.stored}
		(&ClaudeAuth{}).UpdateTokenStorage(storage, &ClaudeTokenData{SignInExpiresAt: test.renewed})
		if storage.SignInExpiresAt != test.want {
			t.Errorf("stored %q, renewed %q: got %q, want %q", test.stored, test.renewed, storage.SignInExpiresAt, test.want)
		}
	}
}
