package siwc

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type identity struct {
	jwt.RegisteredClaims
	Nonce           string `json:"nonce"`
	Email           string `json:"email"`
	AuthorizedParty string `json:"azp"`
	AccessHash      string `json:"at_hash"`
}

func (c *Client) verifyIdentity(ctx context.Context, raw, id, nonce, access string) (identity, error) {
	var claims identity
	invalid := errors.New("invalid OpenAI ID token")
	if len(raw) == 0 || len(raw) > 64<<10 {
		return claims, invalid
	}
	_, err := jwt.ParseWithClaims(raw, &claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if strings.TrimSpace(kid) == "" {
			return nil, invalid
		}
		return c.signingKey(ctx, kid)
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(issuer), jwt.WithAudience(id),
		jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithLeeway(5*time.Second))
	if err != nil || claims.IssuedAt == nil || strings.TrimSpace(claims.Subject) == "" || nonce == "" || !sameValue(claims.Nonce, nonce) {
		return claims, invalid
	}
	if (len(claims.Audience) > 1 || claims.AuthorizedParty != "") && claims.AuthorizedParty != id {
		return claims, invalid
	}
	if claims.AccessHash != "" {
		digest := sha256.Sum256([]byte(access))
		if !sameValue(claims.AccessHash, base64.RawURLEncoding.EncodeToString(digest[:len(digest)/2])) {
			return claims, invalid
		}
	}
	return claims, nil
}

func (c *Client) signingKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	var set struct {
		Keys []struct {
			Kid, Kty, Alg, Use, N, E string
			Ops                      []string `json:"key_ops"`
		} `json:"keys"`
	}
	if err := c.jsonRequest(ctx, issuer+"/.well-known/jwks.json", nil, "", &set); err != nil {
		return nil, err
	}
	var key *rsa.PublicKey
	for _, jwk := range set.Keys {
		if jwk.Kid != kid {
			continue
		}
		if key != nil || jwk.Kty != "RSA" || (jwk.Alg != "" && jwk.Alg != "RS256") || (jwk.Use != "" && jwk.Use != "sig") || (jwk.Ops != nil && !slices.Contains(jwk.Ops, "verify")) {
			return nil, errors.New("invalid OpenAI signing key")
		}
		n, nErr := base64.RawURLEncoding.DecodeString(jwk.N)
		e, eErr := base64.RawURLEncoding.DecodeString(jwk.E)
		modulus := new(big.Int).SetBytes(n)
		exponent := new(big.Int).SetBytes(e)
		if nErr != nil || eErr != nil || modulus.BitLen() < 2048 || modulus.BitLen() > 8192 || exponent.BitLen() > 31 || exponent.Int64() < 3 || exponent.Bit(0) == 0 {
			return nil, errors.New("invalid OpenAI RSA key")
		}
		key = &rsa.PublicKey{N: modulus, E: int(exponent.Int64())}
	}
	if key == nil {
		return nil, errors.New("OpenAI signing key unavailable")
	}
	return key, nil
}
