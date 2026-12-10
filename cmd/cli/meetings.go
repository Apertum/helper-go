package main

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"helper-go/internal/models"
)

// Ширины колонок выборок заданы кодом (design D5): список и поиск печатаются таблицей, и длинная выжимка
// не должна разъезжать по ширине терминала. Идентификатор встречи — UUID, под него отводится ровно его
// место, иначе таблица поедет на первом же идентификаторе.
const (
	cellIDRunes     = 36
	cellWhenRunes   = 19
	cellStatusRunes = 14
)

// keywordParam — имя параметра строки запроса поиска: то же, что читает обработчик сервиса
// (internal/handler/meeting_queries.go:146).
const keywordParam = "keyword"

// Ответы разбираются локальными структурами: обёртки ответов сервиса живут в слое бизнес-логики, который
// утилите не доступен (decisions.md §2.2), а строки выборок читаются те же, что отдаёт сервис, — теги
// взяты из internal/models, чтобы разъезд с фактической выдачей был виден тестом.
type (
	// intakeAnswer — результат приёма файла и результат повтора обработки: состав у них один и тот же
	// (internal/handler/meetings.go:139, internal/service/meeting_queries.go:84).
	intakeAnswer struct {
		MeetingID string `json:"meeting_id"`
		TaskID    string `json:"task_id"`
		Status    string `json:"status"`
	}

	listAnswer struct {
		Meetings []models.MeetingListItem `json:"meetings"`
		Limit    int                      `json:"limit"`
	}

	searchAnswer struct {
		Matches []models.MeetingMatch `json:"matches"`
		Limit   int                   `json:"limit"`
	}

	transcriptAnswer struct {
		MeetingID  string    `json:"meeting_id"`
		CreatedAt  time.Time `json:"created_at"`
		Transcript string    `json:"transcript"`
		Provider   string    `json:"provider"`
	}

	// questionRequest — тело вопроса: имя поля то же, что разбирает сервис с запретом неизвестных полей
	// (internal/handler/meeting_queries.go:47).
	questionRequest struct {
		Question string `json:"question"`
	}

	answerResponse struct {
		MeetingID string `json:"meeting_id"`
		Answer    string `json:"answer"`
	}
)

// load принимает файл встречи. Размер и доступность проверяются до запроса: передавать десятки мегабайт,
// чтобы узнать об отказе, смысла нет (design D10).
func (a *app) load(path string) error {
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return fmt.Errorf("файл %s недоступен: %w", path, err)
	case info.IsDir():
		return fmt.Errorf("%s — каталог, а не файл встречи", path)
	case info.Size() == 0:
		return fmt.Errorf("файл %s пуст: пустое содержимое сервис не примет", path)
	case info.Size() > uploadMaxBytes:
		return fmt.Errorf("файл %s весит %d байт, а предел загрузки %d: запрос не отправляется",
			path, info.Size(), uploadMaxBytes)
	}

	def, _ := findCommand(commandLoad)

	var answer intakeAnswer

	err = a.authorized(def, "", "", multipartFile(filepath.Clean(path)), &answer)
	if err != nil {
		return err
	}

	label(a.stdout, "встреча", answer.MeetingID)
	label(a.stdout, "задача", answer.TaskID)
	label(a.stdout, "статус", answer.Status)

	return nil
}

// list перечисляет свои встречи от новой к старой. Пустая выборка — обычное состояние нового
// пользователя: сообщение в поток диагностики и код успеха.
func (a *app) list() error {
	def, _ := findCommand(commandList)

	var answer listAnswer

	if err := a.authorized(def, "", "", nil, &answer); err != nil {
		return err
	}

	if len(answer.Meetings) == 0 {
		fmt.Fprintln(a.stderr, "встреч нет")

		return nil
	}

	rows := make([][]string, 0, len(answer.Meetings))
	for _, item := range answer.Meetings {
		rows = append(rows, []string{item.MeetingID, stamp(item.CreatedAt), item.Status, item.SourceName,
			item.SummaryBody})
	}

	columns := []column{
		{title: "идентификатор", width: cellIDRunes},
		{title: "создана", width: cellWhenRunes},
		{title: "статус", width: cellStatusRunes},
		{title: "файл", width: cellNameRunes},
		{title: "выжимка", width: cellSummaryRunes},
	}

	renderTable(a.stdout, columns, rows)
	warnTruncated(a.stderr, len(answer.Meetings), answer.Limit)

	return nil
}

// status отвечает за состояние обработки встречи, включая причину отказа, если она есть.
func (a *app) status(meetingID string) error {
	def, _ := findCommand(commandStatus)

	var answer models.MeetingStatus

	if err := a.authorized(def, meetingID, "", nil, &answer); err != nil {
		return err
	}

	label(a.stdout, "встреча", answer.MeetingID)
	label(a.stdout, "статус", answer.Status)
	label(a.stdout, "создана", stamp(answer.CreatedAt))
	label(a.stdout, "изменён", stamp(answer.StatusChangedAt))
	label(a.stdout, "причина отказа", answer.FailReason)

	return nil
}

// transcript печатает сохранённую расшифровку дословно: перенаправленный в файл вывод должен совпадать с
// ней, поэтому служебные строки — в поток диагностики.
func (a *app) transcript(meetingID string) error {
	def, _ := findCommand(commandGet)

	var answer transcriptAnswer

	if err := a.authorized(def, meetingID, "", nil, &answer); err != nil {
		return err
	}

	writeText(a.stdout, answer.Transcript)

	return nil
}

// find ищет слово в материалах своих встреч.
func (a *app) find(keyword string) error {
	def, _ := findCommand(commandFind)

	query := "?" + url.Values{keywordParam: []string{keyword}}.Encode()

	var answer searchAnswer

	if err := a.authorized(def, "", query, nil, &answer); err != nil {
		return err
	}

	if len(answer.Matches) == 0 {
		fmt.Fprintf(a.stderr, "совпадений нет: %s\n", keyword)

		return nil
	}

	rows := make([][]string, 0, len(answer.Matches))
	for _, item := range answer.Matches {
		rows = append(rows, []string{item.MeetingID, stamp(item.CreatedAt), item.Status, item.Excerpt})
	}

	columns := []column{
		{title: "идентификатор", width: cellIDRunes},
		{title: "создана", width: cellWhenRunes},
		{title: "статус", width: cellStatusRunes},
		{title: "фрагмент", width: cellExcerptRunes},
	}

	renderTable(a.stdout, columns, rows)
	warnTruncated(a.stderr, len(answer.Matches), answer.Limit)

	return nil
}

// ask задаёт вопрос по сохранённым материалам встречи и печатает ответ дословно. В отличие от
// транскрипции ответ — реплика диалога, поэтому завершается переводом строки: иначе следующая строка
// оболочки слипается с его последней строкой.
func (a *app) ask(meetingID, question string) error {
	def, _ := findCommand(commandChat)

	var answer answerResponse

	err := a.authorized(def, meetingID, "", jsonBody(questionRequest{Question: question}), &answer)
	if err != nil {
		return err
	}

	if answer.Answer == "" {
		return nil
	}

	fmt.Fprintln(a.stdout, answer.Answer)

	return nil
}

// retry возвращает завершённую ошибкой обработку в очередь. Отказ сервиса («повтор не требуется»)
// приходит его текстом из конверта — код возврата это не меняет: команда не выполнена.
func (a *app) retry(meetingID string) error {
	def, _ := findCommand(commandRetry)

	var answer intakeAnswer

	if err := a.authorized(def, meetingID, "", nil, &answer); err != nil {
		return err
	}

	label(a.stdout, "встреча", answer.MeetingID)
	label(a.stdout, "задача", answer.TaskID)
	label(a.stdout, "статус", answer.Status)

	return nil
}

// remove удаляет встречу вместе со связанными данными; успех сервиса — 204 без тела.
func (a *app) remove(meetingID string) error {
	def, _ := findCommand(commandDelete)

	if err := a.authorized(def, meetingID, "", nil, nil); err != nil {
		return err
	}

	fmt.Fprintf(a.stdout, "встреча %s удалена\n", meetingID)

	return nil
}

// writeText печатает дословный текст: вывод перенаправляют в файл, и содержимое не должно меняться —
// ни обрамлением, ни добавленными переносами.
func writeText(w io.Writer, text string) {
	if text == "" {
		return
	}

	fmt.Fprint(w, text)
}

// warnTruncated сообщает в поток диагностики, когда строк ровно столько, сколько позволил предел: без
// этого «показаны первые» неотличимо от «других нет».
func warnTruncated(w io.Writer, shown, limit int) {
	if limit <= 0 || shown < limit {
		return
	}

	fmt.Fprintf(w, "показаны первые %d строк: дальше сервис ничего не отдавал\n", shown)
}
