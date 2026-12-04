package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type siwcRoundTrip func(*http.Request) (*http.Response, error)

func (f siwcRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func siwcReply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}
func siwcFixture() *siwcSession {
	return &siwcSession{credential: siwcCredential{AccessToken: "test-secret", ExpiresAt: time.Now().Add(time.Hour)}, slots: make(chan struct{}, siwcDefaultConcurrency)}
}

const siwcText = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n"
const siwcDone = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"

func siwcRequest(body string) *http.Request {
	r := httptest.NewRequest("POST", chatPath, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer local-key")
	r.Header.Set("Content-Type", "application/json")
	return r
}

const siwcBody = `{"model":"test-model","stream":true,"messages":[{"role":"system","content":"instruction"},{"role":"user","content":"hello"},{"role":"assistant","content":"old reply"},{"role":"user","content":"continue"}]}`

func TestSIWCGatewayHistoryAndCompletion(t *testing.T) {
	s := siwcFixture()
	calls := 0
	s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Scheme != "https" || r.URL.Host != "api.openai.com" || r.Header.Get("Authorization") != "Bearer test-secret" || r.GetBody != nil {
			t.Fatal("unsafe dispatch")
		}
		if calls == 1 {
			if r.Method != "GET" || r.URL.Path != "/v1/models" {
				t.Fatal("catalog missing")
			}
			return siwcReply(200, `{"models":[{"slug":"test-model","visibility":"list"}]}`), nil
		}
		if calls != 2 || r.Method != "POST" || r.URL.Path != "/v1/responses" {
			t.Fatal("unexpected dispatch")
		}
		var p struct {
			Model  string                           `json:"model"`
			Store  bool                             `json:"store"`
			Stream bool                             `json:"stream"`
			Input  []struct{ Role, Content string } `json:"input"`
		}
		if json.NewDecoder(r.Body).Decode(&p) != nil || p.Store || !p.Stream || p.Model != "test-model" || len(p.Input) != 4 || p.Input[0].Role != "developer" || p.Input[2].Content != "old reply" {
			t.Fatalf("bad translation: %+v", p)
		}
		return siwcReply(200, siwcText+siwcDone+"ignored trailing bytes"), nil
	})}
	w := httptest.NewRecorder()
	gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
	if calls != 2 || w.Code != 200 || !strings.Contains(w.Body.String(), `"content":"OK"`) || !strings.Contains(w.Body.String(), `"finish_reason":"stop"`) || !strings.HasSuffix(w.Body.String(), "data: [DONE]\n\n") || w.Header().Get("Gateway-Billing-Source") != "unknown" {
		t.Fatalf("bad result: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-secret") {
		t.Fatal("secret leak")
	}
}

func TestSIWCStreamFailures(t *testing.T) {
	cases := map[string]struct{ body, code string }{
		"eof":              {siwcText, "stream_incomplete"},
		"incomplete":       {siwcText + "data: {\"type\":\"response.incomplete\"}\n\n", "response_incomplete"},
		"failed":           {siwcText + "data: {\"type\":\"response.failed\",\"secret\":\"do-not-forward\"}\n\n", "response_failed"},
		"no text":          {siwcDone, "completion_invalid"},
		"wrong status":     {siwcText + "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"incomplete\"}}\n\n", "completion_invalid"},
		"json body":        {`{"error":"private upstream error"}`, "stream_invalid"},
		"bad delta":        {"data: {\"type\":\"response.output_text.delta\",\"delta\":null}\n\n", "stream_invalid"},
		"duplicate":        {"data: {\"type\":\"response.completed\",\"type\":\"response.failed\"}\n\n", "stream_invalid"},
		"unfinished frame": {siwcText + strings.TrimSuffix(siwcDone, "\n\n"), "stream_incomplete"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := translateSIWC(strings.NewReader(tc.body), func(string) error { return nil }); got != tc.code {
				t.Fatalf("%s != %s", got, tc.code)
			}
			s := siwcFixture()
			s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method == "GET" {
					return siwcReply(200, `{"models":[{"slug":"test-model","visibility":"list"}]}`), nil
				}
				return siwcReply(200, tc.body), nil
			})}
			w := httptest.NewRecorder()
			gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
			if strings.Contains(w.Body.String(), "[DONE]") || strings.Contains(w.Body.String(), `"finish_reason":"stop"`) || strings.Contains(w.Body.String(), "do-not-forward") {
				t.Fatal(w.Body.String())
			}
		})
	}
}

func TestSIWCLimitsAndFraming(t *testing.T) {
	if code := translateSIWC(strings.NewReader(strings.Repeat(": keepalive\n\n", siwcLimit/10)), func(string) error { return nil }); code != "response_limit_reached" {
		t.Fatal(code)
	}
	if code := translateSIWC(strings.NewReader("data: "+strings.Repeat("x", siwcEventLimit)+"\n\n"), func(string) error { return nil }); code == "" {
		t.Fatal("oversized event accepted")
	}
	if code := translateSIWC(strings.NewReader(strings.ReplaceAll(siwcText+siwcDone, "\n", "\r\n")), func(string) error { return nil }); code != "" {
		t.Fatal(code)
	}
}

func TestSIWCCRFraming(t *testing.T) {
	if code := translateSIWC(strings.NewReader(strings.ReplaceAll(siwcText+siwcDone, "\n", "\r")), func(string) error { return nil }); code != "" {
		t.Fatal(code)
	}
}

func TestSIWCAdmissionAndCatalog(t *testing.T) {
	// Without a profile there is no refresh: expiry is reported as before.
	for reason, expires := range map[string]time.Duration{"access_token_expired": 0, "access_token_expiring": time.Minute} {
		s := siwcFixture()
		s.credential.ExpiresAt = time.Now().Add(expires)
		if got := s.ensureFresh(); got != reason {
			t.Fatal(got)
		}
	}
	s := siwcFixture()
	var releases []func()
	for i := 0; i < siwcDefaultConcurrency; i++ {
		release, code := s.admit()
		if code != "" {
			t.Fatal(code)
		}
		releases = append(releases, release)
	}
	if _, code := s.admit(); code != "siwc_concurrency_limit" {
		t.Fatal("concurrency limit not enforced")
	}
	for _, release := range releases {
		release()
	}
	if _, code := s.admit(); code != "" {
		t.Fatal("slots not released")
	}
	for _, tc := range []struct{ body, code string }{{`{}`, "catalog_format_invalid"}, {`{"models":[]}`, "model_unavailable"}, {`{"models":[{"slug":"test-model","visibility":"hidden"}]}`, "model_unavailable"}, {strings.Repeat("x", 4*1024*1024+1), "catalog_too_large"}, {`{"models":[{"slug":"test-model","visibility":"list","instructions":"` + strings.Repeat("x", 800000) + `"}]}`, ""}} {
		s := siwcFixture()
		calls := 0
		s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) { calls++; return siwcReply(200, tc.body), nil })}
		if got := s.catalog(context.Background(), "test-model"); got != tc.code || calls != 1 {
			t.Fatalf("%s != %s", got, tc.code)
		}
	}
}

func TestSIWCRejectsBeforeNetwork(t *testing.T) {
	s := siwcFixture()
	s.client = &http.Client{Transport: siwcRoundTrip(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected network"); return nil, nil })}
	for _, body := range []string{strings.Replace(siwcBody, `"stream":true`, `"stream":false`, 1), strings.Replace(siwcBody, `"stream":true`, `"stream":true,"temperature":1`, 1), strings.Replace(siwcBody, `"content":"hello"`, `"content":[]`, 1)} {
		w := httptest.NewRecorder()
		gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(body))
		if w.Code != 400 {
			t.Fatal(w.Code)
		}
	}
	if len(s.slots) != 0 {
		t.Fatal("invalid requests held slots")
	}
}

func TestSIWCCancellationAndNoRetry(t *testing.T) {
	s := siwcFixture()
	var posts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, `{"models":[{"slug":"test-model","visibility":"list"}]}`)
			return
		}
		posts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, siwcText)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
		copy := r.Clone(r.Context())
		copy.URL.Scheme = "http"
		copy.URL.Host = strings.TrimPrefix(upstream.URL, "http://")
		return transport.RoundTrip(copy)
	})}
	downstream := httptest.NewServer(gateway{key: "local-key", model: "test-model", siwc: s})
	defer downstream.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, "POST", downstream.URL+chatPath, strings.NewReader(siwcBody))
	r.Header.Set("Authorization", "Bearer local-key")
	r.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b := make([]byte, 1)
	if _, err := res.Body.Read(b); err != nil {
		t.Fatal(err)
	}
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if len(s.slots) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancel did not reach upstream")
		}
		time.Sleep(time.Millisecond)
	}
	if posts.Load() != 1 {
		t.Fatal("retried")
	}
}

func TestSIWCPrivateProfile(t *testing.T) {
	root := t.TempDir()
	os.Chmod(root, 0700)
	os.Mkdir(filepath.Join(root, "auth"), 0700)
	os.WriteFile(filepath.Join(root, ".routeinlet-standalone-siwc"), []byte("routeinlet-standalone-siwc-v1\n"), 0600)
	c := siwcCredential{Schema: 1, Kind: "routeinlet_standalone_siwc_qualification", Issuer: "https://auth.openai.com", Subject: "test-subject", ClientID: "test-client", AccessToken: "test-token", Scopes: []string{"resource.invoke", "chatgpt.tokens.use.direct"}, ExpiresAt: time.Now().Add(time.Hour)}
	b, _ := json.Marshal(c)
	path := filepath.Join(root, "auth", "registration.credential")
	os.WriteFile(path, b, 0600)
	if _, err := loadSIWC(root); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(b, after) {
		t.Fatal("modified credential")
	}
	os.Chmod(path, 0644)
	if _, err := loadSIWC(root); err == nil {
		t.Fatal("public file accepted")
	}
	os.Chmod(path, 0600)
	target := filepath.Join(root, "copy")
	os.Rename(path, target)
	os.Symlink(target, path)
	if _, err := loadSIWC(root); err == nil {
		t.Fatal("symlink accepted")
	}
}

func TestSIWCNoInferenceAfterCatalogFailureOrExpiry(t *testing.T) {
	for _, mode := range []string{"missing_model", "expiry"} {
		t.Run(mode, func(t *testing.T) {
			s := siwcFixture()
			calls := 0
			s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "GET" {
					t.Fatal("unexpected inference")
				}
				switch mode {
				case "missing_model":
					return siwcReply(200, `{"models":[]}`), nil
				case "expiry":
					s.mu.Lock()
					s.credential.ExpiresAt = time.Now()
					s.mu.Unlock()
				}
				return siwcReply(200, `{"models":[{"slug":"test-model","visibility":"list"}]}`), nil
			})}
			w := httptest.NewRecorder()
			gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
			if calls != 1 || w.Code == 200 || len(s.slots) != 0 {
				t.Fatal("bad failed-attempt accounting")
			}
		})
	}
}

func TestSIWCNoSessionCapAndRejections(t *testing.T) {
	s := siwcFixture()
	gets, posts := 0, 0
	s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			gets++
			return siwcReply(200, `{"models":[{"slug":"test-model","visibility":"list"}]}`), nil
		}
		posts++
		return siwcReply(429, `{"error":"private-provider-details"}`), nil
	})}
	// The old three-request session cap is gone; every request is dispatched once.
	for i := 0; i < 6; i++ {
		w := httptest.NewRecorder()
		gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
		if strings.Contains(w.Body.String(), "private-provider-details") {
			t.Fatal("leaked body")
		}
		if w.Code != 429 || !strings.Contains(w.Body.String(), "siwc_request_rejected") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if gets != 1 || posts != 6 {
		t.Fatalf("unexpected dispatch counts %d %d", gets, posts)
	}
}

func TestSIWCTransportPolicy(t *testing.T) {
	client := newSIWCClient()
	transport := client.Transport.(*http.Transport)
	if transport.Proxy != nil || !transport.DisableKeepAlives || !transport.DisableCompression || transport.ForceAttemptHTTP2 {
		t.Fatal("unexpected transport policy")
	}
	if client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("redirect allowed")
	}
}

func TestSIWCIdleProgressAndStalls(t *testing.T) {
	for _, mode := range []string{"progress", "headers_stall", "body_stall"} {
		t.Run(mode, func(t *testing.T) {
			s := siwcFixture()
			s.idleTimeout = 200 * time.Millisecond
			s.activityHold = time.Millisecond // forward activity almost at once
			cancelled := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					io.WriteString(w, `{"models":[{"slug":"test-model","visibility":"list"}]}`)
					return
				}
				io.Copy(io.Discard, r.Body)
				if mode == "headers_stall" {
					<-r.Context().Done()
					close(cancelled)
					return
				}
				if mode == "body_stall" {
					io.WriteString(w, siwcText)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					close(cancelled)
					return
				}
				// Several silence windows elapse in total, but regular progress keeps
				// this response alive, including comments before the first text.
				for i := 0; i < 12; i++ {
					io.WriteString(w, ": thinking\n\n")
					w.(http.Flusher).Flush()
					time.Sleep(30 * time.Millisecond)
				}
				io.WriteString(w, siwcText+siwcDone)
			}))
			defer upstream.Close()
			transport := http.DefaultTransport.(*http.Transport).Clone()
			defer transport.CloseIdleConnections()
			s.client = &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
				copy := r.Clone(r.Context())
				copy.URL.Scheme = "http"
				copy.URL.Host = strings.TrimPrefix(upstream.URL, "http://")
				return transport.RoundTrip(copy)
			})}
			w := httptest.NewRecorder()
			gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
			if mode == "progress" {
				if !strings.Contains(w.Body.String(), "[DONE]") || !strings.Contains(w.Body.String(), ": upstream activity") {
					t.Fatal(w.Body.String())
				}
			} else {
				if !strings.Contains(w.Body.String(), "idle_timeout") || strings.Contains(w.Body.String(), "[DONE]") {
					t.Fatal(w.Body.String())
				}
				select {
				case <-cancelled:
				case <-time.After(time.Second):
					t.Fatal("idle did not cancel upstream")
				}
			}
		})
	}
}

func TestSIWCShutdownDrainsActiveRequest(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		io.WriteString(w, "completed")
	})}
	ctx, stop := context.WithCancel(context.Background())
	go func() { finished <- serveSIWCUntil(ctx, srv, listener) }()
	answer := make(chan string, 1)
	go func() {
		res, err := http.Get("http://" + listener.Addr().String())
		if err != nil {
			answer <- "failed"
			return
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		answer <- string(b)
	}()
	<-started
	stop() // as on Ctrl-C
	// Wait for listener closure, not an assumed scheduler timing.
	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := net.DialTimeout("tcp4", listener.Addr().String(), 50*time.Millisecond)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("listener stayed open")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-finished:
		close(release)
		t.Fatal("Serve returned before active request finished")
	default:
	}
	close(release)
	if got := <-answer; got != "completed" {
		t.Fatal(got)
	}
	if err := <-finished; !errors.Is(err, http.ErrServerClosed) {
		t.Fatal(err)
	}
}

func TestSIWCIdleConfiguration(t *testing.T) {
	for _, raw := range []string{"0", "-1", "1801", "invalid"} {
		if _, err := siwcIdleSetting(raw); err == nil {
			t.Fatal(raw)
		}
	}
	if d, err := siwcIdleSetting(""); err != nil || d != 2*time.Minute {
		t.Fatal(d, err)
	}
	if d, err := siwcIdleSetting("300"); err != nil || d != 5*time.Minute {
		t.Fatal(d, err)
	}
}

type siwcDeadlineWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *siwcDeadlineWriter) SetWriteDeadline(d time.Time) error {
	w.deadlines = append(w.deadlines, d)
	return nil
}
func TestSIWCWritesRefreshDeadlineAndRoleOnce(t *testing.T) {
	s := siwcFixture()
	s.catalogModel = "test-model"
	s.client = &http.Client{Transport: siwcRoundTrip(func(*http.Request) (*http.Response, error) { return siwcReply(200, siwcText+siwcText+siwcDone), nil })}
	w := &siwcDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	gateway{key: "local-key", model: "test-model", siwc: s}.ServeHTTP(w, siwcRequest(siwcBody))
	if len(w.deadlines) != 4 || strings.Count(w.Body.String(), `"role":"assistant"`) != 1 {
		t.Fatal("write deadlines or role repetition")
	}
	for _, d := range w.deadlines {
		if time.Until(d) < 29*time.Second || time.Until(d) > siwcWriteTimeout {
			t.Fatal(d)
		}
	}
}
