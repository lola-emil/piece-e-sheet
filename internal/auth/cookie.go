package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	CookieAccess  = "access_token"
	CookieRefresh = "refresh_token"
	CookieState   = "oauthstate"
)

func isSecure() bool { return os.Getenv("APP_ENV") == "production" }

// setAuthCookies writes the session cookies. MaxAge is derived from the real
// token expirations so the browser never keeps a refresh cookie longer than
// the server considers the session valid (and vice versa).
func setAuthCookies(w http.ResponseWriter, access string, refresh string, refreshExpires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieAccess,
		Value:    access,
		Path:     "/",
		MaxAge:   int(accessTokenTTL().Seconds()),
		HttpOnly: true,
		Secure:   isSecure(),
		SameSite: http.SameSiteLaxMode,
	})

	maxAge := int(time.Until(refreshExpires).Seconds())
	if maxAge <= 0 {
		maxAge = int(refreshTokenTTL().Seconds())
	}
	http.SetCookie(w, &http.Cookie{
		Name:     CookieRefresh,
		Value:    refresh,
		Path:     "/auth/refresh",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   isSecure(),
		SameSite: http.SameSiteLaxMode,
	})
}

func clearAuthCookies(w http.ResponseWriter) {
	for name, path := range map[string]string{
		CookieAccess:  "/",
		CookieRefresh: "/auth/refresh",
	} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     path,
			MaxAge:   -1,
			HttpOnly: true,
			Secure:   isSecure(),
			SameSite: http.SameSiteLaxMode,
		})
	}
}

// stateSecret returns the HMAC key used to sign OAuth state values. It is
// resolved at call time (after InitJWTSecret has run) instead of at package
// init, when environment variables were not loaded yet.
func stateSecret() ([]byte, error) { return getJWTSecret() }

// generateState returns a signed CSRF-protection state value and the HttpOnly
// cookie that must accompany it. validateState requires BOTH the query
// parameter and the cookie to be present and to match, which makes cross-site
// request forgery through the OAuth flow ineffective.
func generateState() (string, *http.Cookie, error) {
	secret, err := stateSecret()
	if err != nil {
		return "", nil, err
	}

	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", nil, err
	}
	// Format: nonce.expiry_timestamp.hmac_signature
	expiry := time.Now().Add(5 * time.Minute)
	payload := hex.EncodeToString(nonce) + "." + strconv.FormatInt(expiry.Unix(), 10)

	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	signed := payload + "." + hex.EncodeToString(mac.Sum(nil))

	cookieValue := hashToken(signed) // store only a digest in the cookie

	return signed, &http.Cookie{
		Name:     CookieState,
		Value:    cookieValue,
		Path:     "/auth",
		Expires:  expiry,
		MaxAge:   int(time.Until(expiry).Seconds()),
		HttpOnly: true,
		Secure:   isSecure(),
		SameSite: http.SameSiteLaxMode,
	}, nil
}

// validateState checks the signature/expiry of the state returned by the
// provider AND that its digest matches the value stored in the HttpOnly cookie.
func validateState(r *http.Request, state string) error {
	secret, err := stateSecret()
	if err != nil {
		return err
	}

	if state == "" {
		return errors.New("missing oauth state")
	}

	parts := strings.Split(state, ".")
	if len(parts) != 3 {
		return errors.New("malformed oauth state")
	}

	// Verify HMAC signature first (constant-time compare).
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	expectedSig := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expectedSig), []byte(parts[2])) {
		return errors.New("invalid oauth state signature")
	}

	// Check expiry.
	expiry, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() > expiry {
		return errors.New("expired oauth state")
	}

	// Bind the state to this browser via the HttpOnly cookie.
	cookie, err := r.Cookie(CookieState)
	if err != nil || cookie.Value == "" {
		return errors.New("missing oauth state cookie")
	}
	if !hmac.Equal([]byte(cookie.Value), []byte(hashToken(state))) {
		return errors.New("oauth state mismatch")
	}

	return nil
}
