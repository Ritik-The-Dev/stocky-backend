package service

import (
	"context"
	"errors"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Ritik-The-Dev/stocky-backend/internal/apierr"
)

// CreateUserInput is the payload for creating a user.
type CreateUserInput struct {
	Name  string
	Email string
}

// UserDTO is the public representation of a user.
type UserDTO struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"createdAt"`
}

// CreateUser registers a user. (Added so the API can be exercised end-to-end.)
func (s *Service) CreateUser(ctx context.Context, in CreateUserInput) (UserDTO, error) {
	name := strings.TrimSpace(in.Name)
	email := strings.ToLower(strings.TrimSpace(in.Email))

	if name == "" || len(name) > 120 {
		return UserDTO{}, apierr.BadRequest("INVALID_NAME", "name is required and must be at most 120 characters")
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || !strings.Contains(email, "@") {
		return UserDTO{}, apierr.BadRequest("INVALID_EMAIL", "email must be a valid email address")
	}

	var out UserDTO
	err = s.pool.QueryRow(ctx,
		`INSERT INTO users (name, email) VALUES ($1, $2)
		 RETURNING id::text, name, email, created_at`,
		name, email,
	).Scan(&out.ID, &out.Name, &out.Email, &out.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return UserDTO{}, apierr.Conflict("EMAIL_EXISTS", "a user with this email already exists")
		}
		return UserDTO{}, err
	}
	out.CreatedAt = out.CreatedAt.UTC()
	return out, nil
}

func ensureUserExists(ctx context.Context, q querier, userID string) error {
	var exists bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id = $1::text::uuid)`, userID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return apierr.NotFound("USER_NOT_FOUND", "user "+userID+" does not exist")
	}
	return nil
}

func parseUserID(raw string) (string, error) {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", apierr.BadRequest("INVALID_USER_ID", "userId must be a valid UUID")
	}
	return id.String(), nil
}

// isNoRows reports whether err is pgx.ErrNoRows.
func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }
