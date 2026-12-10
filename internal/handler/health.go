// Package handler содержит HTTP-обработчики сервиса.
package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/sirupsen/logrus"

	"helper-go/internal/database"
	"helper-go/internal/middleware"
)

// pinger — зависимость проверки готовности от базы. Интерфейс объявлен у потребителя и намеренно
// узкий: хендлеру нужен только ping с возможностью отменить проверку по таймауту.
type pinger interface {
	PingContext(ctx context.Context) error
}

// requestTimeout ограничивает проверку готовности: отклик о готовности не должен зависеть от того,
// сколько клиент готов ждать. Значение общее с проверкой доступности при старте.
const requestTimeout = database.PingTimeout

// Health отвечает 200, если база отвечает, и 503 с причиной — если нет.
//
// Причина формулируется категорией отказа: строка подключения и её части в ответ не попадают.
func Health(db pinger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()

		if err := db.PingContext(ctx); err != nil {
			logrus.WithError(err).Error("проверка готовности: база данных недоступна")

			writeErr := middleware.WriteError(w, http.StatusServiceUnavailable,
				middleware.ServiceUnavailableCode, healthFailureReason(err))
			if writeErr != nil {
				logrus.WithError(writeErr).Error("проверка готовности: не удалось отправить ответ")
			}

			return
		}

		w.WriteHeader(http.StatusOK)
	}
}

// healthFailureReason переводит ошибку в категорию без технических деталей соединения.
func healthFailureReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "проверка доступности базы данных не уложилась в отведённое время"
	}

	return "база данных не отвечает"
}
