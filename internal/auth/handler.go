package auth

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Handler struct {
	db     *pgxpool.Pool
	tokens *TokenManager
}

func NewHandler(db *pgxpool.Pool, tokens *TokenManager) *Handler {
	return &Handler{db: db, tokens: tokens}
}

type registerRequest struct {
	Name     string `json:"name"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type authResponse struct {
	UserID      string `json:"user_id"`
	Role        Role   `json:"role"`
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresAt   string `json:"expires_at"`
}

type errorResponse struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(dst); err != nil {
		return err
	}

	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("request must contain only one JSON object")
	}

	return nil
}

func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{"Invalid JSON body"})
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))

	if req.Name == "" || len(req.Name) > 120 {
		writeJSON(w, http.StatusBadRequest, errorResponse{"Name is required"})
		return
	}
	if req.Email == "" || len(req.Email) > 254 || !strings.Contains(req.Email, "@") {
		writeJSON(w, http.StatusBadRequest, errorResponse{"A valid email is required"})
		return
	}

	passwordHash, err := HashPassword(req.Password)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{err.Error()})
		return
	}

	tx, err := h.db.Begin(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"Could not create account"})
		return
	}
	defer tx.Rollback(r.Context())

	userID := uuid.New()

	_, err = tx.Exec(r.Context(), `
		INSERT INTO users (id, role, name, email, password_hash)
		VALUES ($1, 'customer', $2, $3, $4)
	`, userID, req.Name, req.Email, passwordHash)
	if err != nil {
		writeJSON(w, http.StatusConflict, errorResponse{"An account with this email may already exist"})
		return
	}

	_, err = tx.Exec(r.Context(), `
		INSERT INTO customers (user_id) VALUES ($1)
	`, userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"Could not create customer profile"})
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"Could not create account"})
		return
	}

	h.issueToken(w, userID, RoleCustomer)
}

func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{"Invalid JSON body"})
		return
	}

	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"Email and password are required"})
		return
	}

	var userID uuid.UUID
	var role Role
	var passwordHash *string

	err := h.db.QueryRow(r.Context(), `
		SELECT id, role, password_hash
		FROM users
		WHERE LOWER(email) = $1
	`, email).Scan(&userID, &role, &passwordHash)

	if err != nil || passwordHash == nil {
		writeJSON(w, http.StatusUnauthorized, errorResponse{"Invalid email or password"})
		return
	}

	valid, err := VerifyPassword(*passwordHash, req.Password)
	if err != nil || !valid {
		writeJSON(w, http.StatusUnauthorized, errorResponse{"Invalid email or password"})
		return
	}

	h.issueToken(w, userID, role)
}

func (h *Handler) issueToken(w http.ResponseWriter, userID uuid.UUID, role Role) {
	token, expiresAt, err := h.tokens.Issue(userID, role)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"Could not issue access token"})
		return
	}

	writeJSON(w, http.StatusOK, authResponse{
		UserID:      userID.String(),
		Role:        role,
		AccessToken: token,
		TokenType:   "Bearer",
		ExpiresAt:   expiresAt.UTC().Format("2006-01-02T15:04:05Z"),
	})
}
