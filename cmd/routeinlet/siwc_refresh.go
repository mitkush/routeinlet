package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Documented in OpenAI's SIWC "Accounts and sessions" and "Token reference":
// refresh near expiry with the issued client ID, the saved refresh token and
// the resource; each success returns a replacement refresh token.
const siwcTokenURL = "https://auth.openai.com/api/accounts/oauth/token"
const siwcResource = "https://api.openai.com/v1"
const siwcRefreshWindow = 5 * time.Minute
const siwcRefreshTimeout = 30 * time.Second

// Refresh codes a provider documents as making the saved tokens unusable.
var siwcDeadRefreshCodes = map[string]bool{
	"invalid_grant": true, "invalid_refresh_token": true, "token_expired": true,
	"refresh_token_expired": true, "refresh_token_invalidated": true, "refresh_token_reused": true,
}

func (s *siwcSession) markerPath() string {
	return filepath.Join(s.profile, "auth", ".refresh-in-flight")
}

// signinPath records a terminal refresh failure so other requests, other
// processes and restarts stop using the login until a new sign-in.
func (s *siwcSession) signinPath() string {
	return filepath.Join(s.profile, "auth", ".signin-required")
}

// savedLoginState returns a terminal state recorded by any process.
func (s *siwcSession) savedLoginState() string {
	b, err := readSIWCFile(s.signinPath())
	if err != nil {
		return ""
	}
	switch code := strings.TrimSpace(string(b)); code {
	case "siwc_signin_required", "siwc_client_invalid":
		return code
	}
	return "siwc_signin_required"
}

func tooEarly(c siwcCredential, now time.Time) bool {
	return c.EarliestRefreshAt != nil && now.Before(*c.EarliestRefreshAt)
}

func needsRefresh(c siwcCredential, now time.Time, force bool) bool {
	if force || c.usable(now) != "" {
		return true // refresh() reports refresh_too_early instead of sending early
	}
	// Proactive refresh within the window quietly waits for earliest_refresh_at.
	return !tooEarly(c, now) && !now.Add(siwcRefreshWindow).Before(c.ExpiresAt)
}

// ensureFresh returns "" when the current access token may be used. It
// refreshes near expiry, but a token that is still usable keeps working when a
// refresh is temporarily unavailable.
func (s *siwcSession) ensureFresh() string {
	s.mu.Lock()
	state, c, force := s.loginState, s.credential, s.forceRefresh
	s.mu.Unlock()
	if state != "" {
		return state
	}
	// Another process may have confirmed the login is unusable; stop using the
	// token set at once, even while this process's access token looks fresh.
	if s.profile != "" {
		if saved := s.savedLoginState(); saved != "" {
			s.mu.Lock()
			s.loginState = saved
			s.mu.Unlock()
			return saved
		}
	}
	if !needsRefresh(c, time.Now(), force) {
		return ""
	}
	code := ""
	if s.profile != "" {
		code = s.refresh()
	}
	s.mu.Lock()
	state, c, force = s.loginState, s.credential, s.forceRefresh
	s.mu.Unlock()
	if state != "" {
		return state
	}
	// A token the provider rejected is not usable even before its expiry.
	if force && code != "" {
		return code
	}
	if usable := c.usable(time.Now()); usable != "" {
		if code != "" {
			return code
		}
		return usable
	}
	return ""
}

func (s *siwcSession) refresh() string {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	unlock, err := lockSIWCRefresh(s.profile)
	if err != nil {
		return "refresh_lock_failed"
	}
	defer unlock()
	// Callers that waited for the lock must respect a terminal answer that
	// arrived meanwhile, in this process or another one.
	s.mu.Lock()
	state := s.loginState
	s.mu.Unlock()
	if state == "" {
		state = s.savedLoginState()
	}
	if state != "" {
		s.mu.Lock()
		s.loginState = state
		s.mu.Unlock()
		return state
	}
	// Another RouteInlet process may have rotated the tokens already.
	disk, err := loadSIWC(s.profile)
	if err != nil {
		return "refresh_credential_unreadable"
	}
	s.mu.Lock()
	if disk.RefreshToken != s.credential.RefreshToken {
		s.credential, s.forceRefresh = disk, false
	}
	c, force := s.credential, s.forceRefresh
	s.mu.Unlock()
	if !needsRefresh(c, time.Now(), force) {
		return ""
	}
	if c.RefreshToken == "" {
		return "refresh_token_missing"
	}
	// The provider set a boundary; sending earlier is never attempted.
	if tooEarly(c, time.Now()) {
		return "refresh_too_early"
	}
	// A marker left by a crash or an unknown outcome means the saved refresh
	// token may already be spent. Replaying it can revoke the whole session.
	if _, err := os.Lstat(s.markerPath()); !os.IsNotExist(err) {
		return "refresh_outcome_unknown"
	}
	if createSIWCMarker(s.markerPath()) != nil {
		return "refresh_marker_failed"
	}
	next, outcome, code := s.exchange(c)
	switch outcome {
	case "rotated":
		// Keep the marker if saving fails: the old disk token is now spent.
		if persistSIWCRefresh(s.profile, next) == nil {
			_ = removeSIWCMarker(s.markerPath())
		} else {
			code = "refresh_persist_failed"
		}
		s.mu.Lock()
		s.credential, s.forceRefresh = next, false
		if !next.hasScopes() {
			s.loginState = "scope_missing"
		}
		s.mu.Unlock()
		return code
	case "presend":
		_ = removeSIWCMarker(s.markerPath())
		return code
	case "terminal":
		// Record the dead login before clearing the marker, so no process or
		// restart sends this refresh token again.
		if writeSIWCFileAtomic(s.signinPath(), []byte(code+"\n")) == nil {
			_ = removeSIWCMarker(s.markerPath())
		}
		s.mu.Lock()
		s.loginState = code
		s.mu.Unlock()
		return code
	default: // unknown: the server may have rotated; never replay
		return code
	}
}

// exchange sends one refresh request. Outcomes: rotated, terminal (the
// provider says the login is unusable), presend (nothing reached the server)
// or unknown. Any other answer, including a 5xx that may arrive after the
// server rotated the token, is unknown: the token must never be sent again.
func (s *siwcSession) exchange(c siwcCredential) (siwcCredential, string, string) {
	// A cancelled app request must not abort a refresh halfway.
	ctx, cancel := context.WithTimeout(context.Background(), siwcRefreshTimeout)
	defer cancel()
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {c.ClientID}, "refresh_token": {c.RefreshToken}, "resource": {siwcResource}}
	req, err := http.NewRequestWithContext(ctx, "POST", siwcTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return c, "presend", "refresh_unavailable"
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.GetBody = nil
	sent := time.Now()
	res, err := s.client.Do(req)
	if err != nil {
		var dns *net.DNSError
		var op *net.OpError
		if errors.As(err, &dns) || errors.As(err, &op) && op.Op == "dial" {
			return c, "presend", "refresh_unavailable"
		}
		return c, "unknown", "refresh_outcome_unknown"
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64*1024+1))
	if res.StatusCode != 200 {
		if res.StatusCode >= 400 && res.StatusCode < 500 {
			code := siwcErrorCode(body)
			if code == "invalid_client" {
				return c, "terminal", "siwc_client_invalid"
			}
			if siwcDeadRefreshCodes[code] {
				return c, "terminal", "siwc_signin_required"
			}
		}
		return c, "unknown", "refresh_outcome_unknown"
	}
	if err != nil || len(body) > 64*1024 {
		return c, "unknown", "refresh_outcome_unknown"
	}
	var t struct {
		AccessToken       string          `json:"access_token"`
		RefreshToken      string          `json:"refresh_token"`
		ExpiresIn         json.Number     `json:"expires_in"`
		Scope             *string         `json:"scope"`
		EarliestRefreshAt json.RawMessage `json:"earliest_refresh_at"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if dec.Decode(&t) != nil || !printableToken(t.AccessToken) || !printableToken(t.RefreshToken) {
		return c, "unknown", "refresh_outcome_unknown"
	}
	next := c
	next.AccessToken, next.RefreshToken = t.AccessToken, t.RefreshToken
	// Expiry is measured from when the request was sent, never later.
	seconds, err := t.ExpiresIn.Int64()
	if err != nil || seconds <= 0 || seconds > 86400 {
		seconds = 30 * 60
	}
	next.ExpiresAt = sent.Add(time.Duration(seconds) * time.Second).UTC()
	if t.Scope != nil {
		next.Scopes = strings.Fields(*t.Scope)
	}
	next.EarliestRefreshAt = parseSIWCTime(t.EarliestRefreshAt)
	return next, "rotated", ""
}

func printableToken(s string) bool {
	if s == "" || len(s) > 16*1024 {
		return false
	}
	for _, b := range []byte(s) {
		if b < 33 || b > 126 {
			return false
		}
	}
	return true
}

// parseSIWCTime accepts Unix seconds or an RFC 3339 string; anything else is ignored.
func parseSIWCTime(raw json.RawMessage) *time.Time {
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		if v, err := n.Int64(); err == nil && v > 0 {
			t := time.Unix(v, 0).UTC()
			return &t
		}
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return &t
		}
	}
	return nil
}

// siwcErrorCode reads an OAuth string error or a Responses-style error object.
func siwcErrorCode(body []byte) string {
	var e struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	var code string
	if json.Unmarshal(e.Error, &code) == nil {
		return code
	}
	var obj struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(e.Error, &obj)
	return obj.Code
}

// persistSIWCRefresh replaces the rotated fields together, keeping every
// other field (identity, client ID, host ID, ID token) exactly as saved.
func persistSIWCRefresh(profile string, c siwcCredential) error {
	path := filepath.Join(profile, "auth", "registration.credential")
	raw, err := readSIWCFile(path)
	if err != nil {
		return err
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(raw, &record); err != nil {
		return err
	}
	set := func(key string, value any) {
		b, _ := json.Marshal(value)
		record[key] = b
	}
	set("access_token", c.AccessToken)
	set("refresh_token", c.RefreshToken)
	set("expires_at", c.ExpiresAt)
	set("scopes", c.Scopes)
	set("refreshed_at", time.Now().UTC())
	if c.EarliestRefreshAt != nil {
		set("earliest_refresh_at", *c.EarliestRefreshAt)
	} else {
		delete(record, "earliest_refresh_at")
	}
	b, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return writeSIWCFileAtomic(path, b)
}

// Documented plan-usage codes become fixed gateway codes. Provider messages
// and bodies are never forwarded.
var siwcPlanCodes = map[string]struct {
	code   string
	status int
}{
	"subscription_sharing_usage_limit_exceeded":   {"plan_usage_limit_reached", 429},
	"subscription_sharing_user_not_eligible":      {"plan_usage_not_eligible", 403},
	"subscription_sharing_usage_unavailable":      {"plan_usage_temporarily_unavailable", 503},
	"subscription_sharing_user_unavailable":       {"plan_usage_temporarily_unavailable", 503},
	"subscription_sharing_unsupported_capability": {"plan_route_unsupported_request", 400},
	"subscription_sharing_route_not_supported":    {"plan_route_not_supported", 403},
	"subscription_sharing_invalid_user":           {"siwc_login_rejected", 401},
	"chatpass_v2_scope_not_authorized":            {"siwc_permission_rejected", 403},
	"chatpass_v2_invalid_authorization_context":   {"siwc_permission_rejected", 403},
}

func siwcUpstreamError(res *http.Response) (string, int) {
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	if mapped, ok := siwcPlanCodes[siwcErrorCode(body)]; ok {
		return mapped.code, mapped.status
	}
	status := res.StatusCode
	if status < 400 || status > 599 {
		status = 502
	}
	if status == 401 {
		return "siwc_login_rejected", 401
	}
	return "siwc_request_rejected", status
}

// siwcRetryAfter forwards only a plain provider delay in seconds.
func siwcRetryAfter(w http.ResponseWriter, res *http.Response) {
	if v := res.Header.Get("Retry-After"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 86400 {
			w.Header().Set("Retry-After", strconv.Itoa(n))
		}
	}
}

// siwcCodeStatus gives the HTTP status for an error found in the upstream
// stream before anything was sent to the client.
func siwcCodeStatus(code string) int {
	for _, mapped := range siwcPlanCodes {
		if mapped.code == code {
			return mapped.status
		}
	}
	switch code {
	case "idle_timeout":
		return 504
	case "request_cancelled":
		return 499
	}
	return 502
}

func siwcStatus(code string) int {
	switch code {
	case "access_token_expired", "access_token_expiring", "siwc_signin_required", "siwc_client_invalid", "scope_missing":
		return 401
	case "siwc_concurrency_limit":
		return 429
	}
	return 503
}
