package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Google's ID token issuer and signing keys.
const (
	GoogleIssuer  = "https://accounts.google.com"
	GoogleJWKSURL = "https://www.googleapis.com/oauth2/v3/certs"
)

// Identity is what a verified ID token says about the user.
type Identity struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	Picture       string
	Nonce         string
}

// IDTokenVerifier checks a Google ID token.
type IDTokenVerifier interface {
	Verify(ctx context.Context, rawIDToken string) (*Identity, error)
}

type oidcVerifier struct {
	v         *oidc.IDTokenVerifier
	issuers   []string
	audiences []string
}

// NewGoogleVerifier accepts ID tokens from issuer (signed by a key from
// jwksURL) whose audience is one of clientIDs.
func NewGoogleVerifier(clientIDs []string, issuer, jwksURL string) IDTokenVerifier {
	keys := oidc.NewRemoteKeySet(context.Background(), jwksURL) // fetched lazily, cached
	issuers := []string{issuer}
	if issuer == GoogleIssuer {
		issuers = append(issuers, "accounts.google.com") // Google uses both forms
	}
	return &oidcVerifier{
		v: oidc.NewVerifier(issuer, keys, &oidc.Config{
			SkipClientIDCheck: true, // several clients (desktop, web): checked below
			SkipIssuerCheck:   true, // two accepted forms: checked below
		}),
		issuers:   issuers,
		audiences: clientIDs,
	}
}

func (o *oidcVerifier) Verify(ctx context.Context, raw string) (*Identity, error) {
	tok, err := o.v.Verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(o.issuers, tok.Issuer) {
		return nil, fmt.Errorf("unexpected issuer %q", tok.Issuer)
	}
	if !slices.ContainsFunc(tok.Audience, func(a string) bool { return slices.Contains(o.audiences, a) }) {
		return nil, errors.New("token was issued to another application")
	}
	var c struct {
		Email         string `json:"email"`
		EmailVerified any    `json:"email_verified"` // bool, or "true" in old tokens
		Name          string `json:"name"`
		Picture       string `json:"picture"`
		Nonce         string `json:"nonce"`
	}
	if err := tok.Claims(&c); err != nil {
		return nil, err
	}
	verified := c.EmailVerified == true || c.EmailVerified == "true"
	return &Identity{
		Subject:       tok.Subject,
		Email:         strings.ToLower(strings.TrimSpace(c.Email)),
		EmailVerified: verified,
		Name:          c.Name,
		Picture:       c.Picture,
		Nonce:         c.Nonce,
	}, nil
}
