package main

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// siwcProfile writes a private standalone profile whose access token expires
// after expiresIn, and returns a session using it with refresh enabled.
func siwcProfile(t *testing.T, expiresIn time.Duration) (*siwcSession, string) {
	t.Helper()
	root := t.TempDir()
	os.Chmod(root, 0700)
	os.Mkdir(filepath.Join(root, "auth"), 0700)
	os.WriteFile(filepath.Join(root, ".routeinlet-standalone-siwc"), []byte("routeinlet-standalone-siwc-v1\n"), 0600)
	record := map[string]any{"schema": 1, "kind": "routeinlet_standalone_siwc_qualification", "issuer": "https://auth.openai.com",
		"subject": "test-subject", "client_id": "test-client", "ext_agent_host_id": "urn:uuid:test-host", "id_token": "test-id-token",
		"access_token": "old-access", "refresh_token": "old-refresh", "scopes": []string{"openid", "resource.invoke", "chatgpt.tokens.use.direct"},
		"expires_at": time.Now().Add(expiresIn).UTC()}
	b, _ := json.Marshal(record)
	path := filepath.Join(root, "auth", "registration.credential")
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := loadSIWC(root)
	if err != nil {
		t.Fatal(err)
	}
	s := newSIWCSession(root, c, 2, time.Minute)
	return s, path
}

func siwcDisk(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		t.Fatal("invalid saved credential")
	}
	return m
}

const siwcRotated = `{"access_token":"new-access","refresh_token":"new-refresh","id_token":"unverified","expires_in":3600,"scope":"openid resource.invoke chatgpt.tokens.use.direct","earliest_refresh_at":1999999999}`

func TestSIWCRefreshRotatesAndPersists(t *testing.T) {
	s, path := siwcProfile(t, 2*time.Minute)
	var order []string
	s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
		order = append(order, r.Method+" "+r.URL.Host+r.URL.Path)
		if r.URL.Host == "auth.openai.com" {
			b, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(b))
			if r.URL.Scheme != "https" || r.URL.Path != "/api/accounts/oauth/token" || form.Get("grant_type") != "refresh_token" || form.Get("client_id") != "test-client" ||
				form.Get("refresh_token") != "old-refresh" || form.Get("resource") != "https://api.openai.com/v1" || form.Has("scope") || r.Header.Get("Authorization") != "" {
				t.Fatalf("bad refresh request: %s", b)
			}
			return siwcReply(200, siwcRotated), nil
		}
		if r.Header.Get("Authorization") != "Bearer new-access" {
			t.Fatal("request used the old access token")
		}
		if r.Method == "GET" {
			return siwcReply(200, `{"models":[{"slug":"test-model","visibility":"list"}]}`), nil
		}
		return siwcReply(200, siwcText+siwcDone), nil
	})}
	w := httptest.NewRecorder()
	gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
	if w.Code != 200 || !strings.HasSuffix(w.Body.String(), "data: [DONE]\n\n") {
		t.Fatal(w.Code, w.Body.String())
	}
	if strings.Join(order, ",") != "POST auth.openai.com/api/accounts/oauth/token,GET api.openai.com/v1/models,POST api.openai.com/v1/responses" {
		t.Fatal(order)
	}
	disk := siwcDisk(t, path)
	if disk["access_token"] != "new-access" || disk["refresh_token"] != "new-refresh" || disk["subject"] != "test-subject" ||
		disk["client_id"] != "test-client" || disk["ext_agent_host_id"] != "urn:uuid:test-host" || disk["id_token"] != "test-id-token" || disk["refreshed_at"] == nil || disk["earliest_refresh_at"] == nil {
		t.Fatalf("rotated fields not saved together or identity changed: %v", disk)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0600 {
		t.Fatal("saved credential is not private")
	}
	if _, err := os.Stat(s.markerPath()); !os.IsNotExist(err) {
		t.Fatal("in-flight marker left after success")
	}
	if c, err := loadSIWC(filepath.Dir(filepath.Dir(path))); err != nil || c.RefreshToken != "new-refresh" || time.Until(c.ExpiresAt) < 59*time.Minute {
		t.Fatal("saved credential does not reload", err)
	}
	// A fresh token is not refreshed again.
	order = nil
	gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(httptest.NewRecorder(), siwcRequest(siwcBody))
	if len(order) != 1 || !strings.HasSuffix(order[0], "/v1/responses") {
		t.Fatal(order)
	}
}

func TestSIWCRefreshIsSerialized(t *testing.T) {
	s, _ := siwcProfile(t, time.Minute)
	var refreshes atomic.Int32
	s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
		refreshes.Add(1)
		time.Sleep(20 * time.Millisecond)
		return siwcReply(200, siwcRotated), nil
	})}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code := s.ensureFresh(); code != "" {
				t.Error(code)
			}
		}()
	}
	wg.Wait()
	if refreshes.Load() != 1 {
		t.Fatalf("rotating token sent %d times", refreshes.Load())
	}
}

func TestSIWCRefreshDeadTokenRequiresSignIn(t *testing.T) {
	for _, body := range []string{`{"error":"invalid_grant"}`, `{"error":{"code":"refresh_token_reused","message":"secret"}}`} {
		s, path := siwcProfile(t, 0)
		before, _ := os.ReadFile(path)
		calls := 0
		s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Host != "auth.openai.com" {
				t.Fatal("inference with an unusable login")
			}
			return siwcReply(400, body), nil
		})}
		for i := 0; i < 2; i++ {
			w := httptest.NewRecorder()
			gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
			if w.Code != 401 || !strings.Contains(w.Body.String(), "siwc_signin_required") || strings.Contains(w.Body.String(), "secret") {
				t.Fatal(w.Code, w.Body.String())
			}
		}
		after, _ := os.ReadFile(path)
		if calls != 1 || string(before) != string(after) {
			t.Fatal("dead refresh token retried or credential rewritten")
		}
		if _, err := os.Stat(s.markerPath()); !os.IsNotExist(err) {
			t.Fatal("definitive answer left a marker")
		}
	}
}

func TestSIWCRefreshUnknownOutcomeNeverReplays(t *testing.T) {
	for name, reply := range map[string]func() (*http.Response, error){
		"connection reset":  func() (*http.Response, error) { return nil, errors.New("connection reset by peer") },
		"malformed success": func() (*http.Response, error) { return siwcReply(200, `{"access_token":"new-access"}`), nil },
	} {
		t.Run(name, func(t *testing.T) {
			s, path := siwcProfile(t, 0)
			before, _ := os.ReadFile(path)
			calls := 0
			s.client = &http.Client{Transport: siwcRoundTrip(func(*http.Request) (*http.Response, error) { calls++; return reply() })}
			for i := 0; i < 3; i++ {
				if code := s.ensureFresh(); code != "refresh_outcome_unknown" {
					t.Fatal(code)
				}
			}
			if calls != 1 {
				t.Fatalf("possibly spent refresh token replayed %d times", calls)
			}
			// A restarted gateway must not replay it either.
			restarted, _ := siwcProfile(t, 0)
			restarted.profile = s.profile
			restarted.client = s.client
			if code := restarted.ensureFresh(); code != "refresh_outcome_unknown" || calls != 1 {
				t.Fatal("restart replayed refresh", code)
			}
			if after, _ := os.ReadFile(path); string(before) != string(after) {
				t.Fatal("credential changed without a valid response")
			}
		})
	}
}

func TestSIWCRefreshPreSendFailureKeepsUsableToken(t *testing.T) {
	s, _ := siwcProfile(t, 3*time.Minute) // inside the refresh window, still usable
	calls := 0
	s.client = &http.Client{Transport: siwcRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, &net.OpError{Op: "dial", Err: errors.New("no route")}
	})}
	if code := s.ensureFresh(); code != "" {
		t.Fatal("usable token rejected after a pre-send failure:", code)
	}
	if _, err := os.Stat(s.markerPath()); !os.IsNotExist(err) {
		t.Fatal("pre-send failure left a marker")
	}
	if code := s.ensureFresh(); code != "" || calls != 2 {
		t.Fatal("refresh not retried after a pre-send failure", code, calls)
	}
	s.mu.Lock()
	s.credential.ExpiresAt = time.Now()
	s.mu.Unlock()
	if code := s.ensureFresh(); code != "refresh_unavailable" {
		t.Fatal(code)
	}
}

func TestSIWCRefreshAdoptsAnotherProcessRotation(t *testing.T) {
	s, path := siwcProfile(t, time.Minute)
	disk := siwcDisk(t, path)
	disk["access_token"], disk["refresh_token"], disk["expires_at"] = "other-access", "other-refresh", time.Now().Add(time.Hour).UTC()
	b, _ := json.Marshal(disk)
	os.WriteFile(path, b, 0600)
	s.client = &http.Client{Transport: siwcRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("refreshed a token already rotated")
		return nil, nil
	})}
	if code := s.ensureFresh(); code != "" || s.token() != "other-access" {
		t.Fatal(code, s.token())
	}
}

func TestSIWCRefreshSavesRotationEvenWithoutPlanScope(t *testing.T) {
	s, path := siwcProfile(t, 0)
	s.client = &http.Client{Transport: siwcRoundTrip(func(*http.Request) (*http.Response, error) {
		return siwcReply(200, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600,"scope":"openid resource.invoke"}`), nil
	})}
	if code := s.ensureFresh(); code != "scope_missing" {
		t.Fatal(code)
	}
	if siwcDisk(t, path)["refresh_token"] != "new-refresh" {
		t.Fatal("rotated refresh token discarded")
	}
}

func TestSIWCPlanErrorsMapped(t *testing.T) {
	for _, tc := range []struct {
		status        int
		body, code    string
		want          int
		retryAfter    string
		wantRetryHdr  string
		inStreamEvent string
	}{
		{429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"secret detail"}}`, "plan_usage_limit_reached", 429, "120", "120", ""},
		{429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`, "plan_usage_limit_reached", 429, "Wed, 21 Oct 2015 07:28:00 GMT", "", ""},
		{403, `{"error":{"code":"subscription_sharing_user_not_eligible"}}`, "plan_usage_not_eligible", 403, "", "", ""},
		{503, `{"detail":"secret detail"}`, "siwc_request_rejected", 503, "", "", ""},
		{200, "", "plan_usage_limit_reached", 200, "", "", `data: {"type":"error","code":"subscription_sharing_usage_limit_exceeded","message":"secret detail"}` + "\n\n"},
		{200, "", "plan_usage_temporarily_unavailable", 200, "", "", `data: {"type":"response.failed","response":{"status":"failed","error":{"code":"subscription_sharing_usage_unavailable"}}}` + "\n\n"},
		{200, "", "response_failed", 200, "", "", `data: {"type":"error","error":"secret detail"}` + "\n\n"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			s := siwcFixture()
			s.catalogModel = "test-model"
			s.client = &http.Client{Transport: siwcRoundTrip(func(*http.Request) (*http.Response, error) {
				if tc.inStreamEvent != "" {
					return siwcReply(200, siwcText+tc.inStreamEvent), nil
				}
				res := siwcReply(tc.status, tc.body)
				if tc.retryAfter != "" {
					res.Header.Set("Retry-After", tc.retryAfter)
				}
				return res, nil
			})}
			w := httptest.NewRecorder()
			gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
			if w.Code != tc.want || !strings.Contains(w.Body.String(), `"code":"`+tc.code+`"`) || strings.Contains(w.Body.String(), "secret") || w.Header().Get("Retry-After") != tc.wantRetryHdr {
				t.Fatal(w.Code, w.Header().Get("Retry-After"), w.Body.String())
			}
			if tc.inStreamEvent != "" && strings.Contains(w.Body.String(), "[DONE]") {
				t.Fatal("failed stream reported as complete")
			}
		})
	}
}

func TestSIWCRejectedTokenRefreshesBeforeNextRequest(t *testing.T) {
	s, _ := siwcProfile(t, time.Hour)
	s.catalogModel = "test-model"
	var order []string
	s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
		order = append(order, r.URL.Host+" "+r.Header.Get("Authorization"))
		if r.URL.Host == "auth.openai.com" {
			return siwcReply(200, siwcRotated), nil
		}
		if r.Header.Get("Authorization") == "Bearer old-access" {
			return siwcReply(401, `{"detail":"secret"}`), nil
		}
		return siwcReply(200, siwcText+siwcDone), nil
	})}
	w := httptest.NewRecorder()
	gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
	if w.Code != 401 || !strings.Contains(w.Body.String(), "siwc_login_rejected") || len(order) != 1 {
		t.Fatal("rejected request retried or misreported", w.Code, order)
	}
	w = httptest.NewRecorder()
	gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
	if w.Code != 200 || strings.Join(order[1:], ",") != "auth.openai.com ,api.openai.com Bearer new-access" {
		t.Fatal(w.Code, order)
	}
}

func TestSIWCConcurrentRequests(t *testing.T) {
	s := siwcFixture()
	s.slots = make(chan struct{}, 2)
	s.catalogModel = "test-model"
	entered, release := make(chan struct{}, 2), make(chan struct{})
	s.client = &http.Client{Transport: siwcRoundTrip(func(*http.Request) (*http.Response, error) {
		entered <- struct{}{}
		<-release
		return siwcReply(200, siwcText+siwcDone), nil
	})}
	g := gateway{key: "local-key", model: "test-model", siwc: s}
	results := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() {
			w := httptest.NewRecorder()
			g.ServeHTTP(w, siwcRequest(siwcBody))
			results <- w.Code
		}()
	}
	<-entered
	<-entered // both requests are upstream at the same time
	w := httptest.NewRecorder()
	g.ServeHTTP(w, siwcRequest(siwcBody))
	if w.Code != 429 || !strings.Contains(w.Body.String(), "siwc_concurrency_limit") {
		t.Fatal("limit not enforced", w.Code)
	}
	close(release)
	if <-results != 200 || <-results != 200 {
		t.Fatal("concurrent requests failed")
	}
}

func TestSIWCConcurrencySetting(t *testing.T) {
	for _, raw := range []string{"0", "33", "x"} {
		if _, err := siwcConcurrencySetting(raw); err == nil {
			t.Fatal(raw)
		}
	}
	if n, err := siwcConcurrencySetting(""); err != nil || n != 4 {
		t.Fatal(n, err)
	}
}

// Observed live on 3 December 2026: OpenAI answers an over-limit request with
// HTTP 200, a few nontext events, then an in-stream limit error.
func TestSIWCEarlyStreamErrorKeepsHTTPStatus(t *testing.T) {
	limit := `data: {"type":"response.created","response":{"status":"in_progress"}}` + "\n\n" +
		": keepalive\n\n" +
		`data: {"type":"response.in_progress","response":{"status":"in_progress"}}` + "\n\n" +
		`data: {"type":"error","code":"subscription_sharing_usage_limit_exceeded","message":"secret detail"}` + "\n\n"
	for _, tc := range []struct {
		name, stream, code string
		status             int
	}{
		{"plan limit", limit, "plan_usage_limit_reached", 429},
		{"not eligible", `data: {"type":"response.failed","response":{"error":{"code":"subscription_sharing_user_not_eligible"}}}` + "\n\n", "plan_usage_not_eligible", 403},
		{"other failure", `data: {"type":"response.failed","response":{"status":"failed"}}` + "\n\n", "response_failed", 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := siwcFixture()
			s.catalogModel = "test-model"
			s.client = &http.Client{Transport: siwcRoundTrip(func(*http.Request) (*http.Response, error) { return siwcReply(200, tc.stream), nil })}
			w := httptest.NewRecorder()
			gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
			body := w.Body.String()
			if w.Code != tc.status || !strings.Contains(body, `"code":"`+tc.code+`"`) || strings.Contains(body, "upstream activity") ||
				strings.Contains(body, "secret") || strings.Contains(body, "[DONE]") || w.Header().Get("Content-Type") == "text/event-stream" {
				t.Fatal(w.Code, w.Header().Get("Content-Type"), body)
			}
		})
	}
}

func TestSIWCActivityForwardedAfterHold(t *testing.T) {
	s := siwcFixture()
	s.catalogModel = "test-model"
	s.activityHold = 50 * time.Millisecond
	pr, pw := io.Pipe()
	go func() {
		io.WriteString(pw, ": early\n\n") // within the hold: not forwarded
		time.Sleep(80 * time.Millisecond)
		io.WriteString(pw, ": thinking\n\n") // after the hold: forwarded
		io.WriteString(pw, siwcText+siwcDone)
		pw.Close()
	}()
	s.client = &http.Client{Transport: siwcRoundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: pr}, nil
	})}
	w := httptest.NewRecorder()
	gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
	if w.Code != 200 || strings.Count(w.Body.String(), ": upstream activity") != 1 || !strings.HasSuffix(w.Body.String(), "data: [DONE]\n\n") {
		t.Fatal(w.Body.String())
	}
}
