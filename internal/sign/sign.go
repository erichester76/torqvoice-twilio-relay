// Package sign implements Twilio's webhook request signature.
//
// Default signing (account Auth Token) is HMAC-SHA1 over:
//  1. the full request URL Twilio was given, including the query string
//  2. for POST application/x-www-form-urlencoded bodies, every form field
//     sorted alphabetically by name, with name and value concatenated and
//     no delimiters
//
// The MAC is Base64-encoded and sent as X-Twilio-Signature.
// See https://www.twilio.com/docs/usage/security#validating-requests
package sign

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"net/url"
	"sort"
	"strings"
)

// Signature returns the Base64 HMAC-SHA1 Twilio puts in X-Twilio-Signature.
// params may be nil for GET requests, whose fields already sit on the URL.
func Signature(authToken, rawURL string, params url.Values) string {
	mac := hmac.New(sha1.New, []byte(authToken))
	mac.Write([]byte(payload(rawURL, params)))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// Valid reports whether signature matches the request. Comparison is
// constant-time on the decoded MAC bytes when both values decode, otherwise
// on the raw header strings.
func Valid(authToken, rawURL string, params url.Values, signature string) bool {
	if authToken == "" || signature == "" {
		return false
	}
	expected := Signature(authToken, rawURL, params)
	gotMAC, gotErr := base64.StdEncoding.DecodeString(signature)
	wantMAC, wantErr := base64.StdEncoding.DecodeString(expected)
	if gotErr == nil && wantErr == nil && len(gotMAC) == len(wantMAC) {
		return subtle.ConstantTimeCompare(gotMAC, wantMAC) == 1
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(signature)) == 1
}

func payload(rawURL string, params url.Values) string {
	var b strings.Builder
	b.Grow(len(rawURL) + 64*len(params))
	b.WriteString(rawURL)
	if len(params) == 0 {
		return b.String()
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		vals := append([]string(nil), params[k]...)
		// Twilio's documented algorithm sorts by parameter name. When a name
		// is repeated, TorqVoice (the delivery target) sorts the values too,
		// so re-signed requests match its verifier.
		sort.Strings(vals)
		for _, v := range vals {
			b.WriteString(k)
			b.WriteString(v)
		}
	}
	return b.String()
}

// ParseForm parses an application/x-www-form-urlencoded body without
// trimming values. Twilio signatures cover the exact field values.
func ParseForm(raw []byte) (url.Values, error) {
	return url.ParseQuery(string(raw))
}
