package claude

import "time"

// SignInExpiresAtMetadataKey holds when a Claude sign-in ends, as RFC 3339.
const SignInExpiresAtMetadataKey = "sign_in_expires_at"

const maxSignInSeconds = 10 * 365 * 24 * 60 * 60

// signInExpiresAt turns Anthropic's refresh_token_expires_in into a time, or ""
// when the answer has no usable value.
func signInExpiresAt(seconds any, now time.Time) string {
	value, ok := seconds.(float64)
	if !ok || value <= 0 || value > maxSignInSeconds {
		return ""
	}
	return now.Add(time.Duration(value) * time.Second).UTC().Format(time.RFC3339)
}

// EarlierSignInEnd returns the end date to keep after a refresh. Only a sign-in
// sets the date: a refresh may bring it forward, never extend or introduce it.
func EarlierSignInEnd(stored, renewed string) string {
	known, err := time.Parse(time.RFC3339, stored)
	if err != nil {
		return stored
	}
	if next, errNext := time.Parse(time.RFC3339, renewed); errNext == nil && next.Before(known) {
		return renewed
	}
	return stored
}
