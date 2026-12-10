package llm

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testTranscript — текст заведомо длиннее минимального, чтобы сокращение было чем проверить.
const testTranscript = "обсудили план работ на неделю и распределили задачи между участниками команды"

// TestSummarizeShortensDeterministically проверяет три свойства выжимки: детерминированность,
// сокращение входа и воспроизводимость сравнения в тестах обработки.
func TestSummarizeShortensDeterministically(t *testing.T) {
	t.Parallel()

	client := New()

	first, err := client.Summarize(context.Background(), testTranscript)
	require.NoError(t, err)

	second, err := client.Summarize(context.Background(), testTranscript)
	require.NoError(t, err)

	assert.Equal(t, first, second)
	assert.Less(t, len([]rune(first)), len([]rune(testTranscript)), "выжимка обязана быть короче входа")
	assert.True(t, strings.HasPrefix(testTranscript, first), "выжимка обязана оставаться частью входа")
}

// TestSummarizeRejectsUnusableInput проверяет отказ на непригодном входе: пустом, пробельном и
// слишком коротком. Отказ выдаётся до имитации работы.
func TestSummarizeRejectsUnusableInput(t *testing.T) {
	t.Parallel()

	started := time.Now()

	for name, transcript := range map[string]string{
		"пустой":      "",
		"пробелы":     "   ",
		"один символ": "я",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			summary, err := New().Summarize(context.Background(), transcript)

			assert.Empty(t, summary)
			require.ErrorIs(t, err, ErrEmptyInput)
		})
	}

	assert.Less(t, time.Since(started), callDelay, "отказ не должен ждать имитацию поколения")
}

// TestSummarizeStopsOnContextCancel проверяет отмену.
func TestSummarizeStopsOnContextCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	summary, err := New().Summarize(ctx, testTranscript)

	assert.Empty(t, summary)
	require.ErrorIs(t, err, context.Canceled)
}

// TestAnswerIsDeterministicAndBounded проверяет ответ на вопрос: он собран из вопроса и контекста,
// повторим и не эхомит вход произвольной длиной.
func TestAnswerIsDeterministicAndBounded(t *testing.T) {
	t.Parallel()

	const question = "какие задачи взяли на себя участники"

	client := New()

	first, err := client.Answer(context.Background(), question, testTranscript)
	require.NoError(t, err)

	second, err := client.Answer(context.Background(), question, testTranscript)
	require.NoError(t, err)

	assert.Equal(t, first, second)
	assert.Contains(t, first, question)
	assert.Contains(t, first, "обсудили план работ")

	long, err := client.Answer(context.Background(), strings.Repeat("вопрос ", 40), strings.Repeat("контекст ", 60))
	require.NoError(t, err)
	assert.NotContains(t, long, strings.Repeat("контекст ", 20), "длинный контекст обязан ограничиваться")
	assert.Contains(t, long, "…")
}

// TestAnswerRejectsMissingParts проверяет, что для ответа нужны обе части: ни вопрос, ни контекст не
// могут быть пустыми — по пустому контексту утверждений нет.
func TestAnswerRejectsMissingParts(t *testing.T) {
	t.Parallel()

	for name, pair := range map[string][2]string{
		"без вопроса": {"", testTranscript},
		"без текста":  {"зачем?", "  "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			answer, err := New().Answer(context.Background(), pair[0], pair[1])

			assert.Empty(t, answer)
			require.ErrorIs(t, err, ErrEmptyInput)
		})
	}
}

// TestAnswerStopsOnDeadline проверяет превышение времени обращения.
func TestAnswerStopsOnDeadline(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()

	_, err := New().Answer(ctx, "зачем?", testTranscript)

	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestExcerptKeepsShortValues проверяет усечение по символам, а не по байтам: многосимвольные буквы
// не должны обрезаться посередине.
func TestExcerptKeepsShortValues(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "коротко", excerpt("коротко"))

	trimmed := excerpt(strings.Repeat("ы", answerLimit+10))

	assert.Len(t, []rune(trimmed), answerLimit+1)
	assert.True(t, strings.HasSuffix(trimmed, "…"))
}

// TestImplementsConsumerContract фиксирует соответствие контракту потребителя присваиванием:
// пакет реализации не импортирует пакет сервиса, поэтому проверка нужна здесь.
func TestImplementsConsumerContract(t *testing.T) {
	t.Parallel()

	var client interface {
		Summarize(ctx context.Context, transcript string) (string, error)
		Answer(ctx context.Context, question, contextText string) (string, error)
	} = New()

	require.NotNil(t, client)
	assert.Equal(t, "mock", Provider)
}
