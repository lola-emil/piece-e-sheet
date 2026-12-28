package auth

import (
	"api/internal/respond"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

type handler struct {
	service AuthService
}

var googleOauthConfig *oauth2.Config

func InitOAuthConfig() error {
	googleOauthConfig = &oauth2.Config{
		RedirectURL:  os.Getenv("GOOGLE_REDIRECT_URL"),
		ClientID:     os.Getenv("GOOGLE_CLIENT_ID"),
		ClientSecret: os.Getenv("GOOGLE_CLIENT_SECRET"),
		Scopes:       []string{"openid", "profile", "email"},
		Endpoint:     google.Endpoint,
	}

	if googleOauthConfig.ClientID == "" ||
		googleOauthConfig.ClientSecret == "" ||
		googleOauthConfig.RedirectURL == "" {
		return errors.New("missing GOOGLE_CLIENT_ID / GOOGLE_CLIENT_SECRET / GOOGLE_REDIRECT_URL env vars")
	}
	log.Printf("OAuth configured with redirect: %s", googleOauthConfig.RedirectURL)
	return nil
}

// frontendBaseURL returns the validated frontend origin used for post-login
// redirects. Redirecting to an unvalidated value could be abused as an open
// redirect to exfiltrate session cookies, so when FRONTEND_URL is missing or
// malformed we serve a plain response instead of redirecting.
func frontendBaseURL() string {
	raw := os.Getenv("FRONTEND_URL")
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		log.Printf("ignoring invalid FRONTEND_URL: %q", raw)
		return ""
	}
	return u.String() + "/"
}

func NewAuthHandler(service AuthService) *handler {
	return &handler{service: service}
}

// decodeJSON reads at most 1 MiB of the request body and fails on trailing
// garbage, preventing memory abuse via oversized payloads.
func decodeJSON(r *http.Request, dst interface{}) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("unexpected trailing data in request body")
	}
	return nil
}

// writeAuthError maps known service errors to appropriate status codes without
// leaking internal error details to clients.
func writeAuthError(w http.ResponseWriter, fallback int, err error) {
	switch {
	case errors.Is(err, ErrInvalidCredentials):
		respond.Error(w, http.StatusUnauthorized, "Invalid email or password")
	case errors.Is(err, ErrEmailAlreadyExists):
		respond.Error(w, http.StatusConflict, "An account with this email already exists")
	default:
		log.Printf("[auth] internal error: %v", err)
		respond.Error(w, fallback, "Request failed")
	}
}

func (h *handler) Register(w http.ResponseWriter, r *http.Request) {
	var req RegisterRequest
	if err := decodeJSON(r, &req); err != nil {
		respond.Error(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if req.Email == "" || req.Password == "" || req.DisplayName == "" {
		respond.Error(w, http.StatusBadRequest, "All fields are required")
		return
	}

	res, err := h.service.Register(r.Context(), &req)
	if err != nil {
		writeAuthError(w, http.StatusInternalServerError, err)
		return
	}

	setAuthCookies(w, res.Token, res.RefreshToken, time.Now().Add(refreshTokenTTL()))
	respond.JSON(w, http.StatusCreated, res)
}

func (h *handler) Login(w http.ResponseWriter, r *http.Request) {
	var req LoginRequest
	if err := decodeJSON(r, &req); err != nil {
		respond.Error(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if req.Email == "" || req.Password == "" {
		respond.Error(w, http.StatusBadRequest, "Email and password are required")
		return
	}

	res, err := h.service.Login(r.Context(), &req)
	if err != nil {
		writeAuthError(w, http.StatusInternalServerError, err)
		return
	}

	setAuthCookies(w, res.Token, res.RefreshToken, time.Now().Add(refreshTokenTTL()))
	respond.JSON(w, http.StatusOK, res)
}

func (h *handler) GoogleLogin(w http.ResponseWriter, r *http.Request) {
	state, stateCookie, err := generateState()
	if err != nil {
		log.Printf("[OAuth] failed to build state: %v", err)
		respond.Error(w, http.StatusInternalServerError, "failed to start login flow")
		return
	}

	http.SetCookie(w, stateCookie)
	respond.JSON(w, http.StatusOK, map[string]string{
		"redirect_url": googleOauthConfig.AuthCodeURL(state),
	})
}

func (h *handler) Refresh(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	// A malformed/empty body is acceptable here: fall back to the cookie.
	if err := decodeJSON(r, &req); err != nil {
		req.RefreshToken = ""
	}
	// Prefer the HttpOnly refresh cookie when no token was sent in the body.
	if req.RefreshToken == "" {
		if cookie, err := r.Cookie(CookieRefresh); err == nil {
			req.RefreshToken = cookie.Value
		}
	}
	if req.RefreshToken == "" {
		respond.Error(w, http.StatusBadRequest, "refresh_token is required")
		return
	}

	session, err := h.service.RefreshSession(r.Context(), req.RefreshToken)
	if err != nil {
		clearAuthCookies(w)
		respond.Error(w, http.StatusUnauthorized, "invalid refresh token")
		return
	}

	setAuthCookies(w, session.Access, session.Refresh, session.RefreshExpires)
	respond.JSON(w, http.StatusOK, &AuthResponse{
		Token:        session.Access,
		RefreshToken: session.Refresh,
	})
}

func (h *handler) GoogleCallback(w http.ResponseWriter, r *http.Request) {
	if err := validateState(r, r.FormValue("state")); err != nil {
		log.Printf("[OAuth Callback] State validation failed: %v", err)
		http.Error(w, "Invalid or expired state", http.StatusUnauthorized)
		return
	}
	// The state cookie is single-use; expire it now.
	http.SetCookie(w, &http.Cookie{
		Name: CookieState, Value: "", Path: "/auth", MaxAge: -1,
		HttpOnly: true, Secure: isSecure(), SameSite: http.SameSiteLaxMode,
	})

	code := r.FormValue("code")
	if code == "" {
		googleError := r.FormValue("error")
		log.Printf("[OAuth Callback] Missing authorization code. Google error: %s", googleError)
		http.Error(w, "Authorization denied or failed", http.StatusBadRequest)
		return
	}

	token, err := googleOauthConfig.Exchange(r.Context(), code)
	if err != nil {
		log.Printf("[OAuth Callback] Token exchange failed: %v", err)
		http.Error(w, "Failed to exchange token", http.StatusInternalServerError)
		return
	}

	client := googleOauthConfig.Client(r.Context(), token)
	resp, err := client.Get("https://www.googleapis.com/oauth2/v2/userinfo")
	if err != nil {
		log.Printf("[OAuth Callback] Network error fetching userinfo: %v", err)
		http.Error(w, "Failed to get user info", http.StatusInternalServerError)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		log.Printf("[OAuth Callback] Google API returned status %d: %s", resp.StatusCode, string(bodyBytes))
		http.Error(w, "Failed to get user info from Google", http.StatusInternalServerError)
		return
	}

	var info UserInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info); err != nil {
		log.Printf("[OAuth Callback] JSON parse error: %v", err)
		http.Error(w, "Failed to parse user info", http.StatusInternalServerError)
		return
	}

	res, err := h.service.LoginWithGoogle(r.Context(), &info)
	if err != nil {
		log.Printf("[OAuth Callback] Service/DB error during login: %v", err)
		http.Error(w, "Login failed", http.StatusInternalServerError)
		return
	}

	setAuthCookies(w, res.Token, res.RefreshToken, time.Now().Add(refreshTokenTTL()))

	// Redirect only to the configured, validated frontend origin. If it is not
	// configured, respond without redirecting (never bounce the user's session
	// to an attacker-influenced destination).
	if redirect := frontendBaseURL(); redirect != "" {
		log.Printf("[OAuth Callback] Successfully logged in user id=%s", res.User.ID)
		http.Redirect(w, r, redirect, http.StatusFound)
		return
	}

	log.Printf("[OAuth Callback] Successfully logged in user id=%s (no FRONTEND_URL configured; not redirecting)", res.User.ID)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("Login successful. You can close this window."))
}

func (h *handler) GetMe(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserIDFromRequest(r)
	if !ok {
		respond.Error(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	user, err := h.service.GetMe(r.Context(), userID)
	if err != nil {
		log.Printf("[GetMe] internal error: %v", err)
		respond.Error(w, http.StatusInternalServerError, "Request failed")
		return
	}
	if user == nil {
		respond.Error(w, http.StatusNotFound, "User not found")
		return
	}

	respond.JSON(w, http.StatusOK, user)
}

func (h *handler) Logout(w http.ResponseWriter, r *http.Request) {
	// Revoke the server-side refresh session before clearing cookies.
	refreshToken := ""
	if cookie, err := r.Cookie(CookieRefresh); err == nil {
		refreshToken = cookie.Value
	}
	if err := h.service.Logout(r.Context(), refreshToken); err != nil {
		log.Printf("[Logout] failed to revoke refresh token: %v", err)
	}
	clearAuthCookies(w)
	respond.JSON(w, http.StatusOK, map[string]string{"message": "Logged out"})
}
