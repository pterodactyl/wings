package tokens

import (
	"github.com/golang-jwt/jwt/v5"
)

type BackupPayload struct {
	jwt.RegisteredClaims
	Scoped

	ServerUuid   string `json:"server_uuid"`
	UserUuid     string `json:"user_uuid"`
	BackupUuid   string `json:"backup_uuid"`
	DownloadName string `json:"download_name,omitempty"`
	UniqueId     string `json:"unique_id"`
}

// GetPayload returns the JWT registered claims.
func (p *BackupPayload) GetPayload() *jwt.RegisteredClaims {
	return &p.RegisteredClaims
}

// IsUniqueRequest reports whether this one-time JWT unique ID has not yet been used.
func (p *BackupPayload) IsUniqueRequest() bool {
	return getTokenStore().IsValidTokenUntil(p.UniqueId, p.ExpiresAt)
}

// Denylisted returns true if this token was issued before the user's access to
// the server was revoked.
func (p *BackupPayload) Denylisted() bool {
	return isDenylisted(&p.RegisteredClaims, p.ServerUuid, p.UserUuid)
}
