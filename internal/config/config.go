// Package config loads relay settings from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the full process configuration.
type Config struct {
	ListenAddr string

	// PublicBaseURL is the origin Twilio calls, e.g. https://relay.example.com.
	// Signature checks use this origin plus the request path and query.
	PublicBaseURL string

	// TorqVoiceBaseURL is where the relay POSTs, e.g. http://127.0.0.1:3000
	// or https://torqvoice.example.com.
	TorqVoiceBaseURL string

	// TorqVoicePublicURL is TorqVoice's NEXT_PUBLIC_APP_URL. TorqVoice
	// rebuilds the signed URL from this origin, so re-signing must use it
	// even when TorqVoiceBaseURL is an internal address.
	TorqVoicePublicURL string

	TwilioAuthToken string
	AdminToken      string
	DataDir         string

	ForwardTimeout time.Duration
	BackoffBase    time.Duration
	BackoffMax     time.Duration
	Workers        int

	AlertWebhookURL string
	AlertAfter      time.Duration

	VoiceTwiMLFile string
	// ForwardVoice queues inbound voice / recording webhooks for TorqVoice.
	// TorqVoice currently has no voice routes, so those items stay pending
	// until a handler exists or an operator purges them.
	ForwardVoice bool
	// ForwardStatus queues SMS/Messenger status callbacks. TorqVoice's SMS
	// webhook ignores status-only payloads today.
	ForwardStatus bool

	DedupRetention time.Duration
	MaxBodyBytes   int64
}

func Load() (Config, error) {
	c := Config{
		ListenAddr:         env("LISTEN_ADDR", "0.0.0.0:8080"),
		PublicBaseURL:      strings.TrimRight(os.Getenv("PUBLIC_BASE_URL"), "/"),
		TorqVoiceBaseURL:   strings.TrimRight(os.Getenv("TORQVOICE_BASE_URL"), "/"),
		TorqVoicePublicURL: strings.TrimRight(env("TORQVOICE_PUBLIC_URL", os.Getenv("TORQVOICE_BASE_URL")), "/"),
		TwilioAuthToken:    os.Getenv("TWILIO_AUTH_TOKEN"),
		AdminToken:         os.Getenv("ADMIN_TOKEN"),
		DataDir:            env("DATA_DIR", "./data"),
		ForwardTimeout:     duration("FORWARD_TIMEOUT", 15*time.Second),
		BackoffBase:        duration("BACKOFF_BASE", time.Second),
		BackoffMax:         duration("BACKOFF_MAX", 5*time.Minute),
		Workers:            integer("WORKERS", 4),
		AlertWebhookURL:    os.Getenv("ALERT_WEBHOOK_URL"),
		AlertAfter:         duration("ALERT_AFTER", 15*time.Minute),
		VoiceTwiMLFile:     os.Getenv("VOICE_TWIML_FILE"),
		ForwardVoice:       boolean("FORWARD_VOICE", true),
		ForwardStatus:      boolean("FORWARD_STATUS", true),
		DedupRetention:     duration("DEDUP_RETENTION", 7*24*time.Hour),
		MaxBodyBytes:       int64(integer("MAX_BODY_BYTES", 1<<20)),
	}
	if c.PublicBaseURL == "" {
		return c, fmt.Errorf("PUBLIC_BASE_URL is required")
	}
	if c.TorqVoiceBaseURL == "" {
		return c, fmt.Errorf("TORQVOICE_BASE_URL is required")
	}
	if c.TorqVoicePublicURL == "" {
		return c, fmt.Errorf("TORQVOICE_PUBLIC_URL is required")
	}
	if c.TwilioAuthToken == "" {
		return c, fmt.Errorf("TWILIO_AUTH_TOKEN is required")
	}
	if c.AdminToken == "" {
		return c, fmt.Errorf("ADMIN_TOKEN is required")
	}
	if c.Workers < 1 {
		c.Workers = 1
	}
	return c, nil
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func duration(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fallback
	}
	return d
}

func integer(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func boolean(key string, fallback bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if v == "" {
		return fallback
	}
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
