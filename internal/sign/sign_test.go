package sign

import (
	"net/url"
	"testing"
)

func TestTwilioDocsVector(t *testing.T) {
	// Worked example from https://www.twilio.com/docs/usage/security#validating-requests
	authToken := "12345"
	rawURL := "https://example.com/myapp.php?foo=1&bar=2"
	params := url.Values{
		"CallSid": {"CA1234567890ABCDE"},
		"Caller":  {"+14158675310"},
		"Digits":  {"1234"},
		"From":    {"+14158675310"},
		"To":      {"+18005551212"},
	}
	got := Signature(authToken, rawURL, params)
	want := "L/OH5YylLD5NRKLltdqwSvS0BnU="
	if got != want {
		t.Fatalf("signature = %q, want Twilio docs value %q", got, want)
	}
	if !Valid(authToken, rawURL, params, want) {
		t.Fatal("expected docs signature to validate")
	}
}

func TestRejectsTampering(t *testing.T) {
	token := "secret-token"
	rawURL := "https://relay.example.com/api/webhooks/sms/twilio?org_secret=abc"
	params := url.Values{"From": {"+15551212"}, "Body": {"hello"}, "MessageSid": {"SMxxx"}}
	sig := Signature(token, rawURL, params)

	if Valid(token, rawURL, url.Values{"From": {"+15551212"}, "Body": {"bye"}, "MessageSid": {"SMxxx"}}, sig) {
		t.Fatal("changed body must fail")
	}
	if Valid(token, rawURL+"&x=1", params, sig) {
		t.Fatal("changed URL must fail")
	}
	if Valid("other", rawURL, params, sig) {
		t.Fatal("wrong token must fail")
	}
	if Valid(token, rawURL, params, "") {
		t.Fatal("missing signature must fail")
	}
}

func TestResignChangesWithTargetURL(t *testing.T) {
	token := "secret-token"
	params := url.Values{"From": {"messenger:123"}, "Body": {"hi"}, "MessageSid": {"SMabc"}}
	relay := Signature(token, "https://relay.example.com/api/webhooks/sms/twilio?org_secret=s", params)
	app := Signature(token, "https://torqvoice.example.com/api/webhooks/sms/twilio?org_secret=s", params)
	if relay == app {
		t.Fatal("signature must change when the URL origin changes")
	}
	if !Valid(token, "https://torqvoice.example.com/api/webhooks/sms/twilio?org_secret=s", params, app) {
		t.Fatal("re-signed target URL must validate")
	}
	if Valid(token, "https://torqvoice.example.com/api/webhooks/sms/twilio?org_secret=s", params, relay) {
		t.Fatal("relay signature must not validate against the TorqVoice URL")
	}
}

func TestGETUsesURLOnly(t *testing.T) {
	token := "12345"
	rawURL := "https://example.com/voice?CallSid=CA1&From=%2B1555"
	sig := Signature(token, rawURL, nil)
	if !Valid(token, rawURL, nil, sig) {
		t.Fatal("GET signature should validate with nil params")
	}
	if Valid(token, rawURL, url.Values{"CallSid": {"CA1"}}, sig) {
		t.Fatal("GET signature must not also append query fields as POST params")
	}
}

func TestParseFormKeepsPlusAndSpaces(t *testing.T) {
	form, err := ParseForm([]byte("From=%2B15551212&Body=hello+there"))
	if err != nil {
		t.Fatal(err)
	}
	if form.Get("From") != "+15551212" {
		t.Fatalf("From = %q", form.Get("From"))
	}
	if form.Get("Body") != "hello there" {
		t.Fatalf("Body = %q", form.Get("Body"))
	}
}
