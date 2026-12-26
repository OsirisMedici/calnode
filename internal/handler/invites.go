package handler

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/uid"
)

const inviteDuration = 7 * 24 * time.Hour

func hashInviteToken(raw string) string {
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:])
}

// CreateInvite handles POST /v1/invites — admin generates an invite link for an email.
func (h *Handler) CreateInvite(w http.ResponseWriter, r *http.Request) {
	admin, ok := userFromContext(r.Context())
	if !ok || !admin.IsAdmin {
		h.writeError(w, http.StatusForbidden, "admin access required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	if addr, err := mail.ParseAddress(req.Email); err != nil || addr.Address != req.Email {
		h.writeError(w, http.StatusBadRequest, "a valid email address is required")
		return
	}
	h.issueInvite(w, r, admin, req.Email, "")
}

// ResendInvite reissues an unused link. Only the exact invite that was selected
// may be replaced, so a concurrent revoke or claim cannot be undone.
func (h *Handler) ResendInvite(w http.ResponseWriter, r *http.Request) {
	admin, ok := userFromContext(r.Context())
	if !ok || !admin.IsAdmin {
		h.writeError(w, http.StatusForbidden, "admin access required")
		return
	}
	h.issueInvite(w, r, admin, "", r.PathValue("id"))
}

func (h *Handler) issueInvite(w http.ResponseWriter, r *http.Request, admin AuthUser, email, priorID string) {
	ctx := r.Context()
	fail := func(err error) {
		h.logger.ErrorContext(ctx, "invite: issue", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		fail(err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	if priorID != "" {
		err := tx.QueryRowContext(ctx, `SELECT email FROM invite_tokens WHERE id=? AND used_at IS NULL`, priorID).Scan(&email)
		if errors.Is(err, sql.ErrNoRows) {
			h.writeError(w, http.StatusNotFound, "invite not found or already used")
			return
		}
		if err != nil {
			fail(err)
			return
		}
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE email=? COLLATE NOCASE)`, email).Scan(&exists); err != nil {
		fail(err)
		return
	}
	if exists {
		h.writeError(w, http.StatusConflict, "a user with this email already exists")
		return
	}
	// A failed insertion must leave the previous link usable.
	if _, err := tx.ExecContext(ctx, `DELETE FROM invite_tokens WHERE email=? COLLATE NOCASE AND used_at IS NULL`, email); err != nil {
		fail(err)
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		fail(err)
		return
	}
	token := hex.EncodeToString(raw)
	id := uid.New()
	expiresAt := time.Now().UTC().Add(inviteDuration).Format(time.RFC3339)
	result, err := tx.ExecContext(ctx, `INSERT INTO invite_tokens(id,email,token_hash,created_by,expires_at)
  SELECT ?,?,?,id,? FROM users WHERE id=? AND is_admin=1 AND archived_at IS NULL`, id, email, hashInviteToken(token), expiresAt, admin.ID)
	if err != nil {
		fail(err)
		return
	}
	if n, _ := result.RowsAffected(); n != 1 {
		h.writeError(w, http.StatusForbidden, "admin access required")
		return
	}
	if err := tx.Commit(); err != nil {
		fail(err)
		return
	}

	inviteURL := h.baseURL + "/admin/invite/" + token
	sent := false
	if h.isEmailEnabled() {
		err := h.mailer.Send(ctx, mailer.Message{
			To:      []string{email},
			Subject: "You've been invited to Calnode",
			Text: "You've been invited to join Calnode by " + admin.Name + ".\n\n" +
				"Click the link below to set up your account. The link expires in 7 days " +
				"and is locked to this email address.\n\n" + inviteURL + "\n\n" +
				"If you weren't expecting this invite, you can safely ignore this email.",
		})
		sent = err == nil
	}
	status := http.StatusCreated
	if priorID != "" {
		status = http.StatusOK
	}
	w.Header().Set("Cache-Control", "no-store")
	h.writeJSON(w, status, map[string]any{
		"id": id, "email": email, "invite_url": inviteURL, "expires_at": expiresAt, "email_sent": sent,
		"note": "This link expires in 7 days and creates an account for " + email + ". Keep it private.",
	})
}

// ListInvites handles GET /v1/invites — returns all pending (unused, non-expired) invites.
func (h *Handler) ListInvites(w http.ResponseWriter, r *http.Request) {
	admin, ok := userFromContext(r.Context())
	if !ok || !admin.IsAdmin {
		h.writeError(w, http.StatusForbidden, "admin access required")
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	rows, err := h.db.QueryContext(r.Context(), `
		SELECT id, email, expires_at, created_by
		FROM invite_tokens
		WHERE used_at IS NULL AND expires_at > ?
		ORDER BY expires_at ASC`, now)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list invites: query", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer rows.Close()

	type invite struct {
		ID        string `json:"id"`
		Email     string `json:"email"`
		ExpiresAt string `json:"expires_at"`
		CreatedBy string `json:"created_by"`
	}
	var out []invite
	for rows.Next() {
		var inv invite
		if err := rows.Scan(&inv.ID, &inv.Email, &inv.ExpiresAt, &inv.CreatedBy); err != nil {
			continue
		}
		out = append(out, inv)
	}
	if out == nil {
		out = []invite{}
	}
	h.writeJSON(w, http.StatusOK, out)
}

// RevokeInvite handles DELETE /v1/invites/{id} — admin cancels a pending invite.
func (h *Handler) RevokeInvite(w http.ResponseWriter, r *http.Request) {
	admin, ok := userFromContext(r.Context())
	if !ok || !admin.IsAdmin {
		h.writeError(w, http.StatusForbidden, "admin access required")
		return
	}
	id := r.PathValue("id")
	res, err := h.db.ExecContext(r.Context(),
		`DELETE FROM invite_tokens WHERE id = ? AND used_at IS NULL`, id)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "revoke invite: delete", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		h.writeError(w, http.StatusNotFound, "invite not found or already used")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// GetInvite handles GET /v1/invites/{token} — public. Validates the token and
// returns the locked email so the claim form can pre-fill it.
func (h *Handler) GetInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token := r.PathValue("token")
	tokenHash := hashInviteToken(token)
	now := time.Now().UTC().Format(time.RFC3339)

	var id, email string
	err := h.db.QueryRowContext(r.Context(), `
		SELECT id, email FROM invite_tokens
		WHERE token_hash = ? AND used_at IS NULL AND expires_at > ?`,
		tokenHash, now).Scan(&id, &email)
	if err != nil {
		h.writeError(w, http.StatusNotFound, "invite not found or expired")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"id": id, "email": email})
}

// ClaimInvite handles POST /v1/invites/{token}/claim — public. Creates the user
// account from a valid invite token.
func (h *Handler) ClaimInvite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	tokenHash := hashInviteToken(token)
	now := time.Now().UTC().Format(time.RFC3339)

	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var req struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		Timezone string `json:"timezone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || req.Password == "" {
		h.writeError(w, http.StatusBadRequest, "name and password are required")
		return
	}
	if msg := validatePassword(req.Password); msg != "" {
		h.writeError(w, http.StatusBadRequest, msg)
		return
	}
	if req.Timezone == "" {
		req.Timezone = "UTC"
	}
	if _, err := time.LoadLocation(req.Timezone); err != nil || req.Timezone == "Local" {
		h.writeError(w, http.StatusBadRequest, "invalid timezone")
		return
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "claim invite: begin tx", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer tx.Rollback() //nolint:errcheck

	var inviteID, email string
	if err := tx.QueryRowContext(r.Context(), `
		SELECT id, email FROM invite_tokens
		WHERE token_hash = ? AND used_at IS NULL AND expires_at > ?`,
		tokenHash, now).Scan(&inviteID, &email); err != nil {
		h.writeError(w, http.StatusNotFound, "invite not found or expired")
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "claim invite: bcrypt", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	userID := uid.New()
	if _, err := tx.ExecContext(r.Context(), `
		INSERT INTO users (id, email, name, iana_timezone, is_admin, email_login, password_hash)
		VALUES (?, ?, ?, ?, 0, 1, ?)`,
		userID, email, req.Name, req.Timezone, string(hash)); err != nil {
		h.logger.ErrorContext(r.Context(), "claim invite: insert user", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	if _, err := tx.ExecContext(r.Context(),
		`UPDATE invite_tokens SET used_at = ? WHERE id = ?`, now, inviteID); err != nil {
		h.logger.ErrorContext(r.Context(), "claim invite: mark used", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	if err := tx.Commit(); err != nil {
		h.logger.ErrorContext(r.Context(), "claim invite: commit", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	if err := h.createSession(r.Context(), w, userID); err != nil {
		h.logger.ErrorContext(r.Context(), "claim invite: create session", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	h.writeJSON(w, http.StatusCreated, map[string]any{
		"user_id": userID,
		"email":   email,
		"name":    req.Name,
	})
}
