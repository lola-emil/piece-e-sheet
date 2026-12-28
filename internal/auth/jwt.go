package auth

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// jwtSecret is initialized at runtime via InitJWTSecret() (called from main
// after environment loading). It intentionally has no package-level value:
// reading os.Getenv in a package var ran before godotenv.Load(), leaving the
// secret empty and making tokens signed with an empty HMAC key.
var jwtSecret []byte

const (
	TokenTypeAccess  = "access"
	TokenTypeRefresh = "refresh"

	defaultAccessTTLMinutes  = 15
	defaultRefreshTTLDays    = 30
	minJWTSecretLength       = 32
	sessionHardCapAccessTTL  = 24 * time.Hour
	sessionHardCapRefreshTTL = 90 * 24 * time.Hour
)

// InitJWTSecret loads and validates the JWT signing secret. In production a
// missing or weak JWT_SECRET is fatal; in development a strong random secret
// is generated per process so tokens cannot be forged across restarts by an
// attacker who knows no secret.
func InitJWTSecret() error {
	if s := os.Getenv("JWT_SECRET"); s != "" {
		jwtSecret = []byte(s)
	} else if os.Getenv("APP_ENV") == "production" {
		return errors.New("JWT_SECRET must be set in production")
	} else {
		buf := make([]byte, minJWTSecretLength)
		if _, err := rand.Read(buf); err != nil {
			return fmt.Errorf("failed to generate development JWT secret: %w", err)
		}
		jwtSecret = []byte(base64.StdEncoding.EncodeToString(buf))
		fmt.Fprintln(os.Stderr, "WARNING: JWT_SECRET not set; generated an ephemeral development secret. Sessions will not survive restarts.")
	}

	if len(jwtSecret) < minJWTSecretLength {
		return fmt.Errorf("JWT_SECRET must be at least %d characters", minJWTSecretLength)
	}
	return nil
}

// GetJWTSecret returns the initialized signing secret (used for HMAC state cookies).
// It panels if InitJWTSecret was not called, which only happens on programmer error.
func getJWTSecret() ([]byte, error) {
	if len(jwtSecret) == 0 {
		return nil, errors.New("JWT secret not initialized: call auth.InitJWTSecret before serving requests")
	}
	return jwtSecret, nil
}

type Claims struct {
	UserID string `json:"user_id"`
	Type   string `json:"typ"`
	jwt.RegisteredClaims
}

// envDuration reads an integer env var as a duration, falling back to def.
func envDuration(name string, n time.Duration, def time.Duration) time.Duration {
	if v := os.Getenv(name); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			return time.Duration(parsed) * n
		}
	}
	return def
}

func accessTokenTTL() time.Duration {
	ttl := envDuration("ACCESS_TOKEN_TTL_MINUTES", time.Minute, defaultAccessTTLMinutes*time.Minute)
	if ttl > sessionHardCapAccessTTL {
		ttl = sessionHardCapAccessTTL
	}
	return ttl
}

func refreshTokenTTL() time.Duration {
	ttl := envDuration("REFRESH_TOKEN_TTL_DAYS", 24*time.Hour, defaultRefreshTTLDays*24*time.Hour)
	if ttl > sessionHardCapRefreshTTL {
		ttl = sessionHardCapRefreshTTL
	}
	return ttl
}

func GenerateToken(userID string) (string, error) {
	secret, err := getJWTSecret()
	if err != nil {
		return "", err
	}
	now := time.Now()
	claims := jwt.MapClaims{
		"user_id": userID,
		"typ":     TokenTypeAccess,
		"exp":     now.Add(accessTokenTTL()).Unix(), // short-lived
		"iat":     now.Unix(),
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
}

func GenerateRefreshToken(userID string) (string, time.Time, error) {
	secret, err := getJWTSecret()
	if err != nil {
		return "", time.Time{}, err
	}
	now := time.Now()
	expiresAt := now.Add(refreshTokenTTL())
	claims := jwt.MapClaims{
		"user_id": userID,
		"typ":     TokenTypeRefresh,
		"exp":     expiresAt.Unix(),
		"iat":     now.Unix(),
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

func AssertTokenType(claims jwt.MapClaims, expected string) bool {
	typ, _ := claims["typ"].(string)
	return typ == expected
}

// parseVerified parses and fully validates a token: HMAC-SHA256 signature
// method pinning (prevents alg confusion / "none" algorithm attacks),
// expiry, and secret verification.
func parseVerified(tokenString string, claims *Claims) error {
	secret, err := getJWTSecret()
	if err != nil {
		return err
	}

	token, err := jwt.ParseWithClaims(tokenString, claims, func(token *jwt.Token) (interface{}, error) {
		if token.Method != jwt.SigningMethodHS256 {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return secret, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
	if err != nil {
		return err
	}
	if !token.Valid {
		return errors.New("invalid token")
	}
	return nil
}

func ValidateToken(tokenString string) (string, error) {
	claims := &Claims{}
	if err := parseVerified(tokenString, claims); err != nil {
		return "", err
	}
	return claims.UserID, nil
}

func ValidateTokenClaims(tokenString string) (*Claims, error) {
	claims := &Claims{}
	if err := parseVerified(tokenString, claims); err != nil {
		return nil, err
	}
	return claims, nil
}
