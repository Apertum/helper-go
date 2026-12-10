package middleware

import (
	"net/http"

	"github.com/sirupsen/logrus"
)

// Recover превращает панику обработчика в ответ 500 в общем конверте и не даёт процессу упасть.
//
// Собственный восстановитель нужен вместо chi Recoverer: тот отдаёт пустой текст, а клиент обязан
// получать тот же конверт, что и при остальных ошибках.
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}

			logrus.WithFields(logrus.Fields{
				"panic": recovered,
				"path":  r.URL.Path,
			}).Error("обработчик завершился паникой")

			if err := WriteError(w, http.StatusInternalServerError, ServerErrorCode, "внутренняя ошибка сервиса"); err != nil {
				logrus.WithError(err).Error("не удалось отправить ответ об ошибке")
			}
		}()

		next.ServeHTTP(w, r)
	})
}
