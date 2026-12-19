// Package middleware содержит обработчики общего назначения и единый конверт ответа об ошибке.
package middleware

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/sirupsen/logrus"
)

// ContentTypeJSON — значение заголовка Content-Type для ответов с телом в JSON.
const ContentTypeJSON = "application/json"

// ErrorCode — тип кода ошибки, который попадает в конверт отказа.
type ErrorCode string

// Коды ошибок API. Каждый код отдаётся хотя бы одной веткой сервиса: необслуживаемых кодов в
// проекте не заводим.
const (
	ValidationErrorCode     ErrorCode = "VALIDATION_ERROR"
	NotFoundCode            ErrorCode = "NOT_FOUND"
	ServerErrorCode         ErrorCode = "SERVER_ERROR"
	ServiceUnavailableCode  ErrorCode = "SERVICE_UNAVAILABLE"
	AuthenticationErrorCode ErrorCode = "AUTHENTICATION_ERROR"
	ConflictCode            ErrorCode = "CONFLICT_ERROR"
	// PayloadTooLargeCode отдаётся за превышение предела принятого тела: текст конверта объясняет,
	// какой лимит применён.
	PayloadTooLargeCode ErrorCode = "PAYLOAD_TOO_LARGE"
	// ForbiddenCode зарезервирован под отказ в доступе к чужому ресурсу — он появится вместе с
	// ресурсом, которому такой отказ можно выразить. Маршрутами этого изменения не отдаётся.
	ForbiddenCode ErrorCode = "FORBIDDEN_ERROR"
)

// APIError — тело ответа об ошибке. Текст сообщения предназначен оператору, код — программе.
type APIError struct {
	Error string    `json:"error"`
	Code  ErrorCode `json:"code"`
}

// WriteJSON отправляет ответ с телом в JSON.
func WriteJSON(w http.ResponseWriter, status int, body any) error {
	w.Header().Set("Content-Type", ContentTypeJSON)
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(body); err != nil {
		return fmt.Errorf("запись ответа со статусом %d: %w", status, err)
	}

	return nil
}

// WriteError отправляет ответ об ошибке в общем конверте.
func WriteError(w http.ResponseWriter, status int, code ErrorCode, message string) error {
	return WriteJSON(w, status, APIError{Error: message, Code: code})
}

// WriteFailure отправляет ответ об ошибке там, где обрабатывать неудачу записи уже нечем: обработчик
// статус выбрал и вернуться ему некуда. Причина не отправить ответ остаётся в журнале.
func WriteFailure(w http.ResponseWriter, status int, code ErrorCode, message string) {
	if err := WriteError(w, status, code, message); err != nil {
		logrus.WithError(err).WithField("status", status).Error("не удалось отправить ответ об ошибке")
	}
}
