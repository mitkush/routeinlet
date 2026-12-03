package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var siwcTestKey, siwcOtherKey = func() (*rsa.PrivateKey, *rsa.PrivateKey) {
	a, _ := rsa.GenerateKey(rand.Reader, 2048)
	b, _ := rsa.GenerateKey(rand.Reader, 2048)
	return a, b
}()

func siwcSign(t *testing.T, key *rsa.PrivateKey, alg string, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]string{"alg": alg, "kid": "test-kid", "typ": "JWT"})
	payload, _ := json.Marshal(claims)
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func siwcJWKS() string {
	pub := siwcTestKey.PublicKey
	b, _ := json.Marshal(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "test-kid", "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())}}})
	return string(b)
}

// urlWriter captures the printed authorization URL.
type urlWriter struct {
	once sync.Once
	ch   chan *url.URL
}

func (w *urlWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(string(p), "\n") {
		if strings.HasPrefix(line, siwcAuthorizeURL) {
			u, _ := url.Parse(line)
			w.once.Do(func() { w.ch <- u })
		}
	}
	return len(p), nil
}

type siwcLoginCase struct {
	callback    func(state string) url.Values // nil: valid issued-client callback
	claims      func(c map[string]any)        // mutate ID-token claims
	signer      *rsa.PrivateKey
	alg         string
	scope       string
	tokenStatus int
	jwksStatus  int
}

// runSIWCLogin drives one login against fake OpenAI endpoints and returns the
// error, the profile path and the exchange form the token endpoint received.
func runSIWCLoginCase(t *testing.T, tc siwcLoginCase) (error, string, url.Values) {
	t.Helper()
	profile := filepath.Join(t.TempDir(), "profile")
	var exchange url.Values
	var mu sync.Mutex
	var nonce string
	out := &urlWriter{ch: make(chan *url.URL, 1)}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
			switch r.URL.String() {
			case siwcTokenURL:
				b, _ := io.ReadAll(r.Body)
				exchange, _ = url.ParseQuery(string(b))
				if tc.tokenStatus != 0 {
					return siwcReply(tc.tokenStatus, `{"error":"invalid_grant"}`), nil
				}
				now := time.Now().Unix()
				mu.Lock()
				claims := map[string]any{"iss": siwcIssuer, "sub": "test-subject", "aud": "oaiapp_test", "exp": now + 3600, "iat": now, "nonce": nonce}
				mu.Unlock()
				if tc.claims != nil {
					tc.claims(claims)
				}
				signer, alg, scope := siwcTestKey, "RS256", "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
				if tc.signer != nil {
					signer = tc.signer
				}
				if tc.alg != "" {
					alg = tc.alg
				}
				if tc.scope != "" {
					scope = tc.scope
				}
				body, _ := json.Marshal(map[string]any{"access_token": "test-access", "refresh_token": "test-refresh", "id_token": siwcSign(t, signer, alg, claims),
					"expires_in": 3600, "scope": scope, "token_type": "Bearer"})
				return siwcReply(200, string(body)), nil
			case siwcJWKSURL:
				if tc.jwksStatus != 0 {
					res := siwcReply(tc.jwksStatus, "")
					res.Header.Set("Location", "https://attacker.invalid/jwks.json")
					return res, nil
				}
				return siwcReply(200, siwcJWKS()), nil
			}
			t.Errorf("unexpected request to %s", r.URL)
			return siwcReply(500, ""), nil
		})}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		u := <-out.ch
		q := u.Query()
		mu.Lock()
		nonce = q.Get("nonce")
		mu.Unlock()
		values := url.Values{"code": {"test-code"}, "state": {q.Get("state")}, "client_id": {"oaiapp_test"}}
		if tc.callback != nil {
			values = tc.callback(q.Get("state"))
		}
		// A callback with the wrong state must be rejected and ignored.
		if res, err := http.Get("http://" + ln.Addr().String() + "/auth/callback?state=wrong&code=x&client_id=oaiapp_test"); err == nil {
			res.Body.Close()
			if res.StatusCode != 400 {
				t.Error("wrong state accepted")
			}
		}
		if res, err := http.Get("http://" + ln.Addr().String() + "/auth/callback?" + values.Encode()); err == nil {
			res.Body.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = loginSIWC(ctx, profile, out, client, func() (net.Listener, error) { return ln, nil })
	return err, profile, exchange
}

func TestSIWCLoginSavesVerifiedProfile(t *testing.T) {
	err, profile, exchange := runSIWCLoginCase(t, siwcLoginCase{})
	if err != nil {
		t.Fatal(err)
	}
	if exchange.Get("grant_type") != "authorization_code" || exchange.Get("client_id") != "oaiapp_test" || exchange.Get("code") != "test-code" ||
		exchange.Get("redirect_uri") != siwcRedirectURI || exchange.Get("resource") != siwcResource || len(exchange.Get("code_verifier")) < 43 || exchange.Has("client_secret") {
		t.Fatalf("bad code exchange: %v", exchange)
	}
	path := filepath.Join(profile, "auth", "registration.credential")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credential missing or not private")
	}
	c, err := loadSIWC(profile)
	if err != nil || c.Kind != siwcLoginKind || c.Subject != "test-subject" || c.ClientID != "oaiapp_test" || c.RefreshToken != "test-refresh" || !c.hasScopes() || time.Until(c.ExpiresAt) < 59*time.Minute {
		t.Fatal("saved profile is not usable by start-siwc", err, c.Kind)
	}
	var record map[string]any
	b, _ := os.ReadFile(path)
	json.Unmarshal(b, &record)
	if !strings.HasPrefix(record["ext_agent_host_id"].(string), "urn:uuid:") || record["id_token"] == "" || record["client_id"] == "dynamic_agent_client" {
		t.Fatal(record)
	}
}

func TestSIWCAuthorizeURL(t *testing.T) {
	u, _ := url.Parse(siwcAuthorize("11111111-2222-4333-8444-555555555555", "test-state", "test-nonce", "test-verifier"))
	q := u.Query()
	sum := sha256.Sum256([]byte("test-verifier"))
	if u.Scheme+"://"+u.Host+u.Path != siwcAuthorizeURL || q.Get("client_id") != "dynamic_agent_client" || q.Get("agent_name_hint") != "RouteInlet" ||
		q.Get("ext_agent_host_id") != "urn:uuid:11111111-2222-4333-8444-555555555555" || q.Get("response_type") != "code" ||
		q.Get("redirect_uri") != "http://127.0.0.1:1455/auth/callback" || q.Get("scope") != "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct" ||
		q.Get("resource") != "https://api.openai.com/v1" || q.Get("state") != "test-state" || q.Get("nonce") != "test-nonce" ||
		q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Fatal(u)
	}
}

func TestSIWCLoginRejects(t *testing.T) {
	for name, tc := range map[string]struct {
		c    siwcLoginCase
		want string
	}{
		"bad signature":         {siwcLoginCase{signer: siwcOtherKey}, "id_token_invalid"},
		"HMAC algorithm":        {siwcLoginCase{alg: "HS256"}, "id_token_invalid"},
		"wrong nonce":           {siwcLoginCase{claims: func(c map[string]any) { c["nonce"] = "another-attempt" }}, "id_token_invalid"},
		"wrong audience":        {siwcLoginCase{claims: func(c map[string]any) { c["aud"] = "oaiapp_other" }}, "id_token_invalid"},
		"wrong issuer":          {siwcLoginCase{claims: func(c map[string]any) { c["iss"] = "https://attacker.invalid" }}, "id_token_invalid"},
		"expired":               {siwcLoginCase{claims: func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }}, "id_token_invalid"},
		"future issued-at":      {siwcLoginCase{claims: func(c map[string]any) { c["iat"] = time.Now().Add(time.Hour).Unix() }}, "id_token_invalid"},
		"future not-before":     {siwcLoginCase{claims: func(c map[string]any) { c["nbf"] = time.Now().Add(time.Minute).Unix() }}, "id_token_invalid"},
		"missing subject":       {siwcLoginCase{claims: func(c map[string]any) { delete(c, "sub") }}, "id_token_invalid"},
		"audiences without azp": {siwcLoginCase{claims: func(c map[string]any) { c["aud"] = []string{"oaiapp_test", "other"} }}, "id_token_invalid"},
		"wrong azp":             {siwcLoginCase{claims: func(c map[string]any) { c["azp"] = "oaiapp_other" }}, "id_token_invalid"},
		"access token hash":     {siwcLoginCase{claims: func(c map[string]any) { c["at_hash"] = "incorrect" }}, "id_token_invalid"},
		"JWKS redirect":         {siwcLoginCase{jwksStatus: 302}, "id_token_invalid"},
		"no plan scope":         {siwcLoginCase{scope: "openid profile email offline_access resource.invoke"}, "plan_usage_not_granted"},
		"code rejected":         {siwcLoginCase{tokenStatus: 400}, "token_exchange_failed"},
		"consent declined": {siwcLoginCase{callback: func(state string) url.Values {
			return url.Values{"state": {state}, "error": {"access_denied"}}
		}}, "consent_not_completed"},
		"placeholder client": {siwcLoginCase{callback: func(state string) url.Values {
			return url.Values{"state": {state}, "code": {"test-code"}, "client_id": {"dynamic_agent_client"}}
		}}, "issued_registration_missing"},
		"missing client": {siwcLoginCase{callback: func(state string) url.Values {
			return url.Values{"state": {state}, "code": {"test-code"}}
		}}, "issued_registration_missing"},
	} {
		t.Run(name, func(t *testing.T) {
			err, profile, _ := runSIWCLoginCase(t, tc.c)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
			if _, statErr := os.Stat(profile); !os.IsNotExist(statErr) {
				t.Fatal("failed login left a profile")
			}
		})
	}
}

func TestSIWCLoginRefusesExistingProfile(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "profile")
	os.Mkdir(profile, 0700)
	os.WriteFile(filepath.Join(profile, "keep"), []byte("x"), 0600)
	err := loginSIWC(context.Background(), profile, io.Discard, &http.Client{}, func() (net.Listener, error) { t.Fatal("listened"); return nil, nil })
	if err == nil || err.Error() != "new_profile_directory_required" {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(profile, "keep")); err != nil {
		t.Fatal("existing profile was modified")
	}
}

func TestSIWCLoginCancellation(t *testing.T) {
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	profile := filepath.Join(t.TempDir(), "profile")
	err := loginSIWC(ctx, profile, io.Discard, &http.Client{}, func() (net.Listener, error) { return ln, nil })
	if err == nil || err.Error() != "signin_cancelled_or_timed_out" {
		t.Fatal(err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatal("cancelled login left a profile")
	}
	if c, err := net.Dial("tcp4", ln.Addr().String()); err == nil {
		c.Close()
		t.Fatal("callback listener left open")
	}
}
