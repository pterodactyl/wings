package tokens

import (
	"github.com/golang-jwt/jwt/v5"
)

type TransferPayload struct {
	jwt.RegisteredClaims
	Scoped
}

// GetPayload returns the JWT registered claims.
func (p *TransferPayload) GetPayload() *jwt.RegisteredClaims {
	return &p.RegisteredClaims
}

// Denylisted returns true if the token was issued before Wings booted. Tokens
// that carry no issued-at claim are not subject to this check.
func (p *TransferPayload) Denylisted() bool {
	return p.IssuedAt != nil && p.IssuedAt.Before(wingsBootTime)
}
