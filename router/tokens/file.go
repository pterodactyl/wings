package tokens

import (
	"github.com/golang-jwt/jwt/v5"
)

type FilePayload struct {
	jwt.RegisteredClaims
	Scoped

	FilePath   string `json:"file_path"`
	ServerUuid string `json:"server_uuid"`
	UserUuid   string `json:"user_uuid"`
	UniqueId   string `json:"unique_id"`
}

// GetPayload returns the JWT registered claims.
func (p *FilePayload) GetPayload() *jwt.RegisteredClaims {
	return &p.RegisteredClaims
}

// IsUniqueRequest reports whether this one-time JWT unique ID has not yet been used.
func (p *FilePayload) IsUniqueRequest() bool {
	return getTokenStore().IsValidTokenUntil(p.UniqueId, p.ExpiresAt)
}

// Denylisted returns true if this token was issued before the user's access to
// the server was revoked.
func (p *FilePayload) Denylisted() bool {
	return isDenylisted(&p.RegisteredClaims, p.ServerUuid, p.UserUuid)
}
