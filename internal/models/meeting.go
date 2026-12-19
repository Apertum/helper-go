package models

import "time"

// Статусы задачи обработки. Набор замкнут и совпадает с проверкой в схеме
// (migrations/000004_create_processing_tasks.up.sql): значение вне набора база не примет.
const (
	TaskCreated     = "created"
	TaskProcessing  = "processing"
	TaskTranscribed = "transcribed"
	TaskSummarized  = "summarized"
	TaskCompleted   = "completed"
	TaskFailed      = "failed"
)

// ReasonInterrupted — единый текст прерванной обработки: остановка процесса и разбор осиротевших задач
// называют причину одинаково, иначе состояние после падения нельзя отличить от состояния после остановки.
// Значение общее для хранилища и конвейера, поэтому живёт в модели, а не в одном из этих пакетов.
const ReasonInterrupted = "обработка прервана остановкой процесса"

// Поля моделей выровнены по раскладке: поле с указателем (строка, срез, time.Time) идёт раньше
// безымянного целого, иначе сборщик мусора сканирует лишние слова. Порядок полей задаёт и порядок
// ключей в JSON, поэтому он зафиксирован здесь и не меняется без причины.

// Meeting — встреча. Строка намеренно узкая: байты принятого файла живут в MeetingContent, чтобы
// обычные выборки не переносили содержимое.
type Meeting struct {
	// ID — идентификатор встречи, назначается схемой при вставке.
	ID string `json:"id"`
	// CreatedAt — момент создания встречи по часам базы.
	CreatedAt time.Time `json:"created_at"`
	// UserID — владелец встречи; назначается по проверенному токену, а не по данным запроса.
	UserID string `json:"user_id"`
	// SourceName — имя принятого файла после нормализации; служит подсказкой, а не путём на диске.
	SourceName string `json:"source_name"`
	// ContentType — тип содержания, объявленный отправителем и пропущенный белый списком.
	ContentType string `json:"content_type"`
	// SizeBytes — фактический размер принятых байтов.
	SizeBytes int64 `json:"size_bytes"`
}

// MeetingContent — принятые байты встречи. Содержимое наружу этой моделью не отдаётся: сериализация
// исключает поле, иначе выжимка или список встреч унёс бы файл целиком.
type MeetingContent struct {
	// MeetingID — встреча, которой принадлежат байты; он же первичный ключ таблицы.
	MeetingID string `json:"meeting_id"`
	// FileName — имя файла из формы, читается вместе с байтами для подписи результата mock-клиента.
	FileName string `json:"file_name"`
	// ContentType — объявленный тип содержания того же файла.
	ContentType string `json:"content_type"`
	// Payload — принятые байты файла. В JSON не попадает.
	Payload []byte `json:"-"`
}

// ProcessingTask — задача обработки встречи; она же элемент очереди.
type ProcessingTask struct {
	// ID — идентификатор задачи, назначается схемой при вставке.
	ID string `json:"id"`
	// CreatedAt — момент постановки задачи в очередь.
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt — момент последнего перехода статуса, по нему разбираются осиротевшие задачи.
	UpdatedAt time.Time `json:"updated_at"`
	// MeetingID — обрабатываемая встреча; не уникален в модели, уникальность обеспечивает схема.
	MeetingID string `json:"meeting_id"`
	// Status — один из статусов этого пакета.
	Status string `json:"status"`
	// FailReason — текст причины отказа; пуст, пока задача не оказалась в TaskFailed.
	FailReason string `json:"fail_reason,omitempty"`
}

// Transcript — расшифровка встречи; не более одной на встречу, повторная запись перезаписывает тело.
type Transcript struct {
	// MeetingID — встреча, к которой относится расшифровка.
	MeetingID string `json:"meeting_id"`
	// CreatedAt — момент записи результата.
	CreatedAt time.Time `json:"created_at"`
	// Body — текст расшифровки.
	Body string `json:"body"`
	// Provider — реализация клиента, получившая расшифровку.
	Provider string `json:"provider"`
}

// Summary — краткая выжимка встречи; не более одной на встречу.
type Summary struct {
	// MeetingID — встреча, к которой относится выжимка.
	MeetingID string `json:"meeting_id"`
	// CreatedAt — момент записи результата.
	CreatedAt time.Time `json:"created_at"`
	// Body — текст выжимки.
	Body string `json:"body"`
	// Provider — реализация клиента, получившая выжимку.
	Provider string `json:"provider"`
}

// StatusEvent — запись истории статусов задачи. Она неизменяема: переходы только добавляются,
// существующие записи никто не правит.
type StatusEvent struct {
	// TaskID — задача, чей статус изменился.
	TaskID string `json:"task_id"`
	// OccurredAt — момент перехода по часам базы.
	OccurredAt time.Time `json:"occurred_at"`
	// FromStatus — предыдущий статус; пуст у первой записи задачи.
	FromStatus string `json:"from_status,omitempty"`
	// ToStatus — новый статус.
	ToStatus string `json:"to_status"`
	// Reason — текстовое дополнение перехода: причина отказа или note об остановке.
	Reason string `json:"reason,omitempty"`
	// ID — порядковый номер записи, назначается схемой.
	ID int64 `json:"id"`
}
