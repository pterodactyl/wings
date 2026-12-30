package tokens

import (
	"github.com/golang-jwt/jwt/v5"

	"github.com/pterodactyl/wings/config"
)

type TokenData interface {
	jwt.Claims
	GetPayload() *jwt.RegisteredClaims
}

// ParseToken validates the provided HS256 JWT against the node's authentication
// token secret and populates data. This does not validate server ownership or
// per-user permissions.
func ParseToken(token []byte, data TokenData) error {
	_, err := jwt.ParseWithClaims(
		string(token),
		data,
		func(*jwt.Token) (any, error) {
			return config.GetJwtSecret(), nil
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
	)
	return err
}
