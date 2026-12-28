package auth

import (
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/time/rate"
)

func RegisterRoutes(router chi.Router, h *handler) {
	// Brute-force protection for credential endpoints.
	credentialLimit := rateLimit(rate.Every(15*time.Second), 5) // ~4/min per IP
	oauthLimit := rateLimit(rate.Every(3*time.Second), 10)      // ~20/min per IP

	router.Route("/auth", func(r chi.Router) {
		r.With(credentialLimit).Post("/register", h.Register)
		r.With(credentialLimit).Post("/login", h.Login)
		r.With(credentialLimit).Post("/refresh", h.Refresh)
		r.With(oauthLimit).Get("/google", h.GoogleLogin)
		r.With(oauthLimit).Get("/callback", h.GoogleCallback)

		r.Post("/logout", h.Logout)

		r.With(AuthMiddleware).Get("/me", h.GetMe)
	})
}
