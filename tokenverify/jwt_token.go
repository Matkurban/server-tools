package tokenverify

import (
	"errors"
	"time"

	"github.com/Matkurban/server-tools/errs"
	"github.com/golang-jwt/jwt/v5"
)

const (
	HoursOneDay  = 24
	secondBefore = 5
)

type Claims struct {
	UserID     string
	PlatformID int // login platform
	jwt.RegisteredClaims
}

func BuildClaims(uid string, platformID int, ttl int64) Claims {
	now := time.Now()
	before := now.Add(-time.Second * time.Duration(secondBefore))
	return Claims{
		UserID:     uid,
		PlatformID: platformID,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Duration(ttl*HoursOneDay) * time.Hour)),
			IssuedAt:  jwt.NewNumericDate(before),
		},
	}
}

func GetClaimFromToken(tokensString string, secretFunc jwt.Keyfunc) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokensString, &Claims{}, secretFunc)
	if err != nil {
		return nil, errs.WrapMsg(mapValidationError(err), "jwt parse error", "token", tokensString)
	}
	if claims, ok := token.Claims.(*Claims); ok && token.Valid {
		return claims, nil
	}
	return nil, errs.WrapMsg(errs.ErrTokenUnknown, "claims unknown", "token", tokensString)
}

func mapValidationError(err error) error {
	switch {
	case errors.Is(err, jwt.ErrTokenMalformed):
		return errs.ErrTokenMalformed
	case errors.Is(err, jwt.ErrTokenExpired):
		return errs.ErrTokenExpired
	case errors.Is(err, jwt.ErrTokenNotValidYet):
		return errs.ErrTokenNotValidYet
	case errors.Is(err, jwt.ErrTokenSignatureInvalid):
		return errs.ErrTokenInvalid
	default:
		return errs.NewCodeError(errs.TokenUnknownError, err.Error())
	}
}
