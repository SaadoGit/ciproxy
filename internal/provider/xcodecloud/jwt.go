package xcodecloud

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"time"
)

const (
	jwtAudience = "appstoreconnect-v1"
	// jwtLifetime stays under the 20 minutes App Store Connect accepts; the
	// adapter reuses a token for jwtReuse only, so a token in use always has
	// minutes left.
	jwtLifetime = 18 * time.Minute
	jwtReuse    = 15 * time.Minute
)

// parseKey reads the .p8 file App Store Connect hands out: a PKCS#8 PEM EC key
// on P-256. Its errors never carry key material.
func parseKey(pemText string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("not a PKCS#8 PEM private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("not a valid PKCS#8 private key")
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("not an EC P-256 key (App Store Connect keys sign with ES256)")
	}
	return key, nil
}

// setCredential is the httpx credential setter: it adds the bearer token,
// minting one when the cached token is older than jwtReuse. The token is the
// only state the adapter keeps (the owner table of DESIGN §1); it is derivable, never stored.
func (a *Adapter) setCredential(h http.Header) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if a.token == "" || !now.Before(a.mintedAt.Add(jwtReuse)) {
		tok, err := a.sign(now)
		if err != nil {
			return err
		}
		a.token, a.mintedAt = tok, now
	}
	h.Set("Authorization", "Bearer "+a.token)
	return nil
}

// sign makes an ES256 JWT: header {alg, kid, typ}, claims {iss, iat, exp, aud},
// signature the 64 raw bytes R‖S (not DER).
func (a *Adapter) sign(now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": a.keyID, "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iss": a.issuer, "iat": now.Unix(), "exp": now.Add(jwtLifetime).Unix(), "aud": jwtAudience,
	})
	input := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(input))
	der, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		return "", errors.New("sign token: " + err.Error())
	}
	var sig struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(der, &sig); err != nil {
		return "", errors.New("sign token: bad signature encoding")
	}
	raw := make([]byte, 64)
	sig.R.FillBytes(raw[:32])
	sig.S.FillBytes(raw[32:])
	return input + "." + enc.EncodeToString(raw), nil
}
