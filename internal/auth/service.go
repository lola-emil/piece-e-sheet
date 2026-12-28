package auth

import (
	"api/internal/user"
	"context"
	"errors"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrEmailAlreadyExists = errors.New("an account with this email already exists")
	ErrUserNotFound       = errors.New("user not found")
)

type service struct {
	authRepo AuthRepository
	userRepo user.UserRepository
}

type AuthService interface {
	Register(ctx context.Context, req *RegisterRequest) (*AuthResponse, error)
	Login(ctx context.Context, req *LoginRequest) (*AuthResponse, error)
	LoginWithGoogle(ctx context.Context, info *UserInfo) (*AuthResponse, error)
	RefreshSession(ctx context.Context, refreshToken string) (*Session, error)
	Logout(ctx context.Context, refreshToken string) error
	GetMe(ctx context.Context, userID string) (*user.User, error)
}

func NewAuthService(authRepo AuthRepository, userRepo user.UserRepository) AuthService {
	return &service{authRepo: authRepo, userRepo: userRepo}
}

// issueSession creates an access/refresh token pair and persists the (hashed)
// refresh token so it can be validated and revoked server-side.
func (s *service) issueSession(ctx context.Context, userID string) (*Session, error) {
	access, err := GenerateToken(userID)
	if err != nil {
		return nil, err
	}
	refresh, expiresAt, err := GenerateRefreshToken(userID)
	if err != nil {
		return nil, err
	}
	if err := s.authRepo.StoreRefreshToken(ctx, userID, hashToken(refresh), expiresAt); err != nil {
		return nil, err
	}
	return &Session{Access: access, Refresh: refresh, RefreshExpires: expiresAt}, nil
}

func (s *service) Register(ctx context.Context, req *RegisterRequest) (*AuthResponse, error) {
	existing, err := s.authRepo.FindByEmail(ctx, req.Email)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, ErrEmailAlreadyExists
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}

	user := &User{
		Email:       strings.ToLower(strings.TrimSpace(req.Email)),
		DisplayName: req.DisplayName,
		Password:    string(hashedPassword),
	}

	err = s.authRepo.CreateUser(ctx, user)
	if err != nil {
		return nil, err
	}

	session, err := s.issueSession(ctx, user.ID)
	if err != nil {
		return nil, err
	}

	user.Password = ""

	return &AuthResponse{
		User:         *user,
		Token:        session.Access,
		RefreshToken: session.Refresh,
	}, nil
}

func (s *service) Login(ctx context.Context, req *LoginRequest) (*AuthResponse, error) {
	user, err := s.authRepo.FindByEmail(ctx, strings.ToLower(strings.TrimSpace(req.Email)))
	if err != nil {
		return nil, err
	}
	// Same generic error for unknown user / wrong password / passwordless
	// account to avoid leaking which emails are registered.
	if user == nil {
		return nil, ErrInvalidCredentials
	}
	// Accounts created via Google have no password; never compare against an
	// empty/NULL hash, which would make bcrypt accept arbitrary input paths.
	if user.Password == "" {
		return nil, ErrInvalidCredentials
	}

	if err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(req.Password)); err != nil {
		return nil, ErrInvalidCredentials
	}

	session, err := s.issueSession(ctx, user.ID)
	if err != nil {
		return nil, err
	}

	user.Password = ""
	return &AuthResponse{
		User:         *user,
		Token:        session.Access,
		RefreshToken: session.Refresh,
	}, nil
}

func (s *service) LoginWithGoogle(ctx context.Context, info *UserInfo) (*AuthResponse, error) {
	// Only trust verified Google addresses; otherwise anyone could claim an
	// unverified address and take over the matching local account.
	if !info.VerifiedEmail {
		return nil, errors.New("google account email is not verified")
	}

	email := strings.ToLower(strings.TrimSpace(info.Email))
	user, err := s.authRepo.FindByEmail(ctx, email)
	if err != nil {
		return nil, err
	}
	if user == nil {
		user = &User{
			Email:       email,
			DisplayName: info.Name,
			// add GoogleID/Picture columns to User if you want proper linking
		}
		if err := s.authRepo.CreateUser(ctx, user); err != nil {
			return nil, err
		}
	}

	session, err := s.issueSession(ctx, user.ID)
	if err != nil {
		return nil, err
	}

	user.Password = ""
	return &AuthResponse{User: *user, Token: session.Access, RefreshToken: session.Refresh}, nil
}

// RefreshSession validates the refresh token signature AND its server-side
// record, rotates it (one-time use), and returns a new session.
func (s *service) RefreshSession(ctx context.Context, refreshToken string) (*Session, error) {
	claims, err := ValidateTokenClaims(refreshToken)
	if err != nil || claims.Type != TokenTypeRefresh {
		return nil, errors.New("invalid refresh token")
	}

	stored, err := s.authRepo.GetRefreshToken(ctx, hashToken(refreshToken))
	if err != nil {
		return nil, err
	}
	if stored == nil || stored.Revoked || time.Now().After(stored.ExpiresAt) {
		return nil, errors.New("invalid refresh token")
	}

	// Rotate: revoke the presented token before issuing the replacement.
	if err := s.authRepo.RevokeRefreshToken(ctx, hashToken(refreshToken)); err != nil {
		return nil, err
	}

	return s.issueSession(ctx, claims.UserID)
}

// Logout revokes the presented refresh token so the session cannot be renewed.
func (s *service) Logout(ctx context.Context, refreshToken string) error {
	if refreshToken == "" {
		return nil
	}
	return s.authRepo.RevokeRefreshToken(ctx, hashToken(refreshToken))
}

func (s *service) GetMe(ctx context.Context, userID string) (*user.User, error) {
	return s.userRepo.FindByID(ctx, userID)
}
