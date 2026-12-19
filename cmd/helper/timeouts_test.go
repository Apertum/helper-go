package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Значения таймаутов зафиксированы design D6; проверка констант сторожит их случайное изменение.
func TestServerTimeoutConstants(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 5*time.Second, readHeaderTimeout)
	assert.Equal(t, 30*time.Second, readTimeout)
	assert.Equal(t, 60*time.Second, writeTimeout)
	assert.Equal(t, 2*time.Minute, idleTimeout)
	assert.Equal(t, 15*time.Second, shutdownTimeout)

	srv := newServer(context.Background(), ":8080", http.NotFoundHandler())
	assert.Equal(t, readHeaderTimeout, srv.ReadHeaderTimeout)
	assert.Equal(t, readTimeout, srv.ReadTimeout)
	assert.Equal(t, writeTimeout, srv.WriteTimeout)
	assert.Equal(t, idleTimeout, srv.IdleTimeout)
}

// Три сценария спеки проигрываются на укороченных лимитах: ждать 30 и 60 с тест не должен. Поля те же,
// что задаёт newServer, поэтому проверяется их действие, а точные значения — предыдущим тестом.
func TestServerTimeoutsBehavior(t *testing.T) {
	t.Parallel()

	t.Run("недочитанные заголовки", func(t *testing.T) {
		t.Parallel()

		address := startTimedServer(t, okBody, func(srv *http.Server) { srv.ReadHeaderTimeout = 50 * time.Millisecond })

		conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", address)
		require.NoError(t, err)

		defer func() { _ = conn.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

		_, err = conn.Write([]byte("GET /slow HTTP/1.1\r\nHost: x"))
		require.NoError(t, err)

		require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

		_, err = bufio.NewReader(conn).ReadString('\n')
		assert.Error(t, err, "соединение с недочитанными заголовками закрывается")
	})

	t.Run("ответ дольше лимита записи", func(t *testing.T) {
		t.Parallel()

		address := startTimedServer(t, slowBody, func(srv *http.Server) { srv.WriteTimeout = 100 * time.Millisecond })

		resp, err := http.Get("http://" + address + "/slow") //nolint:noctx // запрос живёт до конца теста.
		if err == nil {
			defer func() { _ = resp.Body.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

			_, err = io.ReadAll(resp.Body)
		}

		assert.Error(t, err, "тело ответа обрезается на лимите записи")
	})

	t.Run("простой keep-alive", func(t *testing.T) {
		t.Parallel()

		address := startTimedServer(t, okBody, func(srv *http.Server) { srv.IdleTimeout = 50 * time.Millisecond })

		conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", address)
		require.NoError(t, err)

		defer func() { _ = conn.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

		_, err = fmt.Fprint(conn, "GET /slow HTTP/1.1\r\nHost: x\r\nConnection: keep-alive\r\n\r\n")
		require.NoError(t, err)

		answer, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)

		t.Cleanup(func() { _ = answer.Body.Close() }) //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

		require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

		_, err = bufio.NewReader(conn).ReadString('\n')
		assert.ErrorIs(t, err, io.EOF, "соединение в простое закрывает сервер")
	})
}

// Отсечка по таймауту жертвует соединением, но не процессом: следующий запрос обслуживается.
func TestServerKeepsAnsweringAfterTimeoutCut(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		limit func(*http.Server)
	}{
		{"заголовки", func(srv *http.Server) { srv.ReadHeaderTimeout = 50 * time.Millisecond }},
		{"запись", func(srv *http.Server) { srv.WriteTimeout = 100 * time.Millisecond }},
		{"простой", func(srv *http.Server) { srv.IdleTimeout = 50 * time.Millisecond }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			address := startTimedServer(t, slowBody, tc.limit)

			// Первый запрос заранее проблемный: его исход не проверяется, важен второй.
			resp, err := http.Get("http://" + address + "/slow") //nolint:noctx // запрос живёт до конца теста.
			if err == nil {
				_ = resp.Body.Close() //nolint:errdiscarded // Ответ пробного обращения закрывают сразу, его содержимое не разбирают.
			}

			next, err := http.Get("http://" + address + "/fast") //nolint:noctx // запрос живёт до конца теста.
			require.NoError(t, err)

			defer func() { _ = next.Body.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

			assert.Equal(t, http.StatusOK, next.StatusCode)
		})
	}
}

// slowBody пишет тело дольше ста миллисекунд, упираясь в укороченный лимит записи.
func slowBody(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)

	for range 8 {
		//nolint:errorreturn // Клиент ушёл во время медленной отдачи: писать дальше некуда.
		if _, err := w.Write([]byte("данные ")); err != nil {
			return
		}

		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}

		time.Sleep(40 * time.Millisecond)
	}
}

func okBody(w http.ResponseWriter) {
	_, _ = w.Write([]byte("ok")) //nolint:errdiscarded // Ответ тестового обработчика читает клиент, ошибке записи реагировать нечем.
}

// startTimedServer поднимает сервер newServer на свободном порту, предварительно применив limit, и
// останавливает его в Cleanup. Возвращает адрес для обращений теста.
func startTimedServer(t *testing.T, slow func(http.ResponseWriter), limit func(*http.Server)) string {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) { slow(w) })
	mux.HandleFunc("/fast", func(w http.ResponseWriter, _ *http.Request) { okBody(w) })

	srv := newServer(t.Context(), "", mux)
	limit(srv)

	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	//nolint:errdiscarded // Сервер останавливает Shutdown теста, http.ErrServerClosed — штатный исход.
	go func() { _ = srv.Serve(listener) }()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		_ = srv.Shutdown(ctx) //nolint:errdiscarded // Тестовый сервер останавливают в уборке, его отказ ни на что не влияет.
		_ = listener.Close()  //nolint:errdiscarded // Временный слушатель закрывают после теста.
	})

	return listener.Addr().String()
}
