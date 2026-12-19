package models

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUserMarshalOmitsPasswordHash проверяет, что представление пароля не попадает в JSON — поле
// закрыто тегом json:"-", поэтому проверка не зависит от того, какой хеш окажется в модели.
func TestUserMarshalOmitsPasswordHash(t *testing.T) {
	t.Parallel()

	const (
		id   = "3f2b1c9a-8d4e-4a6b-9c1d-2e5f7a8b9c0d"
		hash = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
	)

	body, err := json.Marshal(User{
		ID:           id,
		Login:        "ivan.petrov",
		PasswordHash: hash,
		CreatedAt:    time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)

	assert.NotContains(t, string(body), hash)
	assert.NotContains(t, string(body), "$2a$")
	assert.JSONEq(t, `{"id":"`+id+`","login":"ivan.petrov","created_at":"2026-12-01T12:00:00Z"}`, string(body))
}
