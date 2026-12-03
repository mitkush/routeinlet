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
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const siwcConfirmation = "PERSONAL ACCOUNT: SAVED APP CREDIT USE IS OFF"
const siwcDuration = 30 * time.Second
const siwcSessionDuration = 15 * time.Minute
const siwcLimit = 256 * 1024
const siwcEventLimit = 32 * 1024

type siwcCredential struct {
	Schema      int       `json:"schema"`
	Kind        string    `json:"kind"`
	Issuer      string    `json:"issuer"`
	Subject     string    `json:"subject"`
	ClientID    string    `json:"client_id"`
	AccessToken string    `json:"access_token"`
	Scopes      []string  `json:"scopes"`
	ExpiresAt   time.Time `json:"expires_at"`
}

func (c siwcCredential) usable(now time.Time) string {
	if !now.Before(c.ExpiresAt) {
		return "access_token_expired"
	}
	if !now.Add(siwcDuration + time.Minute).Before(c.ExpiresAt) {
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
	if c.Schema != 1 || c.Kind != "routeinlet_standalone_siwc_qualification" || c.Issuer != "https://auth.openai.com" || !printable(c.Subject) || !printable(c.ClientID) || !printable(c.AccessToken) || c.ClientID == "dynamic_agent_client" {
		return fail()
	}
	scopes := map[string]bool{}
	for _, s := range c.Scopes {
		scopes[s] = true
	}
	if !scopes["resource.invoke"] || !scopes["chatgpt.tokens.use.direct"] {
		return c, errors.New("scope_missing")
	}
	if code := c.usable(time.Now()); code != "" {
		return c, errors.New(code)
	}
	return c, nil
}

// A session is deliberately small and serialized. Every admitted attempt consumes
// its slot, including catalog rejection, cancellation and uncertain transport.
// Nothing writes or refreshes the credential; restart requires fresh confirmation.
type siwcSession struct {
	credential siwcCredential
	until      time.Time
	mu         sync.Mutex
	busy       bool
	remaining  int
	client     *http.Client
}

func newSIWCClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy: nil, DisableCompression: true, DisableKeepAlives: true,
		ForceAttemptHTTP2: false, TLSHandshakeTimeout: 10 * time.Second,
		DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (s *siwcSession) admit() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !time.Now().Add(siwcDuration).Before(s.until) {
		return "funding_confirmation_expired"
	}
	if code := s.credential.usable(time.Now()); code != "" {
		return code
	}
	if s.busy {
		return "siwc_request_in_progress"
	}
	if s.remaining <= 0 {
		return "siwc_session_exhausted"
	}
	s.remaining--
	s.busy = true
	return ""
}

func (s *siwcSession) request(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	// Construct requests internally. There is no configurable upstream URL,
	// API key, proxy, redirect, replay or alternate credential path.
	req, err := http.NewRequestWithContext(ctx, method, "https://api.openai.com"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.credential.AccessToken)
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
	res, err := s.request(ctx, "GET", "/v1/models", nil)
	if err != nil {
		return "catalog_transport_error"
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "catalog_rejected"
	}
	const limit = 4 * 1024 * 1024
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if len(b) > limit {
		return "catalog_too_large"
	}
	if err != nil {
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
	if code := s.admit(); code != "" {
		problem(w, 409, code, "")
		return
	}
	defer func() { s.mu.Lock(); s.busy = false; s.mu.Unlock() }()
	w.Header().Set("Gateway-Funding-Evidence", "documented_credit_block_owner_confirmed")
	// Billing-Source stays unknown: an owner assertion is not request attribution.
	ctx, cancel := context.WithTimeout(r.Context(), siwcDuration)
	defer cancel()
	if code := s.catalog(ctx, g.model); code != "" {
		problem(w, 502, code, "")
		return
	}
	if ctx.Err() != nil {
		problem(w, 504, "siwc_deadline_or_cancelled", "")
		return
	}
	if code := s.credential.usable(time.Now()); code != "" {
		problem(w, 409, code, "")
		return
	}
	if !time.Now().Add(siwcDuration).Before(s.until) {
		problem(w, 409, "funding_confirmation_expired", "")
		return
	}
	res, err := s.request(ctx, "POST", "/v1/responses", siwcPayload(body))
	if err != nil {
		problem(w, 502, "siwc_transport_error", "")
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		status := res.StatusCode
		if status < 400 || status > 599 {
			status = 502
		}
		problem(w, status, "siwc_request_rejected", "")
		return
	}
	started := false
	send := func(delta map[string]string, finish any) error {
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			started = true
		}
		chunk := map[string]any{"id": "chatcmpl-" + w.Header().Get("Gateway-Request-Id"), "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": g.model, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		b, _ := json.Marshal(chunk)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	}
	code := translateSIWC(res.Body, func(text string) error { return send(map[string]string{"role": "assistant", "content": text}, nil) })
	if code != "" {
		if !started {
			problem(w, 502, code, "")
			return
		}
		// Explicit fixed error and no [DONE] / normal finish after partial output.
		b, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		_ = http.NewResponseController(w).Flush()
		return
	}
	if send(map[string]string{}, "stop") != nil {
		return
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	_ = http.NewResponseController(w).Flush()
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

func translateSIWC(reader io.Reader, emit func(string) error) string {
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
			Type     string  `json:"type"`
			Delta    *string `json:"delta"`
			Response struct {
				Status string `json:"status"`
			} `json:"response"`
		}
		dup, err := duplicateKey(raw)
		if err != nil || dup != "" || json.Unmarshal(raw, &e) != nil || e.Type == "" {
			return "stream_invalid"
		}
		switch e.Type {
		case "error", "response.failed":
			return "response_failed"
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
	fmt.Fprintln(tty, "Reload Settings > Usage on the SAME personal ChatGPT account as this profile. Verify the saved app credit-use switch is OFF. Stop if account selection is uncertain or this is a workspace account.\nThis session permits at most THREE requests for 15 minutes, with no refresh, retries or fallback. Keep the switch OFF; stop this foreground server before changing it.\nType exactly: "+siwcConfirmation)
	begun := time.Now()
	line, err := bufio.NewReader(io.LimitReader(tty, 256)).ReadString('\n')
	if err != nil || strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r") != siwcConfirmation || time.Since(begun) > 5*time.Minute {
		return errors.New("funding_unverified")
	}
	if code := c.usable(time.Now()); code != "" {
		return errors.New(code)
	}
	s := &siwcSession{credential: c, until: time.Now().Add(siwcSessionDuration), remaining: 3, client: newSIWCClient()}
	g := gateway{model: model, key: key, siwc: s}
	srv := &http.Server{Handler: g, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 40 * time.Second}
	timer := time.AfterFunc(siwcSessionDuration, func() { _ = srv.Close() })
	defer timer.Stop()
	fmt.Fprintln(tty, "SIWC gateway on 127.0.0.1:8788; 3 requests / 15 minutes; billing attribution unknown. Ctrl-C stops it.")
	err = srv.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
