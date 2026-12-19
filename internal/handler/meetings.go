package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"github.com/sirupsen/logrus"

	"helper-go/internal/middleware"
	"helper-go/internal/models"
)

// Лимиты приёма файла встречи заданы кодом и настройками не меняются (design D4, D9):
// содержимое буферизуется в памяти, поэтому размер ограничен явно, а одновременных загрузок — ровно
// столько, сколько выдерживает память процесса.
const (
	// MaxUploadBytes — предельный размер содержимого одного файла встречи.
	MaxUploadBytes = 32 << 20

	// uploadBodyOverhead — запас тела запроса над содержимым: границы части, заголовки формы, поле
	// имени. Без него файл ровно предельного размера не прошёл бы: форма всегда больше содержимого.
	uploadBodyOverhead = 1 << 16

	// uploadSlots — сколько загрузок буферизуется одновременно. Сверх этого слоты заняты и сервис
	// отвечает 503 вместо очереди в памяти или на диске.
	uploadSlots = 4

	// uploadFormField — единственное имя поля формы с содержимым встречи.
	uploadFormField = "file"

	// uploadFilenameMaxLen — предельная длина имени файла после нормализации: имя попадает в журнал и
	// в столбец source_name.
	uploadFilenameMaxLen = 255

	// uploadOperation — метка записей журнала этого обработчика: по ней записи находятся тестом.
	uploadOperation = "загрузка встречи"
)

// MIME-типы содержимого встреч: одно имя формата используется в белом списке, в опознавании по
// расширению и в таблице алиасов — иначе три списка начинают разъезжаться.
const (
	mimeMPEG = "audio/mpeg"
	mimeWAV  = "audio/wav"
	mimeMP4  = "audio/mp4"
	mimeWebM = "audio/webm"
)

// Имена полей журнала обработчика: по ним записи находят тесты и разбор журнала.
const (
	fieldOperation = "operation"
	fieldUserID    = "user_id"
)

// allowedContentTypes — белый список MIME-типов содержимого встреч. Тип берётся из части формы и
// сверяется со списком: запись в базу произвольного значения обернулась бы попыткой распознать
// непонятное содержимое речевым клиентом.
var allowedContentTypes = map[string]bool{
	mimeMPEG:     true,
	mimeWAV:      true,
	mimeMP4:      true,
	mimeWebM:     true,
	"text/plain": true,
}

// allowedFilenameExtensions — те же типы, опознанные по расширению имени: часть клиентов не объявляет
// MIME в части формы.
var allowedFilenameExtensions = map[string]string{
	".mp3":  mimeMPEG,
	".wav":  mimeWAV,
	".m4a":  mimeMP4,
	".webm": mimeWebM,
	".txt":  "text/plain",
}

// unnamedContentTypes — объявления типа, которые о содержимом ничего не говорят: часть с таким типом
// опознаётся по расширению имени. Go добавляет «application/octet-stream» сам, когда отправитель формат
// не назвал.
var unnamedContentTypes = map[string]bool{"": true, "application/octet-stream": true}

// contentTypeAliases — другие имена тех же форматов: их присылают клиенты со своими таблицами MIME,
// отличными от белого списка.
var contentTypeAliases = map[string]string{
	"audio/x-wav": mimeWAV,
	"audio/wave":  mimeWAV,
	"audio/mpeg3": mimeMPEG,
	"video/webm":  mimeWebM,
	"audio/x-m4a": mimeMP4,
	"audio/mp4a":  mimeMP4,
}

// uploadFormFieldErrors — причины отказа по содержимому формы; тексты открыты клиенту, значений полей
// не содержат.
var (
	errNotMultipart = errors.New("нужна multipart-форма с полем file")
	errEmptyUpload  = errors.New("получен пустой файл")
	errNoFileName   = errors.New("в части file нужно имя файла")
	errLongFileName = errors.New("имя файла длиннее допустимого")
	errUnknownType  = errors.New("тип содержания не входит в список разрешённых")
)

// MeetingIntake — узкий интерфейс потребителя: атомарно принять содержимое встречи вместе с задачей
// обработки. Реализация — repository.Meetings; о транзакциях этот пакет не знает.
type MeetingIntake interface {
	CreateWithContentAndTask(ctx context.Context, userID, sourceName, contentType string,
		payload []byte) (models.Meeting, models.ProcessingTask, error)
}

// uploadResponse — тело успешного ответа. Другого маршрута, которым подтвердили бы приём, в этом
// изменении нет, поэтому идентификаторы отдаются сразу: без них загрузку нельзя ни найти, ни
// отличить от чужой.
type uploadResponse struct {
	MeetingID string `json:"meeting_id"`
	TaskID    string `json:"task_id"`
	Status    string `json:"status"`
}

// Meetings — обработчик приёма файлов встреч.
type Meetings struct {
	intake MeetingIntake
	slots  chan struct{}

	mu       sync.Mutex
	stopping bool
}

// NewMeetings собирает обработчик приёма встреч.
func NewMeetings(intake MeetingIntake) *Meetings {
	return &Meetings{intake: intake, slots: make(chan struct{}, uploadSlots)}
}

// StopAccepting закрывает приём новых загрузок: фаза остановки зовёт её до завершения HTTP-сервера,
// чтобы начатые загрузки дособрались, а новые очереди на слоты не образовывались. Идемпотентна.
// Загрузка без свободного слота после этого отвечает 503 — повторить её клиент сможет следующим
// процессом.
func (h *Meetings) StopAccepting() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.stopping = true
}

// Upload принимает загруженный файл: `POST /api/v1/meetings` с полем `file` в multipart-форме.
//
// Содержимое читается целиком в память под пределом maxUploadBytes: байты нужны речевому клиенту,
// поэтому сохранить их всё равно пришлось бы, а временный файл стал бы дополнительным носителем
// записей разговоров. Владелец встречи берётся из проверенного токена — поля формы с идентификатором
// пользователя не читаются вовсе.
func (h *Meetings) Upload(w http.ResponseWriter, r *http.Request) {
	principal, found := middleware.Identity(r.Context())
	if !found {
		middleware.WriteFailure(w, http.StatusUnauthorized, middleware.AuthenticationErrorCode,
			middleware.AuthenticationFailureText)

		return
	}

	if !h.acceptSlot() {
		logrus.WithFields(logrus.Fields{fieldOperation: uploadOperation, fieldUserID: principal.ID}).
			Warn("загрузка встречи отклонена: слоты загрузки заняты")

		middleware.WriteFailure(w, http.StatusServiceUnavailable, middleware.ServiceUnavailableCode,
			"сервис занят, повторите загрузку позже")

		return
	}

	defer h.releaseSlot()

	upload, err := readMeetingUpload(w, r)

	var tooLarge *uploadTooLargeError

	switch {
	case errors.As(err, &tooLarge):
		logrus.WithFields(logrus.Fields{fieldOperation: uploadOperation, fieldUserID: principal.ID, "limit": MaxUploadBytes}).
			Warn("загрузка встречи отклонена: размер больше предела")

		middleware.WriteFailure(w, http.StatusRequestEntityTooLarge, middleware.PayloadTooLargeCode, tooLarge.Error())

		return
	case err != nil:
		rejectUpload(w, err.Error())

		return
	}

	meeting, task, err := h.intake.CreateWithContentAndTask(r.Context(), principal.ID,
		upload.fileName, upload.contentType, upload.payload)
	if err != nil {
		internalFailure(w, r, "приём встречи", err)

		return
	}

	logrus.WithFields(logrus.Fields{
		fieldOperation: uploadOperation,
		fieldUserID:    principal.ID,
		"meeting_id":   meeting.ID,
		"task_id":      task.ID,
		"bytes":        len(upload.payload),
		"type":         meeting.ContentType,
	}).Info("встреча принята, обработка поставлена в очередь")

	if writeErr := middleware.WriteJSON(w, http.StatusCreated, uploadResponse{
		MeetingID: meeting.ID,
		TaskID:    task.ID,
		Status:    models.TaskCreated,
	}); writeErr != nil {
		logrus.WithError(writeErr).Error("не удалось отправить ответ о приёме встречи")
	}
}

// acceptSlot занимает слот загрузки; false — приём закрыт либо все слоты заняты. Ожидания нет:
// висеть в очереди дольше срока запроса клиенту бесполезно, а удерживать соединение и буфер «на
// потом» — значит удвоить потребление памяти.
func (h *Meetings) acceptSlot() bool {
	h.mu.Lock()
	stopping := h.stopping
	h.mu.Unlock()

	if stopping {
		return false
	}

	select {
	case h.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (h *Meetings) releaseSlot() { <-h.slots }

// uploadTooLargeError — содержимое больше предела. Тип отличим, чтобы обработчик ответил 413, а не
// общего характера отказ по форме.
type uploadTooLargeError struct{ limit int }

func (e *uploadTooLargeError) Error() string {
	return fmt.Sprintf("размер файла превышает предел %d байт", e.limit)
}

// meetingUpload — разобранная загрузка: нормализованное имя, проверенный тип, содержимое.
type meetingUpload struct {
	fileName    string
	contentType string
	payload     []byte
}

// rejectUpload отдаёт отказ по форме запроса и оставляет причину в журнале: текст отказа общий,
// причина — в логе.
func rejectUpload(w http.ResponseWriter, reason string) {
	logrus.WithFields(logrus.Fields{fieldOperation: uploadOperation, "reason": reason}).
		Warn("загрузка встречи отклонена по форме запроса")

	middleware.WriteFailure(w, http.StatusBadRequest, middleware.ValidationErrorCode, reason)
}

// readMeetingUpload разбирает multipart-форму, читая не больше uploadBodyOverhead байт поверх предела
// содержимого: форма всегда немного больше самого файла, а неучтённое тело означало бы бесплатный
// способ выжать память процесса. Поля формы с идентификатором пользователя не читаются вовсе —
// владельцем встречи становится автор токена.
func readMeetingUpload(w http.ResponseWriter, r *http.Request) (meetingUpload, error) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	//nolint:errorreturn // Отказ один на любые виды битого Content-Type: важно, что это не multipart, а не почему разбор не вышел.
	if err != nil || !strings.EqualFold(mediaType, "multipart/form-data") || params["boundary"] == "" {
		return meetingUpload{}, errNotMultipart
	}

	reader := multipart.NewReader(http.MaxBytesReader(w, r.Body, int64(MaxUploadBytes+uploadBodyOverhead)),
		params["boundary"])

	for {
		part, nextErr := reader.NextPart()
		if nextErr != nil {
			return meetingUpload{}, uploadBodyError(nextErr)
		}

		upload, found, takeErr := takeMeetingFile(part)
		if found || takeErr != nil {
			return upload, takeErr
		}
	}
}

// takeMeetingFile читает одну часть формы: содержимое отдаёт только для поля file с именем файла,
// остальные части закрыты. Часть закрывает та же функция, что её читала: отложенный вызов внутри
// цикла накопил бы по закрытию на каждое служебное поле.
func takeMeetingFile(part *multipart.Part) (meetingUpload, bool, error) {
	defer func() { _ = part.Close() }() //nolint:errdiscarded // Часть формы уже прочитана, ошибке закрытия сообщать некуда.

	if part.FormName() != uploadFormField || part.FileName() == "" {
		return meetingUpload{}, false, nil
	}

	upload, err := readMeetingFile(part)

	return upload, err == nil, err
}

// readMeetingFile дочитывает часть с файлом: проверяет имя, размер и тип содержания.
func readMeetingFile(part *multipart.Part) (meetingUpload, error) {
	fileName := uploadFileName(part.FileName())

	switch {
	case fileName == "" || fileName == "." || fileName == ".." || fileName == "/" || fileName == `\`:
		return meetingUpload{}, errNoFileName
	case len(fileName) > uploadFilenameMaxLen:
		return meetingUpload{}, errLongFileName
	}

	// Плюс байт: по нему отличается «ровно предел» от «больше предела» без второго прохода по телу.
	payload, err := io.ReadAll(io.LimitReader(part, int64(MaxUploadBytes)+1))
	if err != nil {
		return meetingUpload{}, uploadBodyError(err)
	}

	switch {
	case len(payload) > MaxUploadBytes:
		return meetingUpload{}, &uploadTooLargeError{limit: MaxUploadBytes}
	case len(payload) == 0:
		return meetingUpload{}, errEmptyUpload
	}

	contentType, err := meetingContentType(part.Header.Get("Content-Type"), fileName)
	if err != nil {
		return meetingUpload{}, err
	}

	return meetingUpload{fileName: fileName, contentType: contentType, payload: payload}, nil
}

// uploadFileName оставляет из имени, присланного частью формы, только сам файл. Разделителями считаются
// и «/», и «\»: клиенты с Windows приходят с путём целиком, а filepath.Base на Linux обратный слэш
// разделителем не считает — иначе одно и то же имя дало бы разное имя встречи и разный тип содержания в
// зависимости от того, на какой ОС собран сервис.
func uploadFileName(raw string) string {
	return filepath.Base(strings.ReplaceAll(raw, `\`, "/"))
}

// meetingContentType определяет тип содержания принятой части по объявленному типу либо по расширению
// имени — как договорились с владельцем: достаточно, чтобы содержимое было опознано одним из способов.
// Расширение спасает клиентов, которые объявляют поток без указания формата (именно так отправляют
// файлы многие утилиты), а неизвестные и там, и там отвергаются: распознавание не должно разбирать
// неподписанное содержимое наугад.
func meetingContentType(declared, fileName string) (string, error) {
	if mediaType, known := canonicalContentType(declared); known {
		return mediaType, nil
	}

	if byName, known := allowedFilenameExtensions[strings.ToLower(filepath.Ext(fileName))]; known {
		return byName, nil
	}

	return "", errUnknownType
}

// canonicalContentType приводит объявленный частью формы тип к имени из белого списка: срезает
// параметры (`; charset=utf-8`) и сворачивает другие имена тех же форматов. Типы, которые о содержимом
// ничего не говорят, считаются неопознанными — решение тогда за расширением имени.
func canonicalContentType(declared string) (string, bool) {
	raw := strings.ToLower(strings.TrimSpace(declared))
	if unnamedContentTypes[raw] {
		return "", false
	}

	mediaType, _, err := mime.ParseMediaType(raw)
	//nolint:errorreturn // Ответ — признак «тип распознан»: вызывающему коду текст ошибки разбора не о чём говорить.
	if err != nil {
		return "", false
	}

	mediaType = strings.ToLower(mediaType)

	if canonical, aliased := contentTypeAliases[mediaType]; aliased {
		mediaType = canonical
	}

	return mediaType, allowedContentTypes[mediaType]
}

// uploadBodyError превращает обрыв тела за пределом в отличимый отказ по размеру; прочий сбой чтения
// означает испорченную форму.
func uploadBodyError(err error) error {
	//nolint:errdiscarded // Значение типа не нужно: важен сам факт, что отказ — превышение предела.
	if _, overSize := errors.AsType[*http.MaxBytesError](err); overSize {
		return &uploadTooLargeError{limit: MaxUploadBytes}
	}

	return errNotMultipart
}
