package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// Fixed trust anchors from OpenAI's discovery document. Neither the callback
// nor the token can choose another issuer, key URL or algorithm.
const siwcIssuer = "https://auth.openai.com"
const siwcJWKSURL = "https://auth.openai.com/.well-known/jwks.json"
const siwcClockSkew = 5 * time.Second

var errSIWCIDToken = errors.New("id_token_invalid")

type siwcIDClaims struct {
	Issuer    string          `json:"iss"`
	Subject   string          `json:"sub"`
	Audience  json.RawMessage `json:"aud"`
	AZP       string          `json:"azp"`
	Expiry    *json.Number    `json:"exp"`
	IssuedAt  *json.Number    `json:"iat"`
	NotBefore *json.Number    `json:"nbf"`
	Nonce     string          `json:"nonce"`
	AtHash    string          `json:"at_hash"`
}

func siwcB64(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

func siwcUnix(n *json.Number) (time.Time, bool) {
	if n == nil {
		return time.Time{}, false
	}
	f, err := n.Float64()
	if err != nil || f <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(f), 0), true
}

// verifySIWCIDToken checks an ID token from the authorization-code exchange:
// RS256 signature against OpenAI's JWKS, issuer, audience (the issued client
// ID), azp, expiry, issued-at, not-before, subject, nonce and at_hash. It
// returns the verified subject. Every failure is the same fixed error.
func verifySIWCIDToken(ctx context.Context, client *http.Client, raw, clientID, nonce, accessToken string, now time.Time) (string, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || nonce == "" || clientID == "" {
		return "", errSIWCIDToken
	}
	headerJSON, err1 := siwcB64(parts[0])
	payload, err2 := siwcB64(parts[1])
	signature, err3 := siwcB64(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return "", errSIWCIDToken
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(headerJSON, &header) != nil || header.Alg != "RS256" || header.Kid == "" {
		return "", errSIWCIDToken
	}
	key, err := siwcSigningKey(ctx, client, header.Kid)
	if err != nil {
		return "", errSIWCIDToken
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) != nil {
		return "", errSIWCIDToken
	}
	var c siwcIDClaims
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if dec.Decode(&c) != nil {
		return "", errSIWCIDToken
	}
	audiences := siwcAudiences(c.Audience)
	exp, okExp := siwcUnix(c.Expiry)
	iat, okIat := siwcUnix(c.IssuedAt)
	switch {
	case c.Issuer != siwcIssuer, strings.TrimSpace(c.Subject) == "",
		!containsString(audiences, clientID),
		len(audiences) > 1 && c.AZP == "", c.AZP != "" && c.AZP != clientID,
		!okExp || !now.Before(exp), !okIat || iat.After(now.Add(siwcClockSkew)), !exp.After(iat),
		subtle.ConstantTimeCompare([]byte(c.Nonce), []byte(nonce)) != 1:
		return "", errSIWCIDToken
	}
	if nbf, ok := siwcUnix(c.NotBefore); c.NotBefore != nil && (!ok || nbf.After(now.Add(siwcClockSkew))) {
		return "", errSIWCIDToken
	}
	if c.AtHash != "" {
		sum := sha256.Sum256([]byte(accessToken))
		want := base64.RawURLEncoding.EncodeToString(sum[:16])
		if subtle.ConstantTimeCompare([]byte(c.AtHash), []byte(want)) != 1 {
			return "", errSIWCIDToken
		}
	}
	return c.Subject, nil
}

func siwcAudiences(raw json.RawMessage) []string {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(raw, &many)
	return many
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// siwcSigningKey fetches OpenAI's JWKS (no redirects, bounded size) and
// returns the RSA signing key with the given key ID.
func siwcSigningKey(ctx context.Context, client *http.Client, kid string) (*rsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", siwcJWKSURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, errSIWCIDToken
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil || len(body) > 1<<20 {
		return nil, errSIWCIDToken
	}
	var set struct {
		Keys []struct {
			Kty, Kid, Use, Alg, N, E string
		} `json:"keys"`
	}
	if json.Unmarshal(body, &set) != nil {
		return nil, errSIWCIDToken
	}
	for _, k := range set.Keys {
		if k.Kid != kid || k.Kty != "RSA" || k.Use != "" && k.Use != "sig" || k.Alg != "" && k.Alg != "RS256" {
			continue
		}
		n, errN := siwcB64(k.N)
		e, errE := siwcB64(k.E)
		if errN != nil || errE != nil || len(e) == 0 || len(e) > 4 {
			return nil, errSIWCIDToken
		}
		key := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if key.N.BitLen() < 2048 || key.E < 3 {
			return nil, errSIWCIDToken
		}
		return key, nil
	}
	return nil, errSIWCIDToken
}
