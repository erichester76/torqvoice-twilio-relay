package server

import (
	"net/url"
	"testing"
)

func TestIdempotencyIncludesEventType(t *testing.T) {
	form := url.Values{"MessageSid": {"SMabc"}, "From": {"+1555"}, "Body": {"hi"}}
	inbound := idempotencyKey("POST", "/api/webhooks/sms/twilio", "", form, nil, kindMessaging)

	statusForm := url.Values{"MessageSid": {"SMabc"}, "MessageStatus": {"delivered"}, "SmsStatus": {"delivered"}}
	delivered := idempotencyKey("POST", "/api/webhooks/sms/twilio/status", "", statusForm, nil, kindStatus)
	statusForm.Set("MessageStatus", "sent")
	statusForm.Set("SmsStatus", "sent")
	sent := idempotencyKey("POST", "/api/webhooks/sms/twilio/status", "", statusForm, nil, kindStatus)

	if inbound == delivered || delivered == sent {
		t.Fatalf("keys collided: inbound=%s delivered=%s sent=%s", inbound, delivered, sent)
	}
}

func TestConversationKeyUsesFrom(t *testing.T) {
	form := url.Values{"From": {"messenger:99"}, "Body": {"hi"}, "MessageSid": {"SM1"}}
	if got := conversationKey(form, "/api/webhooks/sms/twilio"); got != "from:messenger:99" {
		t.Fatalf("got %s", got)
	}
}
