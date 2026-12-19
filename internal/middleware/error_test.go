package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteErrorEnvelope(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()

	require.NoError(t, WriteError(rec, http.StatusUnprocessableEntity, ValidationErrorCode, "нужен файл встречи в формате wav"))

	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	//nolint:testifylint // сравнивается заголовок, а не JSON-тело: правило сработало на имени константы.
	assert.Equal(t, ContentTypeJSON, rec.Header().Get("Content-Type"))

	var got APIError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, APIError{Error: "нужен файл встречи в формате wav", Code: ValidationErrorCode}, got)
}

func TestWriteJSONBody(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()

	require.NoError(t, WriteJSON(rec, http.StatusOK, APIError{Error: "проверка пройдена", Code: ""}))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"error":"проверка пройдена","code":""}`, rec.Body.String())
}

// TestErrorCodesSerialization проверяет, что каждый код изменения сериализуется тем же значением,
// которое ожидают клиенты и документация.
func TestErrorCodesSerialization(t *testing.T) {
	t.Parallel()

	tests := []struct {
		code   ErrorCode
		status int
		json   string
	}{
		{code: AuthenticationErrorCode, status: http.StatusUnauthorized, json: `"AUTHENTICATION_ERROR"`},
		{code: ConflictCode, status: http.StatusConflict, json: `"CONFLICT_ERROR"`},
		{code: ForbiddenCode, status: http.StatusForbidden, json: `"FORBIDDEN_ERROR"`},
	}

	for _, tc := range tests {
		rec := httptest.NewRecorder()

		require.NoError(t, WriteError(rec, tc.status, tc.code, "сообщение"))

		assert.Equal(t, tc.status, rec.Code)
		assert.Contains(t, rec.Body.String(), tc.json)

		var got APIError
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, tc.code, got.Code)
	}
}
