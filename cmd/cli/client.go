package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Границы запросов заданы кодом и настройками не меняются (design D8). Клиентский срок ожидания
// заведомо длиннее серверного writeTimeout (60 с, cmd/helper/main.go:34-38): зависание чаще оборвётся
// различимым отказом сервиса, чем молчаливым таймаутом утилиты. Вопросу и загрузке нужно бо́льшее:
// сервис сам ждёт ответа текстовой модели до 30 с (internal/service/meeting_queries.go:23), а содержимое
// файла может достигать предела всего запроса.
const (
	requestTimeout      = 30 * time.Second
	heavyRequestTimeout = 120 * time.Second

	// uploadMaxBytes — тот же предел содержимого, что у сервиса (internal/handler/meetings.go:26):
	// заведомо больший файл отсекается здесь, до передачи тела.
	uploadMaxBytes = 32 << 20

	// maxErrorBodyBytes — сколько неразобранного тела отказа показывается: отвечал мог и прокси, а не
	// сервис, и страницу ошибки шлюза целиком в терминал выкладывать незачем.
	maxErrorBodyBytes = 4 << 10

	// errorTextRunes — предельная длина текста отказа: одной строкой, чтобы не ломать вывод вокруг себя.
	errorTextRunes = 200

	statusUnauthorized = http.StatusUnauthorized
	statusNoContent    = http.StatusNoContent
	statusBadRequest   = http.StatusBadRequest
)

const (
	// apiPrefix — та же версия маршрутов, что объявляет сервис (cmd/helper/routes.go:17).
	apiPrefix = "/api/v1"

	// jsonContentType — единственный тип тела, который утилита отправляет кроме multipart.
	jsonContentType = "application/json"

	// uploadFormField — единственное имя поля формы, которое принимает сервис
	// (internal/handler/meetings.go:41).
	uploadFormField = "file"

	bearerPrefix = "Bearer "
)

// transport переиспользуется между запросами одного запуска: соединение держать полезно, а срока у
// транспорта нет — он ставится каждому запросу отдельно.
var transport = &http.Transport{
	Proxy:               http.ProxyFromEnvironment,
	MaxIdleConnsPerHost: 2,
	IdleConnTimeout:     30 * time.Second,
}

// serviceRefusalError — отказ сервиса, описанный его собственными словами: текст и код берутся из конверта
// {error, code} (internal/middleware/error.go:35-38). Когда телом оказался не он — отвечал прокси, а не
// сервис, — показывается исходное тело: выдумывать сервисную причину по одному коду состояния нельзя.
type serviceRefusalError struct {
	command     string
	path        string
	Description string `json:"error"`
	Code        string `json:"code"`
	raw         string
	status      int
}

func (r *serviceRefusalError) Error() string { return strings.TrimSpace(r.description()) }

// description — отказ для потока диагностики: команда, маршрут, состояние, код и текст сервиса.
func (r *serviceRefusalError) description() string {
	text := r.Description

	if text == "" {
		text = r.raw
	}

	if text == "" {
		text = "сервис причину не сообщил"
	}

	if r.Code == "" {
		return fmt.Sprintf("%s: запрос %s отклонён сервисом (HTTP %d): %s\n", r.command, r.path, r.status, text)
	}

	return fmt.Sprintf("%s: запрос %s отклонён сервисом (HTTP %d, код %s): %s\n", r.command, r.path, r.status,
		r.Code, text)
}

// transportError — запрос не дошёл: адрес недоступен, соединение сброшено, срок ожидания вышел. Адрес в
// тексте обязателен: без него неотличимо, куда именно не удалось постучаться.
type transportError struct {
	err     error
	command string
	address string
}

func (e transportError) Error() string {
	return fmt.Sprintf("%s: запрос к %s не выполнен: %v", e.command, e.address, e.err)
}

func (e transportError) Unwrap() error { return e.err }

// bodyFactory готовит тело запроса функцией, а не готовым читателем: после обновления токена запрос
// повторяется, и тело нужно собрать заново. Отрицательная длина означает передачу без известной длины.
type bodyFactory func() (reader io.Reader, contentType string, length int64, err error)

// jsonBody сериализует значение при каждой попытке: тело маленькое, а держать его байты рядом с вызовом
// смысла нет.
func jsonBody(value any) bodyFactory {
	return func() (io.Reader, string, int64, error) {
		data, err := json.Marshal(value)
		if err != nil {
			return nil, "", 0, fmt.Errorf("не удалось подготовить тело запроса: %w", err)
		}

		return bytes.NewReader(data), jsonContentType, int64(len(data)), nil
	}
}

// multipartFile отдаёт содержимое файла потоково: оно может достигать предела всего запроса, и собирать
// его в памяти утилите так же бессмысленно, как сервису буферизовать его целиком.
func multipartFile(path string) bodyFactory {
	return func() (io.Reader, string, int64, error) {
		file, err := os.Open(path)
		if err != nil {
			return nil, "", 0, fmt.Errorf("файл %s недоступен: %w", path, err)
		}

		reader, writer := io.Pipe()
		form := multipart.NewWriter(writer)

		go streamFile(file, form, filepath.Base(path), writer)

		return reader, form.FormDataContentType(), -1, nil
	}
}

// streamFile пишет содержимое файла в часть формы. Имя части — единственное, которое принимает сервис,
// имя файла берётся из пути; тип содержания частью не объявляется: сервис опознаёт его по расширению
// (internal/handler/meetings.go:69-71), и своя таблица MIME стала бы вторым местом, где форматы
// разъезжаются.
func streamFile(file *os.File, form *multipart.Writer, name string, writer *io.PipeWriter) {
	defer func() { _ = file.Close() }() //nolint:errdiscarded // Файл читался целиком, ошибке закрытия сообщать некуда.

	part, err := form.CreateFormFile(uploadFormField, name)
	if err != nil {
		writer.CloseWithError(err)

		return
	}

	if _, copyErr := io.Copy(part, file); copyErr != nil {
		writer.CloseWithError(copyErr)

		return
	}

	writer.CloseWithError(form.Close())
}

// send выполняет один запрос и возвращает ответ, тело которого ещё не читано. Ошибки сворачиваются в
// transportError с адресом сервиса, чтобы сбой соединения отличался от отказа сервиса.
func (a *app) send(command, method, path, token string, factory bodyFactory, timeout time.Duration) (*http.Response, error) {
	var (
		body        io.Reader
		contentType string
		length      int64
	)

	if factory != nil {
		var err error

		body, contentType, length, err = factory()
		if err != nil {
			return nil, err
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, method, a.settings.apiAddress+path, body)
	if err != nil {
		return nil, transportError{command: command, address: a.settings.apiAddress, err: err}
	}

	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}

	if length >= 0 {
		request.ContentLength = length
	}

	if token != "" {
		request.Header.Set("Authorization", bearerPrefix+token)
	}

	client := &http.Client{Transport: transport}

	response, err := client.Do(request)
	if err != nil {
		return nil, transportError{command: command, address: a.settings.apiAddress, err: err}
	}

	return response, nil
}

// outcome оформляет ответ: отказ — типом serviceRefusalError с текстом сервиса, успех — разбором тела в out,
// когда вызову нужен ответ. Пустое тело успеха (204) разбирать нечего, и это штатный исход.
func outcome(command, method, path string, response *http.Response, out any) error {
	if response.StatusCode >= statusBadRequest {
		return refusalOf(command, path, response)
	}

	if out == nil || response.StatusCode == statusNoContent {
		return nil
	}

	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		return fmt.Errorf("%s: ответ %s %s разобран ошибочно: %w", command, method, path, err)
	}

	return nil
}

// refusalOf читает тело отказа и превращает его в описание: конверт сервиса разбирается, всё остальное
// показывается как есть, сжатое в одну строку.
func refusalOf(command, path string, response *http.Response) *serviceRefusalError {
	refusal := &serviceRefusalError{command: command, path: path, status: response.StatusCode}

	data, err := io.ReadAll(io.LimitReader(response.Body, maxErrorBodyBytes))
	if err != nil {
		refusal.raw = fmt.Sprintf("тело отказа не удалось прочитать: %v", err)

		return refusal
	}

	refusal.raw = oneLine(data)

	//nolint:errorreturn // Тело уже сохранено в raw и показывается как есть: синтаксис JSON не меняет код возврата CLI.
	if err = json.Unmarshal(data, refusal); err != nil {
		return refusal
	}

	return refusal
}

// oneLine сжимает многострочное тело в одну строку и обрезает его: длинный вывод шлюза не должен
// заполнять собой терминал и съедать то, ради чего запускалась команда.
func oneLine(data []byte) string {
	collapsed := strings.Join(strings.Fields(string(data)), " ")

	runes := []rune(collapsed)
	if len(runes) <= errorTextRunes {
		return collapsed
	}

	return string(runes[:errorTextRunes]) + ellipsis
}

func closeBody(response *http.Response) {
	if response == nil || response.Body == nil {
		return
	}

	_ = response.Body.Close() //nolint:errdiscarded // Тело уже прочитано вызывающим кодом, ошибка закрытия не на что не влияет.
}

// drainBody вычитывает тело до конца: закрытие тела горутина-писец не освобождает, а недочитанное тело
// запроса, отдаваемого горутной в io.Pipe, держит эту горутину и открытый файл вечно. Вычитывание
// ограничено сроком ожидания запроса: transport даёт телу столько же времени, сколько самому запросу.
func drainBody(body io.Reader, timeout time.Duration) {
	if body == nil {
		return
	}

	deadline := time.NewTimer(timeout)
	defer func() { _ = deadline.Stop() }()

	done := make(chan struct{})

	go func() {
		defer close(done)

		_, _ = io.Copy(io.Discard, body) //nolint:errdiscarded // Тело уже не нужно: важно лишь, что горутина-писец освободилась.
	}()

	select {
	case <-done:
	case <-deadline.C:
	}
}
