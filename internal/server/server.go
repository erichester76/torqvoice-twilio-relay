package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/erichester76/torqvoice-twilio-relay/internal/backoff"
	"github.com/erichester76/torqvoice-twilio-relay/internal/config"
	"github.com/erichester76/torqvoice-twilio-relay/internal/queue"
	"github.com/erichester76/torqvoice-twilio-relay/internal/sign"
)

// Server is the webhook relay HTTP service.
type Server struct {
	cfg     config.Config
	store   *queue.Store
	log     *slog.Logger
	client  *http.Client
	voice   []byte
	rng     *rand.Rand
	rngMu   sync.Mutex
	wake    chan struct{}
	started time.Time
}

func New(cfg config.Config, store *queue.Store, log *slog.Logger) (*Server, error) {
	voice := []byte(defaultVoiceTwiML)
	if cfg.VoiceTwiMLFile != "" {
		b, err := os.ReadFile(cfg.VoiceTwiMLFile)
		if err != nil {
			return nil, fmt.Errorf("read VOICE_TWIML_FILE: %w", err)
		}
		voice = b
	}
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		cfg:   cfg,
		store: store,
		log:   log,
		client: &http.Client{
			Timeout: cfg.ForwardTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		voice:   voice,
		rng:     rand.New(rand.NewSource(time.Now().UnixNano())),
		wake:    make(chan struct{}, 1),
		started: time.Now().UTC(),
	}, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleHealth)
	mux.HandleFunc("GET /admin/stats", s.admin(s.handleStats))
	mux.HandleFunc("GET /admin/items", s.admin(s.handleList))
	mux.HandleFunc("POST /admin/items/{id}/retry", s.admin(s.handleRetry))
	mux.HandleFunc("POST /admin/items/{id}/purge", s.admin(s.handlePurge))
	mux.HandleFunc("/", s.handleWebhook)
	return mux
}

func (s *Server) RunWorkers(ctx context.Context) {
	var wg sync.WaitGroup
	for i := 0; i < s.cfg.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.worker(ctx)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.maintain(ctx)
	}()
	wg.Wait()
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	st, err := s.store.Stats(time.Now().UTC())
	if err != nil {
		http.Error(w, "unhealthy", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"uptime":  time.Since(s.started).String(),
		"pending": st.Pending + st.Delivering,
	})
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	kind := classifyPath(r.URL.Path)
	if kind == kindUnknown {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}

	form := url.Values{}
	if r.Method == http.MethodPost && len(raw) > 0 {
		parsed, err := sign.ParseForm(raw)
		if err != nil {
			http.Error(w, "invalid form body", http.StatusBadRequest)
			return
		}
		form = parsed
	} else if r.Method == http.MethodGet {
		form = r.URL.Query()
	}

	// Twilio signed the public HTTPS URL configured in the console. Behind
	// Traefik the process sees http://<container>:8080, so never rebuild the
	// signed URL from r.Host, r.TLS, or X-Forwarded-* headers.
	publicURL := signedURL(s.cfg.PublicBaseURL, r.URL.Path, r.URL.RawQuery)
	sig := r.Header.Get("X-Twilio-Signature")
	params := form
	if r.Method == http.MethodGet {
		// GET signatures cover the URL (query included) and no extra POST fields.
		params = nil
	}
	if !sign.Valid(s.cfg.TwilioAuthToken, publicURL, params, sig) {
		s.log.Warn("invalid twilio signature", "path", r.URL.Path, "method", r.Method)
		http.Error(w, "invalid signature", http.StatusForbidden)
		return
	}

	forward := true
	switch kind {
	case kindVoice:
		forward = s.cfg.ForwardVoice
	case kindStatus:
		forward = s.cfg.ForwardStatus
	}

	headers := map[string]string{}
	for _, h := range []string{"Content-Type", "X-Twilio-Signature", "I-Twilio-Idempotency-Token", "User-Agent"} {
		if v := r.Header.Get(h); v != "" {
			headers[h] = v
		}
	}
	headerJSON, _ := json.Marshal(headers)

	item := queue.Item{
		IdempotencyKey:  idempotencyKey(r.Method, r.URL.Path, r.URL.RawQuery, form, raw, kind),
		Method:          r.Method,
		Path:            r.URL.Path,
		Query:           r.URL.RawQuery,
		HeadersJSON:     string(headerJSON),
		Body:            raw,
		ContentType:     r.Header.Get("Content-Type"),
		ReceivedAt:      time.Now().UTC(),
		ConversationKey: conversationKey(form, r.URL.Path),
		Forward:         forward,
	}
	stored, inserted, err := s.store.Enqueue(item)
	if err != nil {
		s.log.Error("persist webhook failed", "err", err, "path", r.URL.Path)
		http.Error(w, "persist failed", http.StatusInternalServerError)
		return
	}
	if inserted {
		s.log.Info("queued webhook",
			"id", stored.ID,
			"path", stored.Path,
			"key", stored.IdempotencyKey,
			"conversation", stored.ConversationKey,
			"forward", stored.Forward,
		)
		s.kick()
	} else {
		s.log.Info("duplicate webhook ignored", "id", stored.ID, "key", stored.IdempotencyKey, "status", stored.Status)
	}

	s.respondTwilio(w, kind, r.URL.Path)
}

func (s *Server) respondTwilio(w http.ResponseWriter, kind routeKind, path string) {
	if kind == kindVoice && isVoiceTwiMLPath(path) {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(s.voice)
		return
	}
	if kind == kindVoice || kind == kindStatus {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
		return
	}
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(emptyTwiML))
}

func (s *Server) worker(ctx context.Context) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
		for {
			if ctx.Err() != nil {
				return
			}
			item, err := s.store.Claim(time.Now().UTC())
			if err == sql.ErrNoRows {
				break
			}
			if err != nil {
				s.log.Error("claim failed", "err", err)
				break
			}
			s.deliver(ctx, item)
		}
	}
}

func (s *Server) deliver(ctx context.Context, item queue.Item) {
	target := s.cfg.TorqVoiceBaseURL + item.Path
	if item.Query != "" {
		target += "?" + item.Query
	}
	var body io.Reader
	if item.Method != http.MethodGet {
		body = bytes.NewReader(item.Body)
	}
	req, err := http.NewRequestWithContext(ctx, item.Method, target, body)
	if err != nil {
		s.retry(item, 0, err.Error())
		return
	}
	if item.ContentType != "" {
		req.Header.Set("Content-Type", item.ContentType)
	} else if item.Method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	form := url.Values{}
	if item.Method == http.MethodPost && len(item.Body) > 0 {
		form, _ = sign.ParseForm(item.Body)
	}
	signURL := signedURL(s.cfg.TorqVoicePublicURL, item.Path, item.Query)
	params := form
	if item.Method == http.MethodGet {
		params = nil
	}
	req.Header.Set("X-Twilio-Signature", sign.Signature(s.cfg.TwilioAuthToken, signURL, params))
	req.Header.Set("X-Relay-Queue-Id", strconv.FormatInt(item.ID, 10))
	req.Header.Set("X-Relay-Idempotency-Key", item.IdempotencyKey)

	resp, err := s.client.Do(req)
	if err != nil {
		s.retry(item, 0, err.Error())
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := s.store.MarkDelivered(item.ID, resp.StatusCode, time.Now().UTC()); err != nil {
			s.log.Error("mark delivered failed", "id", item.ID, "err", err)
			return
		}
		s.log.Info("delivered webhook", "id", item.ID, "path", item.Path, "status", resp.StatusCode, "attempts", item.Attempts+1)
		return
	}
	s.retry(item, resp.StatusCode, fmt.Sprintf("torqvoice HTTP %d", resp.StatusCode))
}

func (s *Server) retry(item queue.Item, statusCode int, lastError string) {
	attempt := item.Attempts + 1
	s.rngMu.Lock()
	delay := backoff.Delay(attempt, s.cfg.BackoffBase, s.cfg.BackoffMax, s.rng)
	s.rngMu.Unlock()
	next := time.Now().UTC().Add(delay)
	if err := s.store.MarkRetry(item.ID, statusCode, lastError, next); err != nil {
		s.log.Error("mark retry failed", "id", item.ID, "err", err)
		return
	}
	s.log.Warn("delivery failed, will retry",
		"id", item.ID,
		"path", item.Path,
		"attempt", attempt,
		"status", statusCode,
		"error", lastError,
		"next_attempt_at", next,
		"delay", delay.String(),
	)
}

func (s *Server) maintain(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.alert()
			if s.cfg.DedupRetention > 0 {
				if n, err := s.store.ExpireDedup(time.Now().UTC().Add(-s.cfg.DedupRetention)); err != nil {
					s.log.Error("dedup expiry failed", "err", err)
				} else if n > 0 {
					s.log.Info("expired delivered dedup rows", "count", n)
				}
			}
		}
	}
}

func (s *Server) alert() {
	if s.cfg.AlertWebhookURL == "" || s.cfg.AlertAfter <= 0 {
		return
	}
	cutoff := time.Now().UTC().Add(-s.cfg.AlertAfter)
	items, err := s.store.DueAlerts(cutoff)
	if err != nil {
		s.log.Error("alert scan failed", "err", err)
		return
	}
	for _, it := range items {
		payload, _ := json.Marshal(map[string]any{
			"event":            "webhook_pending",
			"id":               it.ID,
			"path":             it.Path,
			"idempotency_key":  it.IdempotencyKey,
			"attempts":         it.Attempts,
			"received_at":      it.ReceivedAt,
			"age_seconds":      time.Since(it.ReceivedAt).Seconds(),
			"last_error":       it.LastError,
			"last_status_code": it.LastStatusCode,
			"status":           it.Status,
		})
		req, err := http.NewRequest(http.MethodPost, s.cfg.AlertWebhookURL, bytes.NewReader(payload))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.client.Do(req)
		if err != nil {
			s.log.Error("alert webhook failed", "id", it.ID, "err", err)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			_ = s.store.MarkAlerted(it.ID, time.Now().UTC())
			s.log.Info("alert sent", "id", it.ID)
		}
	}
}

func (s *Server) kick() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.AdminToken)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	st, err := s.store.Stats(time.Now().UTC())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.store.List(r.URL.Query().Get("status"), limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]queue.PublicItem, 0, len(items))
	for _, it := range items {
		out = append(out, it.Public())
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (s *Server) handleRetry(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	if err := s.store.RetryNow(id); err != nil {
		if queue.ErrNotFound(err) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.kick()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func (s *Server) handlePurge(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	if err := s.store.Purge(id); err != nil {
		if queue.ErrNotFound(err) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
