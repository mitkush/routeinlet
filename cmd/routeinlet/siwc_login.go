package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Sign in with ChatGPT for open-source tools, as documented in OpenAI's
// "Registration and sign-in". This replaces building the patched connector
// only to sign in; the saved profile is what start-siwc already reads.
const siwcAuthorizeURL = "https://auth.openai.com/api/accounts/authorize"
const siwcCallbackAddr = "127.0.0.1:1455"
const siwcRedirectURI = "http://127.0.0.1:1455/auth/callback"
const siwcScope = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
const siwcAgentName = "RouteInlet"
const siwcLoginKind = "routeinlet_siwc_login"
const siwcMarker = "routeinlet-standalone-siwc-v1\n"
const siwcLoginTimeout = 5 * time.Minute

type siwcCallback struct{ code, clientID, oauthError string }

func siwcRandom() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func siwcUUID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func siwcAuthorize(hostID, state, nonce, verifier string) string {
	challenge := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"client_id": {"dynamic_agent_client"}, "agent_name_hint": {siwcAgentName}, "ext_agent_host_id": {"urn:uuid:" + hostID},
		"response_type": {"code"}, "redirect_uri": {siwcRedirectURI}, "scope": {siwcScope}, "resource": {siwcResource},
		"state": {state}, "nonce": {nonce}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	return siwcAuthorizeURL + "?" + q.Encode()
}

// listenSIWCCallback refuses a port someone already listens on, including a
// wildcard listener that a reusable bind could otherwise shadow on macOS.
func listenSIWCCallback() (net.Listener, error) {
	if conn, err := net.DialTimeout("tcp4", siwcCallbackAddr, time.Second); err == nil {
		conn.Close()
		return nil, errors.New("callback_port_unavailable")
	}
	ln, err := net.Listen("tcp4", siwcCallbackAddr)
	if err != nil {
		return nil, errors.New("callback_port_unavailable")
	}
	return ln, nil
}

// waitSIWCCallback serves the loopback callback until a request with the
// expected state arrives. Requests with another state are rejected and ignored.
func waitSIWCCallback(ctx context.Context, ln net.Listener, state string) (siwcCallback, error) {
	result := make(chan siwcCallback, 1)
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/auth/callback" {
				http.NotFound(w, r)
				return
			}
			q := r.URL.Query()
			for _, k := range []string{"state", "code", "client_id", "error"} {
				if len(q[k]) > 1 {
					http.Error(w, "Invalid callback", 400)
					return
				}
			}
			if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
				http.Error(w, "Invalid callback", 400)
				return
			}
			select {
			case result <- siwcCallback{code: q.Get("code"), clientID: q.Get("client_id"), oauthError: q.Get("error")}:
			default:
			}
			w.Header().Set("Cache-Control", "no-store")
			io.WriteString(w, "Sign-in received. Return to the terminal.")
		})}
	go srv.Serve(ln)
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	select {
	case cb := <-result:
		return cb, nil
	case <-ctx.Done():
		return siwcCallback{}, errors.New("signin_cancelled_or_timed_out")
	}
}

type siwcTokens struct {
	AccessToken, RefreshToken, IDToken string
	ExpiresAt                          time.Time
	Scopes                             []string
	EarliestRefreshAt                  *time.Time
}

// exchangeSIWCCode redeems the authorization code with the issued client ID,
// the PKCE verifier and the same redirect URI and resource. No client secret.
func exchangeSIWCCode(ctx context.Context, client *http.Client, code, clientID, verifier string) (siwcTokens, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code},
		"code_verifier": {verifier}, "redirect_uri": {siwcRedirectURI}, "resource": {siwcResource}}
	ctx, cancel := context.WithTimeout(ctx, siwcRefreshTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", siwcTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return siwcTokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.GetBody = nil
	sent := time.Now()
	res, err := client.Do(req)
	if err != nil {
		return siwcTokens{}, errors.New("token_exchange_failed")
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10+1))
	if err != nil || len(body) > 64<<10 || res.StatusCode != 200 {
		return siwcTokens{}, errors.New("token_exchange_failed")
	}
	var t struct {
		AccessToken       string          `json:"access_token"`
		RefreshToken      string          `json:"refresh_token"`
		IDToken           string          `json:"id_token"`
		ExpiresIn         json.Number     `json:"expires_in"`
		Scope             string          `json:"scope"`
		EarliestRefreshAt json.RawMessage `json:"earliest_refresh_at"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if dec.Decode(&t) != nil || !printableToken(t.AccessToken) || !printableToken(t.RefreshToken) || !printableToken(t.IDToken) {
		return siwcTokens{}, errors.New("token_exchange_failed")
	}
	seconds, err := t.ExpiresIn.Int64()
	if err != nil || seconds <= 0 || seconds > 86400 {
		seconds = 30 * 60
	}
	return siwcTokens{AccessToken: t.AccessToken, RefreshToken: t.RefreshToken, IDToken: t.IDToken,
		ExpiresAt: sent.Add(time.Duration(seconds) * time.Second).UTC(), Scopes: strings.Fields(t.Scope),
		EarliestRefreshAt: parseSIWCTime(t.EarliestRefreshAt)}, nil
}

// newSIWCProfile creates a new private profile directory. It never reuses or
// overwrites an existing one.
func newSIWCProfile(profile string) (string, error) {
	root, err := filepath.Abs(profile)
	if err != nil || profile == "" {
		return "", errors.New("invalid_profile")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(root))
	if err != nil {
		return "", errors.New("profile_parent_missing")
	}
	root = filepath.Join(parent, filepath.Base(root))
	if os.Mkdir(root, 0700) != nil {
		return "", errors.New("new_profile_directory_required")
	}
	if os.Mkdir(filepath.Join(root, "auth"), 0700) != nil || writeSIWCFileAtomic(filepath.Join(root, ".routeinlet-standalone-siwc"), []byte(siwcMarker)) != nil {
		os.RemoveAll(root)
		return "", errors.New("profile_write_failed")
	}
	return root, nil
}

// loginSIWC performs one sign-in into a new profile. Failures leave no profile.
func loginSIWC(ctx context.Context, profile string, out io.Writer, client *http.Client, listen func() (net.Listener, error)) (err error) {
	root, err := newSIWCProfile(profile)
	if err != nil {
		return err
	}
	saved := false
	defer func() {
		if !saved {
			os.RemoveAll(root)
		}
	}()
	hostID, err1 := siwcUUID()
	state, err2 := siwcRandom()
	nonce, err3 := siwcRandom()
	verifier, err4 := siwcRandom()
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return errors.New("attempt_creation_failed")
	}
	ln, err := listen()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, siwcLoginTimeout)
	defer cancel()
	fmt.Fprintf(out, "Open this URL in a browser on this computer and sign in with your personal ChatGPT account:\n%s\n", siwcAuthorize(hostID, state, nonce, verifier))
	cb, err := waitSIWCCallback(ctx, ln, state)
	if err != nil {
		return err
	}
	if cb.oauthError != "" {
		return errors.New("consent_not_completed")
	}
	if cb.code == "" || cb.clientID == "" || cb.clientID == "dynamic_agent_client" || !printableToken(cb.clientID) {
		return errors.New("issued_registration_missing")
	}
	tokens, err := exchangeSIWCCode(ctx, client, cb.code, cb.clientID, verifier)
	if err != nil {
		return err
	}
	subject, err := verifySIWCIDToken(ctx, client, tokens.IDToken, cb.clientID, nonce, tokens.AccessToken, time.Now())
	if err != nil {
		return err
	}
	c := siwcCredential{Scopes: tokens.Scopes}
	if !c.hasScopes() {
		return errors.New("plan_usage_not_granted")
	}
	record := map[string]any{"schema": 1, "kind": siwcLoginKind, "issuer": siwcIssuer, "subject": subject,
		"client_id": cb.clientID, "ext_agent_host_id": "urn:uuid:" + hostID, "id_token": tokens.IDToken,
		"access_token": tokens.AccessToken, "refresh_token": tokens.RefreshToken, "scopes": tokens.Scopes,
		"expires_at": tokens.ExpiresAt, "saved_at": time.Now().UTC()}
	if tokens.EarliestRefreshAt != nil {
		record["earliest_refresh_at"] = *tokens.EarliestRefreshAt
	}
	b, err := json.Marshal(record)
	if err != nil || writeSIWCFileAtomic(filepath.Join(root, "auth", "registration.credential"), b) != nil {
		return errors.New("credential_save_failed")
	}
	saved = true
	return nil
}

func runSIWCLogin(profile string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := loginSIWC(ctx, profile, os.Stdout, newSIWCClient(), listenSIWCCallback); err != nil {
		return err
	}
	fmt.Println("Signed in. Start the gateway with: routeinlet start-siwc " + profile)
	return nil
}
