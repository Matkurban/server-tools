package tokenverify

import (
	"testing"

	"github.com/Matkurban/server-protocol/constant"
	"github.com/golang-jwt/jwt/v5"
)

var secret = "server_secret"

func Test_ParseToken(t *testing.T) {
	claims1 := BuildClaims("123456", constant.AndroidPadPlatformID, 10)
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims1)
	tokenString, err := token.SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	claim2, err := GetClaimFromToken(tokenString, secretFun())
	if err != nil {
		t.Fatal(err)
	}
	if claim2.UserID != "123456" || claim2.PlatformID != constant.AndroidPadPlatformID {
		t.Fatalf("unexpected claims: %+v", claim2)
	}
}

func secretFun() jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) {
		return []byte(secret), nil
	}
}
