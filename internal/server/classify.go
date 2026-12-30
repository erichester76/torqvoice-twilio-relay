package server

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"
)

const emptyTwiML = `<?xml version="1.0" encoding="UTF-8"?><Response/>`

const defaultVoiceTwiML = `<?xml version="1.0" encoding="UTF-8"?>
<Response>
  <Say>Please leave a message after the tone.</Say>
  <Record maxLength="120" playBeep="true"/>
  <Say>Thank you. Goodbye.</Say>
</Response>
`

type routeKind int

const (
	kindUnknown routeKind = iota
	kindMessaging
	kindWhatsApp
	kindStatus
	kindVoice
)

func classifyPath(path string) routeKind {
	switch {
	case path == "/api/webhooks/sms/twilio":
		return kindMessaging
	case path == "/api/webhooks/sms/twilio/status":
		return kindStatus
	case strings.HasPrefix(path, "/api/webhooks/whatsapp/twilio/"):
		return kindWhatsApp
	case path == "/api/webhooks/voice/twilio" ||
		path == "/api/webhooks/voice/twilio/status" ||
		path == "/api/webhooks/voice/twilio/recording" ||
		path == "/api/webhooks/voice/twilio/fallback":
		return kindVoice
	default:
		return kindUnknown
	}
}

func isVoiceTwiMLPath(path string) bool {
	return path == "/api/webhooks/voice/twilio" || path == "/api/webhooks/voice/twilio/fallback"
}

func eventType(kind routeKind, path string, form url.Values) string {
	if form != nil {
		if v := first(form, "MessageStatus", "SmsStatus"); v != "" && first(form, "Body") == "" && first(form, "NumMedia") == "" {
			return "status:" + v
		}
		if v := first(form, "CallStatus"); v != "" && kind == kindVoice {
			if rec := first(form, "RecordingSid"); rec != "" {
				return "recording:" + rec + ":" + first(form, "RecordingStatus")
			}
			return "call:" + v
		}
		if rec := first(form, "RecordingSid"); rec != "" {
			return "recording:" + rec + ":" + first(form, "RecordingStatus")
		}
	}
	switch kind {
	case kindStatus:
		return "status"
	case kindVoice:
		return "voice:" + path
	default:
		return "inbound"
	}
}

func resourceSID(form url.Values) string {
	return first(form, "MessageSid", "SmsSid", "SmsMessageSid", "CallSid")
}

func idempotencyKey(method, path, query string, form url.Values, raw []byte, kind routeKind) string {
	sid := resourceSID(form)
	ev := eventType(kind, path, form)
	if sid != "" {
		return sid + "|" + ev + "|" + path
	}
	sum := sha256.Sum256([]byte(method + "\n" + path + "\n" + query + "\n" + string(raw)))
	return "hash:" + hex.EncodeToString(sum[:])
}

func conversationKey(form url.Values, path string) string {
	if form != nil {
		status := first(form, "MessageStatus", "SmsStatus")
		body := first(form, "Body")
		media := first(form, "NumMedia")
		if status != "" && body == "" && (media == "" || media == "0") {
			if sid := first(form, "MessageSid", "SmsSid"); sid != "" {
				return "msg:" + sid
			}
		}
		if from := first(form, "From"); from != "" {
			return "from:" + from
		}
		if call := first(form, "CallSid"); call != "" {
			return "call:" + call
		}
		if to := first(form, "To"); to != "" {
			return "to:" + to
		}
	}
	return "path:" + path
}

func first(form url.Values, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(form.Get(k)); v != "" {
			return v
		}
	}
	return ""
}

func signedURL(base, path, rawQuery string) string {
	u := strings.TrimRight(base, "/") + path
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	return u
}
