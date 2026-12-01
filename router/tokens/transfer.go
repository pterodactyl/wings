package tokens

import (
	"github.com/gbrlsnchs/jwt/v3"
)

type TransferPayload struct {
	jwt.Payload
	Scoped
}

// GetPayload returns the JWT payload.
func (p *TransferPayload) GetPayload() *jwt.Payload {
	return &p.Payload
}

// Denylisted returns true if the token was issued before Wings booted. Tokens
// that carry no issued-at claim are not subject to this check.
func (p *TransferPayload) Denylisted() bool {
	return p.IssuedAt != nil && p.IssuedAt.Time.Before(wingsBootTime)
}
