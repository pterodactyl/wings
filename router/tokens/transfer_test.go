package tokens

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestTransferPayloadDenylisted(t *testing.T) {
	boot := time.Now()
	resetDenylistState(t, boot)

	cases := map[string]struct {
		issuedAt *jwt.NumericDate
		want     bool
	}{
		"issued before boot": {jwt.NewNumericDate(boot.Add(-time.Hour)), true},
		"issued after boot":  {jwt.NewNumericDate(boot.Add(time.Minute)), false},
		"no issued-at":       {nil, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := &TransferPayload{RegisteredClaims: jwt.RegisteredClaims{IssuedAt: tc.issuedAt}}
			if got := p.Denylisted(); got != tc.want {
				t.Fatalf("Denylisted() = %v, want %v", got, tc.want)
			}
		})
	}
}
