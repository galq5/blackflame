package server

import (
	"errors"
	"net/http"

	"github.com/galq/blackflame/internal/auth"
)

type credentials struct {
	Password string `json:"password"`
}

type passwordChange struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	session, authenticated, setupRequired := s.authState(r.Context(), r)
	response := map[string]any{
		"authenticated": authenticated,
		"setupRequired": setupRequired,
	}
	if session != nil {
		response["csrf"] = session.CSRF
		response["role"] = session.Role
		response["expiresAt"] = session.ExpiresAt
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !sameOriginRequest(r) {
		writeError(w, http.StatusForbidden, "invalid_origin", "cross-site setup requests are not allowed")
		return
	}
	configured, err := s.app.Auth.PasswordConfigured(r.Context())
	if err != nil {
		s.logger.Error("check password configuration", "error", err)
		writeError(w, http.StatusInternalServerError, "auth_unavailable", "authentication is temporarily unavailable")
		return
	}
	if configured {
		writeError(w, http.StatusConflict, "already_configured", "password is already configured")
		return
	}
	var payload credentials
	if !readJSON(w, r, &payload) {
		return
	}
	if len(payload.Password) < 8 {
		writeError(w, http.StatusBadRequest, "weak_password", "password must be at least 8 characters")
		return
	}
	if !s.app.Auth.AllowAttempt(clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many attempts; try again later")
		return
	}
	if err := s.app.Auth.SetPassword(r.Context(), payload.Password); err != nil {
		s.handleStoreError(w, err)
		return
	}
	s.app.Auth.ClearAttempts(clientIP(r))
	session, err := s.app.Auth.Login(r.Context(), payload.Password, clientIP(r))
	if err != nil {
		s.handleStoreError(w, err)
		return
	}
	s.setSessionCookie(w, r, session)
	writeJSON(w, http.StatusCreated, map[string]any{
		"authenticated": true,
		"csrf":          session.CSRF,
		"role":          session.Role,
		"expiresAt":     session.ExpiresAt,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !sameOriginRequest(r) {
		writeError(w, http.StatusForbidden, "invalid_origin", "cross-site login requests are not allowed")
		return
	}
	configured, err := s.app.Auth.PasswordConfigured(r.Context())
	if err != nil {
		s.logger.Error("check password configuration", "error", err)
		writeError(w, http.StatusInternalServerError, "auth_unavailable", "authentication is temporarily unavailable")
		return
	}
	if !configured {
		writeError(w, http.StatusConflict, "setup_required", "set an edit password before logging in")
		return
	}
	var payload credentials
	if !readJSON(w, r, &payload) {
		return
	}
	session, err := s.app.Auth.Login(r.Context(), payload.Password, clientIP(r))
	if err != nil {
		if errors.Is(err, auth.ErrInvalidPassword) {
			writeError(w, http.StatusUnauthorized, "invalid_password", "invalid password")
			return
		}
		s.handleStoreError(w, err)
		return
	}
	s.setSessionCookie(w, r, session)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"csrf":          session.CSRF,
		"role":          session.Role,
		"expiresAt":     session.ExpiresAt,
	})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if s.requireAdminMutation(w, r) == nil {
		return
	}
	var payload passwordChange
	if !readJSON(w, r, &payload) {
		return
	}
	if len(payload.NewPassword) < 8 {
		writeError(w, http.StatusBadRequest, "weak_password", "password must be at least 8 characters")
		return
	}
	if !s.app.Auth.AllowAttempt(clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many attempts; try again later")
		return
	}
	if err := s.app.Auth.ChangePassword(r.Context(), payload.CurrentPassword, payload.NewPassword); err != nil {
		s.handleStoreError(w, err)
		return
	}
	s.app.Auth.ClearAttempts(clientIP(r))
	s.clearSessionCookie(w, r)
	writeNoContent(w)
}

func (s *Server) handleLogoutAll(w http.ResponseWriter, r *http.Request) {
	if s.requireAdminMutation(w, r) == nil {
		return
	}
	if err := s.app.Auth.LogoutAll(r.Context()); err != nil {
		s.handleStoreError(w, err)
		return
	}
	s.clearSessionCookie(w, r)
	writeNoContent(w)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
		session, authErr := s.app.Auth.Authenticate(r.Context(), cookie.Value)
		if authErr == nil && session != nil {
			if !s.requireCSRF(w, r, session) {
				return
			}
		}
		_ = s.app.Auth.Logout(r.Context(), cookie.Value)
	}
	s.clearSessionCookie(w, r)
	writeNoContent(w)
}
