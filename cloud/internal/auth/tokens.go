package auth

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	tokenIssuer   = "vetrolog-cloud"
	tokenAudience = "vetrolog-api"
	refreshPrefix = "vlr_"
)

// Claims are an access token's claims.
type Claims struct {
	jwt.RegisteredClaims
	DeviceID string `json:"did"`
	FamilyID string `json:"fam"` // the sign-in this token belongs to
}

// ErrTokenExpired means the access token is valid but expired: refresh.
var ErrTokenExpired = errors.New("access token expired")

// Tokens issues and verifies access tokens (Ed25519 JWTs).
type Tokens struct {
	key    ed25519.PrivateKey
	kid    string
	verify map[string]ed25519.PublicKey
	ttl    time.Duration
}

func keyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// NewTokens signs with key and accepts tokens signed by any of verify
// (the current key and, while rotating, the previous one).
func NewTokens(key ed25519.PrivateKey, verify []ed25519.PublicKey, ttl time.Duration) *Tokens {
	t := &Tokens{key: key, kid: keyID(key.Public().(ed25519.PublicKey)), verify: map[string]ed25519.PublicKey{}, ttl: ttl}
	for _, k := range verify {
		t.verify[keyID(k)] = k
	}
	return t
}

// Issue returns an access token and its expiry.
func (t *Tokens) Issue(userID, deviceID, familyID string, now time.Time) (string, time.Time, error) {
	exp := now.Add(t.ttl)
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    tokenIssuer,
			Audience:  jwt.ClaimStrings{tokenAudience},
			Subject:   userID,
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now.Add(-30 * time.Second)),
			ExpiresAt: jwt.NewNumericDate(exp),
		},
		DeviceID: deviceID,
		FamilyID: familyID,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = t.kid
	s, err := tok.SignedString(t.key)
	return s, exp, err
}

// Verify checks an access token and returns its claims.
func (t *Tokens) Verify(raw string) (*Claims, error) {
	var c Claims
	_, err := jwt.ParseWithClaims(raw, &c, func(tok *jwt.Token) (any, error) {
		kid, _ := tok.Header["kid"].(string)
		k, ok := t.verify[kid]
		if !ok {
			return nil, errors.New("unknown signing key")
		}
		return k, nil
	},
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithIssuer(tokenIssuer),
		jwt.WithAudience(tokenAudience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(30*time.Second),
	)
	if errors.Is(err, jwt.ErrTokenExpired) {
		return nil, ErrTokenExpired
	}
	if err != nil {
		return nil, err
	}
	if c.Subject == "" || c.DeviceID == "" || c.FamilyID == "" {
		return nil, errors.New("incomplete token")
	}
	return &c, nil
}

// newRefreshToken returns a random refresh token.
func newRefreshToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return refreshPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// hashRefresh is what the database stores: an HMAC under a server secret, so
// a database leak alone does not reveal usable tokens.
func hashRefresh(pepper []byte, token string) []byte {
	m := hmac.New(sha256.New, pepper)
	m.Write([]byte(token))
	return m.Sum(nil)
}

func validRefreshToken(s string) bool {
	if !strings.HasPrefix(s, refreshPrefix) {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, refreshPrefix))
	return err == nil && len(b) == 32
}

// newNonce returns a sign-in nonce and the hash stored for it.
func newNonce() (nonce string, hash []byte, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	nonce = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(nonce))
	return nonce, sum[:], nil
}

func nonceHash(nonce string) []byte {
	sum := sha256.Sum256([]byte(nonce))
	return sum[:]
}
