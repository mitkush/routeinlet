package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const siwcConfirmation = "PERSONAL ACCOUNT: SAVED APP CREDIT USE IS OFF"
const siwcCatalogTimeout = 30 * time.Second
const siwcDefaultIdleTimeout = 2 * time.Minute
const siwcWriteTimeout = 30 * time.Second
const siwcDefaultConcurrency = 4

// Upstream activity is not forwarded during the first seconds of a request,
// so an error that arrives before any text (such as a plan limit) can still
// use a real HTTP status instead of an in-stream error after a 200.
const siwcDefaultActivityHold = 5 * time.Second
const siwcLimit = 256 * 1024
const siwcEventLimit = 32 * 1024

type siwcCredential struct {
	Schema      int    `json:"schema"`
	Kind        string `json:"kind"`
	Issuer      string `json:"issuer"`
	Subject     string `json:"subject"`
	ClientID    string `json:"client_id"`
	AccessToken string `json:"access_token"`
	// RefreshToken rotates on every refresh; see siwc_refresh.go.
	RefreshToken      string     `json:"refresh_token"`
	Scopes            []string   `json:"scopes"`
	ExpiresAt         time.Time  `json:"expires_at"`
	EarliestRefreshAt *time.Time `json:"earliest_refresh_at"`
}

func (c siwcCredential) hasScopes() bool {
	scopes := map[string]bool{}
	for _, s := range c.Scopes {
		scopes[s] = true
	}
	return scopes["resource.invoke"] && scopes["chatgpt.tokens.use.direct"]
}

func (c siwcCredential) usable(now time.Time) string {
	if !now.Before(c.ExpiresAt) {
		return "access_token_expired"
	}
	if !now.Add(siwcCatalogTimeout + time.Minute).Before(c.ExpiresAt) {
		return "access_token_expiring"
	}
	return ""
}

func loadSIWC(profile string) (siwcCredential, error) {
	var c siwcCredential
	fail := func() (siwcCredential, error) { return c, errors.New("private_standalone_profile_required") }
	if !privateSIWCDir(profile) || !privateSIWCDir(filepath.Join(profile, "auth")) {
		return fail()
	}
	marker, err := readSIWCFile(filepath.Join(profile, ".routeinlet-standalone-siwc"))
	if err != nil || string(marker) != "routeinlet-standalone-siwc-v1\n" {
		return fail()
	}
	body, err := readSIWCFile(filepath.Join(profile, "auth", "registration.credential"))
	if err != nil {
		return fail()
	}
	dup, err := duplicateKey(body)
	if err != nil || dup != "" || json.Unmarshal(body, &c) != nil {
		return fail()
	}
	printable := func(s string) bool {
		if s == "" {
			return false
		}
		for _, b := range []byte(s) {
			if b < 33 || b > 126 {
				return false
			}
		}
		return true
	}
	if c.Schema != 1 || c.Kind != "routeinlet_standalone_siwc_qualification" && c.Kind != siwcLoginKind || c.Issuer != "https://auth.openai.com" || !printable(c.Subject) || !printable(c.ClientID) || !printable(c.AccessToken) || c.ClientID == "dynamic_agent_client" {
		return fail()
	}
	if c.RefreshToken != "" && !printable(c.RefreshToken) {
		return fail()
	}
	if !c.hasScopes() {
		return c, errors.New("scope_missing")
	}
	// Expiry is not checked here: an expired access token can still be refreshed.
	return c, nil
}

// A session serves concurrent requests with one owner-confirmed login. The
// access token is refreshed near expiry (siwc_refresh.go); refreshes are
// serialized. Requests beyond the concurrency limit are rejected, not queued.
type siwcSession struct {
	mu           sync.Mutex
	credential   siwcCredential
	loginState   string // terminal code such as siwc_signin_required
	forceRefresh bool   // set after the provider rejects the access token
	catalogModel string
	refreshMu    sync.Mutex
	profile      string // "" disables refresh (offline tests)
	client       *http.Client
	idleTimeout  time.Duration
	activityHold time.Duration // 0 means siwcDefaultActivityHold
	slots        chan struct{}
}

func newSIWCSession(profile string, c siwcCredential, concurrency int, idle time.Duration) *siwcSession {
	return &siwcSession{credential: c, profile: profile, client: newSIWCClient(), idleTimeout: idle, slots: make(chan struct{}, concurrency)}
}

func newSIWCClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy: nil, DisableCompression: true, DisableKeepAlives: true,
		ForceAttemptHTTP2: false, TLSHandshakeTimeout: 10 * time.Second,
		DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (s *siwcSession) admit() (func(), string) {
	select {
	case s.slots <- struct{}{}:
		return func() { <-s.slots }, ""
	default:
		return nil, "siwc_concurrency_limit"
	}
}

func (s *siwcSession) token() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.credential.AccessToken
}

func (s *siwcSession) rejectToken() {
	s.mu.Lock()
	s.forceRefresh = true
	s.mu.Unlock()
}

func (s *siwcSession) request(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	// Construct requests internally. There is no configurable upstream URL,
	// API key, proxy, redirect, replay or alternate credential path.
	req, err := http.NewRequestWithContext(ctx, method, "https://api.openai.com"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token())
	req.Header.Set("Accept-Encoding", "identity")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
	}
	// Disable automatic replay even if a future transport enables connection reuse.
	req.GetBody = nil
	return s.client.Do(req)
}

func (s *siwcSession) catalog(ctx context.Context, model string) string {
	s.mu.Lock()
	cached := s.catalogModel == model
	s.mu.Unlock()
	if cached {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, siwcCatalogTimeout)
	defer cancel()
	res, err := s.request(ctx, "GET", "/v1/models", nil)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "catalog_timeout"
		}
		return "catalog_transport_error"
	}
	defer res.Body.Close()
	if res.StatusCode == 401 {
		s.rejectToken()
		return "siwc_login_rejected"
	}
	if res.StatusCode != 200 {
		return "catalog_rejected"
	}
	const limit = 4 * 1024 * 1024
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if len(b) > limit {
		return "catalog_too_large"
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "catalog_timeout"
		}
		return "catalog_transport_error"
	}
	var cat struct {
		Models []struct {
			Slug       string `json:"slug"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if json.Unmarshal(b, &cat) != nil || cat.Models == nil {
		return "catalog_format_invalid"
	}
	for _, m := range cat.Models {
		if m.Slug == model && m.Visibility == "list" {
			s.mu.Lock()
			s.catalogModel = model
			s.mu.Unlock()
			return ""
		}
	}
	return "model_unavailable"
}

func siwcPayload(body []byte) []byte {
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &req) // gateway validation has already checked all fields
	for i := range req.Messages {
		if req.Messages[i].Role == "system" {
			req.Messages[i].Role = "developer"
		}
	}
	b, _ := json.Marshal(map[string]any{"model": req.Model, "input": req.Messages, "stream": true, "store": false})
	return b
}

func (g gateway) serveSIWC(w http.ResponseWriter, r *http.Request, body []byte) {
	s := g.siwc
	release, code := s.admit()
	if code != "" {
		problem(w, siwcStatus(code), code, "")
		return
	}
	defer release()
	w.Header().Set("Gateway-Funding-Evidence", "documented_credit_block_owner_confirmed")
	// Billing-Source stays unknown: an owner assertion is not request attribution.
	ctx := r.Context()
	if code := s.ensureFresh(); code != "" {
		problem(w, siwcStatus(code), code, "")
		return
	}
	if code := s.catalog(ctx, g.model); code != "" {
		status := 502
		if code == "siwc_login_rejected" {
			status = 401
		}
		problem(w, status, code, "")
		return
	}
	if ctx.Err() != nil {
		problem(w, 499, "request_cancelled", "")
		return
	}
	// Re-check after the catalog: a token must not expire just before dispatch.
	if code := s.ensureFresh(); code != "" {
		problem(w, siwcStatus(code), code, "")
		return
	}
	idle := s.idleTimeout
	if idle == 0 {
		idle = siwcDefaultIdleTimeout
	}
	watch := newSIWCIdle(ctx, idle)
	defer watch.stop()
	res, err := s.request(watch.ctx, "POST", "/v1/responses", siwcPayload(body))
	if err != nil {
		problem(w, 502, watch.reason("siwc_transport_error"), "")
		return
	}
	defer res.Body.Close()
	watch.touch()
	if res.StatusCode != 200 {
		code, status := siwcUpstreamError(res)
		if status == 401 {
			// No retry of this request; the next one refreshes first.
			s.rejectToken()
		}
		siwcRetryAfter(w, res)
		problem(w, status, code, "")
		return
	}
	started, roleSent := false, false
	control := http.NewResponseController(w)
	write := func(b []byte) error {
		if err := control.SetWriteDeadline(time.Now().Add(siwcWriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			started = true
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
		return control.Flush()
	}
	send := func(delta map[string]string, finish any) error {
		if !roleSent {
			delta["role"] = "assistant"
			roleSent = true
		}
		chunk := map[string]any{"id": "chatcmpl-" + w.Header().Get("Gateway-Request-Id"), "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": g.model, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		b, _ := json.Marshal(chunk)
		return write(append(append([]byte("data: "), b...), '\n', '\n'))
	}
	hold := s.activityHold
	if hold == 0 {
		hold = siwcDefaultActivityHold
	}
	dispatched := time.Now()
	activity := func() error {
		// Silence is still measured on every read; this only delays telling
		// the client, keeping the HTTP status open for early errors.
		if !started && time.Since(dispatched) < hold {
			return nil
		}
		return write([]byte(": upstream activity\n\n"))
	}
	code = translateSIWCProgress(&siwcIdleReader{reader: res.Body, watch: watch}, func(text string) error { return send(map[string]string{"content": text}, nil) }, activity)
	// Once parsing ends, no watchdog is needed during final downstream writes.
	code = watch.reason(code)
	watch.stop()
	if code != "" {
		if !started {
			problem(w, siwcCodeStatus(code), code, "")
			return
		}
		// Explicit fixed error and no [DONE] / normal finish after partial output.
		b, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code}})
		_ = write(append(append([]byte("data: "), b...), '\n', '\n'))
		return
	}
	if send(map[string]string{}, "stop") != nil {
		return
	}
	_ = write([]byte("data: [DONE]\n\n"))
}

// Parse actual SSE framing even when Content-Type is absent (observed live).
// A bounded reader caps the complete response and each event, including comments.
// Only a validated completed event after text can emit a normal stop.
// SSE permits CR, LF and CRLF line endings, including split reads.
func siwcLines(data []byte, atEOF bool) (int, []byte, error) {
	for i, b := range data {
		if b == '\n' {
			return i + 1, data[:i], nil
		}
		if b == '\r' {
			if i+1 == len(data) && !atEOF {
				return 0, nil, nil
			}
			n := i + 1
			if n < len(data) && data[n] == '\n' {
				n++
			}
			return n, data[:i], nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// siwcStreamError maps a documented plan-usage code from an in-stream error
// event (top-level code, error object or response.error) to a fixed code.
func siwcStreamError(raws ...json.RawMessage) string {
	for _, raw := range raws {
		var code string
		if json.Unmarshal(raw, &code) != nil {
			var obj struct {
				Code string `json:"code"`
			}
			_ = json.Unmarshal(raw, &obj)
			code = obj.Code
		}
		if mapped, ok := siwcPlanCodes[code]; ok {
			return mapped.code
		}
	}
	return "response_failed"
}

func translateSIWC(reader io.Reader, emit func(string) error) string {
	return translateSIWCProgress(reader, emit, func() error { return nil })
}

func translateSIWCProgress(reader io.Reader, emit func(string) error, activity func() error) string {
	limited := &io.LimitedReader{R: reader, N: siwcLimit + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 1024), siwcEventLimit+1)
	scanner.Split(siwcLines)
	var data []string
	size := 0
	textSeen := false
	for scanner.Scan() {
		if limited.N <= 0 {
			return "response_limit_reached"
		}
		line := scanner.Text()
		size += len(line) + 1
		if size > siwcEventLimit {
			return "response_limit_reached"
		}
		if line != "" {
			if strings.HasPrefix(line, ":") {
				if activity() != nil {
					return "downstream_interrupted"
				}
			}
			if strings.HasPrefix(line, "data:") {
				data = append(data, strings.TrimPrefix(line[5:], " "))
			} else if !(strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") || strings.HasPrefix(line, "retry:")) {
				return "stream_invalid"
			}
			continue
		}
		size = 0
		if len(data) == 0 {
			continue
		}
		raw := []byte(strings.Join(data, "\n"))
		data = nil
		var e struct {
			Type     string          `json:"type"`
			Delta    *string         `json:"delta"`
			Code     json.RawMessage `json:"code"`
			Error    json.RawMessage `json:"error"`
			Response struct {
				Status string          `json:"status"`
				Error  json.RawMessage `json:"error"`
			} `json:"response"`
		}
		dup, err := duplicateKey(raw)
		if err != nil || dup != "" || json.Unmarshal(raw, &e) != nil || e.Type == "" {
			return "stream_invalid"
		}
		switch e.Type {
		case "error", "response.failed":
			return siwcStreamError(e.Code, e.Error, e.Response.Error)
		case "response.refusal.delta", "response.refusal.done":
			return "response_refused"
		case "response.incomplete":
			return "response_incomplete"
		case "response.output_text.delta":
			if e.Delta == nil {
				return "stream_invalid"
			}
			if *e.Delta != "" {
				textSeen = true
				if emit(*e.Delta) != nil {
					return "downstream_interrupted"
				}
			}
		case "response.completed":
			if !textSeen || e.Response.Status != "completed" {
				return "completion_invalid"
			}
			return ""
		default:
			// No metadata or reasoning content is exposed; the comment keeps
			// downstream idle timers aware of validated upstream activity.
			if activity() != nil {
				return "downstream_interrupted"
			}
		}
	}
	if limited.N <= 0 {
		return "response_limit_reached"
	}
	if scanner.Err() != nil {
		return "stream_read_error"
	}
	return "stream_incomplete"
}

func startSIWC(profile string) error {
	idle, err := siwcIdleSetting(os.Getenv("ROUTEINLET_SIWC_IDLE_SECONDS"))
	if err != nil {
		return err
	}
	concurrency, err := siwcConcurrencySetting(os.Getenv("ROUTEINLET_SIWC_MAX_CONCURRENT"))
	if err != nil {
		return err
	}
	model, key := os.Getenv("ROUTEINLET_MODEL"), os.Getenv("ROUTEINLET_KEY")
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`).MatchString(model) || len(key) < 32 {
		return errors.New("set ROUTEINLET_MODEL and ROUTEINLET_KEY (at least 32 characters)")
	}
	c, err := loadSIWC(profile)
	if err != nil {
		return err
	}
	// Reserve the dedicated port before asking for confirmation. Check for a
	// wildcard listener too: reusable binds can otherwise overlap on macOS.
	if conn, err := net.DialTimeout("tcp4", "127.0.0.1:8788", time.Second); err == nil {
		conn.Close()
		return errors.New("siwc_port_unavailable")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:8788")
	if err != nil {
		return errors.New("siwc_port_unavailable")
	}
	defer listener.Close()
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return errors.New("interactive_terminal_required")
	}
	defer tty.Close()
	fmt.Fprintln(tty, "Reload Settings > Usage on the SAME personal ChatGPT account as this profile. Verify the saved app credit-use switch is OFF. Stop if account selection is uncertain or this is a workspace account.\nThe gateway then runs until you stop it, refreshing this login automatically. No retries or paid fallback. Keep the switch OFF; stop the gateway before changing it and confirm again on restart.\nType exactly: "+siwcConfirmation)
	begun := time.Now()
	line, err := bufio.NewReader(io.LimitReader(tty, 256)).ReadString('\n')
	if err != nil || strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r") != siwcConfirmation || time.Since(begun) > 5*time.Minute {
		return errors.New("funding_unverified")
	}
	s := newSIWCSession(profile, c, concurrency, idle)
	if state := s.savedLoginState(); state != "" {
		return errors.New(state)
	}
	// An expired access token is refreshed here instead of failing startup.
	if code := s.ensureFresh(); code != "" {
		return errors.New(code)
	}
	g := gateway{model: model, key: key, siwc: s}
	srv := &http.Server{Handler: g, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second}
	fmt.Fprintf(tty, "SIWC gateway on 127.0.0.1:8788; up to %d requests at once; login refreshes automatically; billing attribution unknown. Ctrl-C stops it after active answers finish.\n", concurrency)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = serveSIWCUntil(ctx, srv, listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// serveSIWCUntil stops accepting new connections when ctx ends, then waits for
// active answers to finish before returning.
func serveSIWCUntil(ctx context.Context, srv *http.Server, listener net.Listener) error {
	stop, drained := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(drained)
		select {
		case <-ctx.Done():
			_ = srv.Shutdown(context.Background())
		case <-stop:
		}
	}()
	err := srv.Serve(listener)
	close(stop)
	<-drained // Serve returns before Shutdown has finished draining.
	return err
}

func siwcConcurrencySetting(raw string) (int, error) {
	if raw == "" {
		return siwcDefaultConcurrency, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 32 {
		return 0, errors.New("ROUTEINLET_SIWC_MAX_CONCURRENT must be 1..32")
	}
	return n, nil
}

func siwcIdleSetting(raw string) (time.Duration, error) {
	if raw == "" {
		return siwcDefaultIdleTimeout, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 1800 {
		return 0, errors.New("ROUTEINLET_SIWC_IDLE_SECONDS must be 1..1800")
	}
	return time.Duration(n) * time.Second, nil
}

var errSIWCIdle = errors.New("idle_timeout")

// Read progress (including SSE comments) resets silence, not total lifetime.
// A mutex prevents a timer already firing from cancelling a newer read window.
type siwcIdle struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	mu       sync.Mutex
	timer    *time.Timer
	last     time.Time
	duration time.Duration
	stopped  bool
}

func newSIWCIdle(parent context.Context, duration time.Duration) *siwcIdle {
	ctx, cancel := context.WithCancelCause(parent)
	w := &siwcIdle{ctx: ctx, cancel: cancel, last: time.Now(), duration: duration}
	w.timer = time.AfterFunc(duration, w.expire)
	return w
}
func (w *siwcIdle) expire() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	left := w.duration - time.Since(w.last)
	if left > 0 {
		w.timer.Reset(left)
		return
	}
	w.stopped = true
	w.cancel(errSIWCIdle)
}
func (w *siwcIdle) touch() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopped {
		w.last = time.Now()
		w.timer.Reset(w.duration)
	}
}
func (w *siwcIdle) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	w.timer.Stop()
	w.cancel(context.Canceled)
}
func (w *siwcIdle) reason(fallback string) string {
	if errors.Is(context.Cause(w.ctx), errSIWCIdle) {
		return "idle_timeout"
	}
	if w.ctx.Err() != nil {
		return "request_cancelled"
	}
	return fallback
}

type siwcIdleReader struct {
	reader io.Reader
	watch  *siwcIdle
}

func (r *siwcIdleReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.watch.touch()
	}
	return n, err
}
