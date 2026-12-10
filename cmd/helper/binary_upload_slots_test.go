package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/testdb"
)

// Проверка 6.8 спеки concurrency-verification: превышение слотов приёма загрузки отвергается настоящим
// HTTP-стеком собранного процесса — сервер, промежуточные слои, живой конвейер и живая база. Дешёвая
// юнит-проверка обработчика без базы (TestUploadRejectsWhenSlotsBusy) остаётся первой линией.
//
// Слот занят от входа в обработчик до окончания ответа. Держатель — сырое соединение с запросом
// Transfer-Encoding: chunked: отправлены заголовок и несколько частей тела, терминальная нулевая
// часть не отправляется никогда, поэтому сервер считает запрос незавершённым, а обработчик стоит
// в чтении формы — слот занят. Ждать признаков держателей в журнале нельзя: обработчик молчит, пока
// читает тело, — это нормальное состояние, а не зависание. Занятие слота происходит при разборе
// заголовка, поэтому достаточно короткой выдержки после открытия четырёх соединений. Серверный
// readTimeout (30 с) рвёт незавершённые чтения, вся проверка укладывается в секунды. Для соединений
// проверки транспорт намеренно без клиентских таймаутов.
//
// Схема: четыре держателя занимают все uploadSlots слотов; пятая загрузка обязана получить различимый
// отказ 503 немедленно — очереди нет. После обрыва держателей повтор загрузки обязан пройти: обрыв
// соединения возвращает слоты. Держатели обрываются до чтения формы, строк в базе не оставляют,
// поэтому принятых встреч ровно одна — повторная.
func TestBuiltBinaryRejectsUploadsOverSlots(t *testing.T) {
	t.Parallel()

	dsn := mustTestDatabaseDSN(t)

	var (
		binary   = mustBuildHelper(t)
		address  = freeAddress(t)
		login    = fmt.Sprintf("slots-%d", time.Now().UnixNano())
		password = "binary-test-password-1"
		problem  string
		rejected uploadOutcome
		repeat   uploadOutcome
		counts   runCounts
	)

	transport := &http.Transport{}

	t.Cleanup(transport.CloseIdleConnections)

	client := &http.Client{Transport: transport}

	holders := make([]*slowUpload, 0, uploadSlotCount)

	result := mustRunHelperWithWork(t, binary, address, dsn, migrationsDir(t), func(baseURL string) {
		token, err := registerAndLogin(baseURL, login, password)
		if err != nil {
			problem = err.Error()

			return
		}

		defer func() {
			for _, holder := range holders {
				holder.abort()
			}
		}()

		for i := range uploadSlotCount {
			holder, startErr := startHeldUpload(t.Context(), baseURL, token, fmt.Sprintf("слот-%d.mp3", i))
			if startErr != nil {
				problem = fmt.Errorf("загрузка %d не открыта: %w", i, startErr).Error()

				return
			}

			holders = append(holders, holder)
		}

		// Выдержка заменяет синхронизацию: сервер принимает соединения и входит в обработчики
		// асинхронно, а наблюдаемого признака занятия слота у держателей нет по построению.
		time.Sleep(uploadSlotsSettle)

		rejected.status, rejected.body, err = postPlainUpload(client, baseURL, token, "сверх-лимита.mp3", []byte("пятое содержимое"))
		if err != nil {
			problem = err.Error()

			return
		}

		// Держатели освобождаются закрытием соединений — слот возвращается завершением запроса.
		// Освобождение асинхронно, поэтому повтор повторяется до исчезновения отказа занятости:
		// проверяется восстановление приёма, а не время освобождения.
		for _, holder := range holders {
			holder.abort()
		}

		deadline := time.Now().Add(readTimeout)

		for {
			repeat.status, repeat.body, err = postPlainUpload(client, baseURL, token, "повтор.mp3", []byte("шестое содержимое"))
			if err != nil {
				problem = err.Error()

				return
			}

			if repeat.status != http.StatusServiceUnavailable || time.Now().After(deadline) {
				break
			}

			time.Sleep(uploadPolling)
		}

		holders = holders[:0]

		counts, err = countRunRows(dsn)
		if err != nil {
			problem = err.Error()
		}
	})

	require.Emptyf(t, problem, "проверка не состоялась; журнал процесса: %s", result.log)
	require.Equal(t, 0, result.code, "штатная остановка даёт код 0: %s", result.log)

	require.Equal(t, http.StatusServiceUnavailable, rejected.status,
		"загрузка сверх слотов обязана получить различимый отказ: %s", rejected.body)

	var envelope struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}

	require.NoError(t, json.Unmarshal([]byte(rejected.body), &envelope))
	assert.Equal(t, "SERVICE_UNAVAILABLE", envelope.Code)
	assert.NotEmpty(t, envelope.Error, "отказ обязан называть причину")

	assert.Equal(t, http.StatusCreated, repeat.status,
		"приём после освобождения слотов обязан восстановиться: %s", repeat.body)

	// Держатели оборваны до końca чтения формы и до записи в базу — строк не оставляют; отказ 503
	// строк не оставляет тоже. Принята ровно повторная загрузка.
	assert.Equal(t, 1, counts.meetings, "встреч столько, сколько принято")
	assert.Equal(t, 1, counts.tasks, "задач столько, сколько принято")
	assert.Equal(t, 1, counts.contents, "содержимого столько, сколько принято")

	cleanupRunMeetings(t, dsn, login)
}

// uploadSlotCount — число слотов приёма обработчика (handler.uploadSlots). Проверка занимает ровно
// столько слотов; расхождение удвоило бы время теста.
const uploadSlotCount = 4

// uploadPath — адрес приёма загрузки: его используют и сырые держатели, и обычные загрузки.
const uploadPath = "/api/v1/meetings"

// Параметры держателей: содержимое отдаётся частями по 32 КиБ (восемь частей — 256 КиБ, как в
// отладочном зонде), между частями пауза, терминальная часть не отправляется. Выдержка после
// открытия держателей покроет вход четырёх обработчиков в занятие слотов.
const (
	uploadHoldChunk   = 32 << 10
	uploadHoldParts   = 8
	uploadHoldPause   = 10 * time.Millisecond
	uploadSlotsSettle = 500 * time.Millisecond
)

// uploadOutcome — статус и текст ответа одной загрузки.
type uploadOutcome struct {
	status int
	body   string
}

// runCounts — снимок числа строк встреч, задач и содержимого в схеме прогона.
type runCounts struct {
	meetings int
	tasks    int
	contents int
}

// slowUpload — незавершённая загрузка, удерживающая слот приёма: части тела отправлены,
// терминальная часть — нет.
type slowUpload struct {
	conn net.Conn
	stop chan struct{}
	done chan struct{}
}

// abort обрывает соединение держателя: запрос завершается ошибкой чтения, слот освобождается.
// Ожидание завершения горатины гарантирует: после abort держатель слот уже не держит.
func (u *slowUpload) abort() {
	close(u.stop)
	_ = u.conn.Close() //nolint:errdiscarded // Соединение обрывают намеренно: держатель слота обязан получить отказ чтения.

	<-u.done
}

// heldBoundarySeq нумерует границы держателей, чтобы четыре формы одного прогона не совпадали.
var heldBoundarySeq atomic.Int64

// startHeldUpload открывает загрузку в обход клиентского буфера HTTP: сырое соединение, запрос
// Transfer-Encoding: chunked, заголовок и несколько частей тела отправляются сразу, терминальная
// нулевая часть — никогда. Сервер считает тело незавершённым, обработчик стоит в чтении формы и
// держит слот до обрыва соединения. Ошибку записи горатина считает досрочным завершением: держать
// соединение дальше смысла нет, трубу рвёт abort.
func startHeldUpload(ctx context.Context, baseURL, token, fileName string) (*slowUpload, error) {
	boundary := fmt.Sprintf("heldslot%d", heldBoundarySeq.Add(1))
	contentType := "multipart/form-data; boundary=" + boundary

	chunks := heldUploadChunks(boundary, fileName)

	target, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}

	conn, err := new(net.Dialer).DialContext(ctx, "tcp", target.Host)
	if err != nil {
		return nil, err
	}

	request := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: %s\r\n"+
		"Authorization: Bearer %s\r\nTransfer-Encoding: chunked\r\n\r\n",
		uploadPath, target.Host, contentType, token)

	if _, writeErr := conn.Write([]byte(request)); writeErr != nil {
		_ = conn.Close() //nolint:errdiscarded // Отказ записи уже возвращён тесту, соединение закрывают без проверки.

		return nil, writeErr
	}

	holder := &slowUpload{conn: conn, stop: make(chan struct{}), done: make(chan struct{})}

	go func() {
		defer close(holder.done)

		streamHeldChunks(conn, chunks, holder.stop)
	}()

	return holder, nil
}

// heldUploadChunks — части незавершённой multipart-формы в framing chunked: заголовок файла и
// содержимое, без терминальной нулевой части — сервер обязан остаться в чтении тела.
func heldUploadChunks(boundary, fileName string) [][]byte {
	partHead := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"file\"; filename=\"" +
		fileName + "\"\r\nContent-Type: audio/mpeg\r\n\r\n"

	chunks := make([][]byte, 0, 1+uploadHoldParts)

	chunks = append(chunks, chunkFrame([]byte(partHead)))

	unit := bytes.Repeat([]byte("д"), uploadHoldChunk)

	for range uploadHoldParts {
		chunks = append(chunks, chunkFrame(unit))
	}

	return chunks
}

// chunkFrame оборачивает байты в часть chunked: длина шестнадцатеричной строкой, данные, CRLF.
func chunkFrame(payload []byte) []byte {
	frame := fmt.Sprintf("%x\r\n", len(payload))

	out := make([]byte, 0, len(frame)+len(payload)+2)
	out = append(out, frame...)
	out = append(out, payload...)

	return append(out, '\r', '\n')
}

// streamHeldChunks доставляет части с паузами и ждёт abort: форма незавершена, обработчик держит
// слот до конца чтения или обрыва. Пробуждение по stop обязательна: без него горатина спала бы
// до закрытия соединения, а abort ждал её завершения.
func streamHeldChunks(conn net.Conn, chunks [][]byte, stop <-chan struct{}) {
	for _, chunk := range chunks {
		select {
		case <-stop:
			return
		default:
		}

		//nolint:errorreturn // Сервер закрыл соединение раньше: этот обрыв проверки и ждут.
		if _, err := conn.Write(chunk); err != nil {
			return
		}

		select {
		case <-stop:
			return
		case <-time.After(uploadHoldPause):
		}
	}

	<-stop
}

// postPlainUpload — обычная загрузка целиком: используется для загрузки сверх лимита и повтора.
func postPlainUpload(client *http.Client, baseURL, token, fileName string, payload []byte) (statusCode int, responseBody string, callErr error) {
	var body bytes.Buffer

	writer := multipart.NewWriter(&body)

	part, err := writer.CreateFormFile("file", fileName)
	if err != nil {
		return 0, "", err
	}

	if _, err = part.Write(payload); err != nil {
		return 0, "", err
	}

	if err = writer.Close(); err != nil {
		return 0, "", err
	}

	// Ограничение чтения тела снимается: проверка изучает поведение обработчика со слотами, а не
	// защиту сервера по срокам; держатели висят дольше readTimeout по построению.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+uploadPath, &body)
	if err != nil {
		return 0, "", err
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}

	defer func() { _ = resp.Body.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	text, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", err
	}

	return resp.StatusCode, string(text), nil
}

// countRunRows считает строки встреч, задач и содержимого в схеме прогона.
func countRunRows(dsn string) (runCounts, error) {
	db, err := openTestDB(dsn)
	if err != nil {
		return runCounts{}, err
	}

	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var counts runCounts

	if err = db.QueryRowContext(ctx, "SELECT count(*) FROM meetings").Scan(&counts.meetings); err != nil {
		return counts, err
	}

	if err = db.QueryRowContext(ctx, "SELECT count(*) FROM processing_tasks").Scan(&counts.tasks); err != nil {
		return counts, err
	}

	if err = db.QueryRowContext(ctx, "SELECT count(*) FROM meeting_contents").Scan(&counts.contents); err != nil {
		return counts, err
	}

	return counts, nil
}

// cleanupRunMeetings убирает встречи и учётную запись прогона: в режиме предоставленной схемы
// таблица общая, оставляться ничего не должно.
func cleanupRunMeetings(t *testing.T, dsn, login string) {
	t.Helper()

	db, err := openTestDB(dsn)
	require.NoError(t, err)

	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	require.NoError(t, testdb.DeleteMeetingsOfUser(ctx, db, login))
	require.NoError(t, testdb.DeleteUser(ctx, db, login))
}
