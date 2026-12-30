package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erichester76/torqvoice-twilio-relay/internal/config"
	"github.com/erichester76/torqvoice-twilio-relay/internal/queue"
	"github.com/erichester76/torqvoice-twilio-relay/internal/sign"
)

func TestImmediateAckAndResignThenRetryUntilSuccess(t *testing.T) {
	const token = "twilio-auth-token"
	var hits atomic.Int32
	var lastSig atomic.Value
	var lastBody atomic.Value

	torq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		lastBody.Store(string(body))
		lastSig.Store(r.Header.Get("X-Twilio-Signature"))
		form, _ := sign.ParseForm(body)
		wantURL := "https://torqvoice.example.com" + r.URL.Path
		if r.URL.RawQuery != "" {
			wantURL += "?" + r.URL.RawQuery
		}
		if !sign.Valid(token, wantURL, form, r.Header.Get("X-Twilio-Signature")) {
			http.Error(w, "bad signature", http.StatusForbidden)
			return
		}
		if n <= 3 {
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(emptyTwiML))
	}))
	defer torq.Close()

	dir := t.TempDir()
	store, err := queue.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Config{
		ListenAddr:         "127.0.0.1:0",
		PublicBaseURL:      "https://relay.example.com",
		TorqVoiceBaseURL:   torq.URL,
		TorqVoicePublicURL: "https://torqvoice.example.com",
		TwilioAuthToken:    token,
		AdminToken:         "admin",
		DataDir:            dir,
		ForwardTimeout:     2 * time.Second,
		BackoffBase:        20 * time.Millisecond,
		BackoffMax:         50 * time.Millisecond,
		Workers:            2,
		ForwardVoice:       true,
		ForwardStatus:      true,
		MaxBodyBytes:       1 << 20,
	}
	srv, err := New(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(srv.Handler())
	defer relay.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.RunWorkers(ctx)

	form := url.Values{
		"From":       {"+15551230000"},
		"To":         {"+15550009999"},
		"Body":       {"Need an oil change"},
		"MessageSid": {"SMintegration1"},
	}
	path := "/api/webhooks/sms/twilio?org_secret=workshop"
	sig := sign.Signature(token, "https://relay.example.com"+path, form)

	start := time.Now()
	req, _ := http.NewRequest(http.MethodPost, relay.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Twilio-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("relay took too long to ack Twilio: %s", time.Since(start))
	}
	if resp.StatusCode != 200 {
		t.Fatalf("ack status %d body %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "<Response/>") {
		t.Fatalf("expected empty TwiML, got %s", body)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items, _ := store.List(queue.StatusDelivered, 10)
		if len(items) == 1 {
			if hits.Load() < 4 {
				t.Fatalf("expected at least 4 TorqVoice attempts, got %d", hits.Load())
			}
			if lastBody.Load().(string) != form.Encode() && !strings.Contains(lastBody.Load().(string), "Need+an+oil+change") {
				// form.Encode may reorder keys; body must still carry the text
				if !strings.Contains(lastBody.Load().(string), "oil") {
					t.Fatalf("forwarded body %q", lastBody.Load())
				}
			}
			if lastSig.Load().(string) == sig {
				t.Fatal("forwarded signature must be recomputed for the TorqVoice URL")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, _ := store.Stats(time.Now())
	t.Fatalf("item was not delivered; hits=%d stats=%+v", hits.Load(), st)
}

func TestDuplicateMessageSidIsNotQueuedTwice(t *testing.T) {
	const token = "twilio-auth-token"
	var hits atomic.Int32
	torq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer torq.Close()

	store, err := queue.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.Config{
		PublicBaseURL:      "https://relay.example.com",
		TorqVoiceBaseURL:   torq.URL,
		TorqVoicePublicURL: "https://torqvoice.example.com",
		TwilioAuthToken:    token,
		AdminToken:         "admin",
		ForwardTimeout:     time.Second,
		BackoffBase:        10 * time.Millisecond,
		BackoffMax:         20 * time.Millisecond,
		Workers:            1,
		ForwardVoice:       true,
		ForwardStatus:      true,
		MaxBodyBytes:       1 << 20,
	}
	srv, err := New(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(srv.Handler())
	defer relay.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.RunWorkers(ctx)

	form := url.Values{"From": {"+1555"}, "Body": {"hi"}, "MessageSid": {"SMdup"}}
	path := "/api/webhooks/sms/twilio"
	sig := sign.Signature(token, "https://relay.example.com"+path, form)
	post := func() {
		req, _ := http.NewRequest(http.MethodPost, relay.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Twilio-Signature", sig)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	post()
	post()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		items, _ := store.List("", 10)
		if len(items) == 1 && items[0].Status == queue.StatusDelivered {
			if hits.Load() != 1 {
				t.Fatalf("duplicate Twilio retry delivered %d times", hits.Load())
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("duplicate handling did not settle")
}

func TestInvalidSignatureRejectedBeforeQueue(t *testing.T) {
	store, err := queue.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.Config{
		PublicBaseURL:      "https://relay.example.com",
		TorqVoiceBaseURL:   "http://127.0.0.1:9",
		TorqVoicePublicURL: "https://torqvoice.example.com",
		TwilioAuthToken:    "token",
		AdminToken:         "admin",
		MaxBodyBytes:       1 << 20,
		Workers:            1,
	}
	srv, err := New(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(srv.Handler())
	defer relay.Close()

	req, _ := http.NewRequest(http.MethodPost, relay.URL+"/api/webhooks/sms/twilio", strings.NewReader("Body=hi"))
	req.Header.Set("X-Twilio-Signature", "nope")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d", resp.StatusCode)
	}
	items, _ := store.List("", 10)
	if len(items) != 0 {
		t.Fatal("invalid signature must not be queued")
	}
}

func TestVoiceReturnsStaticTwiMLWithoutWaiting(t *testing.T) {
	store, err := queue.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.Config{
		PublicBaseURL:      "https://relay.example.com",
		TorqVoiceBaseURL:   "http://127.0.0.1:9",
		TorqVoicePublicURL: "https://torqvoice.example.com",
		TwilioAuthToken:    "token",
		AdminToken:         "admin",
		ForwardTimeout:     time.Second,
		BackoffBase:        time.Second,
		BackoffMax:         time.Second,
		Workers:            1,
		ForwardVoice:       false,
		MaxBodyBytes:       1 << 20,
	}
	srv, err := New(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(srv.Handler())
	defer relay.Close()

	form := url.Values{"CallSid": {"CAaaa"}, "From": {"+1555"}, "CallStatus": {"ringing"}}
	path := "/api/webhooks/voice/twilio"
	sig := sign.Signature("token", "https://relay.example.com"+path, form)
	req, _ := http.NewRequest(http.MethodPost, relay.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Twilio-Signature", sig)
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("voice webhook waited on TorqVoice")
	}
	if resp.StatusCode != 200 || !strings.Contains(string(body), "<Record") {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
}

func TestSignatureUsesPublicBaseURLBehindProxy(t *testing.T) {
	store, err := queue.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.Config{
		PublicBaseURL:      "https://relay.example.com",
		TorqVoiceBaseURL:   "http://127.0.0.1:9",
		TorqVoicePublicURL: "https://torqvoice.example.com",
		TwilioAuthToken:    "token",
		AdminToken:         "admin",
		ForwardVoice:       false,
		ForwardStatus:      false,
		MaxBodyBytes:       1 << 20,
		Workers:            1,
	}
	srv, err := New(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(srv.Handler())
	defer relay.Close()

	form := url.Values{"From": {"+1555"}, "Body": {"hi"}, "MessageSid": {"SMproxy"}}
	path := "/api/webhooks/sms/twilio?org_secret=demo"
	publicSig := sign.Signature("token", "https://relay.example.com"+path, form)
	internalSig := sign.Signature("token", relay.URL+path, form)

	post := func(sig string) int {
		req, _ := http.NewRequest(http.MethodPost, relay.URL+path, strings.NewReader(form.Encode()))
		req.Host = "relay:8080"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Twilio-Signature", sig)
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "evil.example")
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if got := post(internalSig); got != http.StatusForbidden {
		t.Fatalf("signature over the internal proxy URL must fail, got %d", got)
	}
	if got := post(publicSig); got != http.StatusOK {
		t.Fatalf("signature over PUBLIC_BASE_URL must succeed behind a proxy, got %d", got)
	}
}
