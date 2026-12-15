package main

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Тела ответов авторизации разбираются своей структурой: слой бизнес-логики сервиса утилите недоступен
// (decisions.md §2.2), а поля взяты те же, что отдаёт сервис (internal/handler/auth.go:36-64).

// authResponse — результат регистрации, входа и обновления пары токенов.
type authResponse struct {
	ID               string `json:"id"`
	Login            string `json:"login"`
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	AccessExpiresIn  int64  `json:"expires_in"`
	RefreshExpiresIn int64  `json:"refresh_expires_in"`
}

// credentials — тело регистрации и входа; refreshRequest — тело обновления: маршрут публичный, поэтому
// обновляющий токен едет в теле, а не в заголовке Authorization (internal/handler/auth.go:49-51).
type (
	credentials struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}

	refreshRequest struct {
		RefreshToken string `json:"refresh_token"`
	}
)

// commandRefresh — маршрут обновления пары токенов. Пользователю такой командой не предлагается:
// утилита обновляет пару сама, а описание запроса держится тем же способом, что и остальные.
const commandRefresh = "refresh"

var refreshRoute = commandDef{name: commandRefresh, method: http.MethodPost, path: "/auth/refresh"}

// sessionFiles — единственное хранилище сеанса утилиты.
var sessionFiles sessionStore

// toSession превращает ответ сервиса в сохраняемый сеанс: срок жизни токена доступа приходит секундами и
// пересчитывается в момент по локальным часам — на их расхождение с сервисными заложен запас (tokenSkew).
func (r authResponse) toSession(now time.Time) session {
	value := session{Login: r.Login, AccessToken: r.AccessToken, RefreshToken: r.RefreshToken}

	if r.AccessExpiresIn > 0 {
		value.AccessExpiresAt = now.Add(time.Duration(r.AccessExpiresIn) * time.Second)
	}

	return value
}

// start регистрирует учётную запись и сохраняет её первый сеанс.
func (a *app) start() error {
	def, _ := findCommand(commandStart)

	login, password, err := a.collectCredentials(def.name)
	if err != nil {
		return err
	}

	var issued authResponse

	err = a.anonymous(def, jsonBody(credentials{Login: login, Password: password}), &issued)
	if err != nil {
		return err
	}

	issued.Login = login

	return a.saveSession(issued, "учётная запись создана, сеанс сохранён")
}

// logIn входит и заменяет сохранённый сеанс: прежняя пара после нового входа бесполезна.
func (a *app) logIn() error {
	def, _ := findCommand(commandLogin)

	login, password, err := a.collectCredentials(def.name)
	if err != nil {
		return err
	}

	var issued authResponse

	err = a.anonymous(def, jsonBody(credentials{Login: login, Password: password}), &issued)
	if err != nil {
		return err
	}

	issued.Login = login

	return a.saveSession(issued, "вход выполнен, сеанс сохранён")
}

// logOut завершает сеанс утилиты: уведомляет сервис и удаляет локальные токены. Сервис выходом ничего не
// отзывает (internal/service/auth.go:176-180), поэтому локальный файл — единственная вещь, которую эта
// команда действительно меняет; меняет она её независимо от ответа сервиса.
func (a *app) logOut() error {
	def, _ := findCommand(commandLogout)

	stored, err := sessionFiles.read()
	if errors.Is(err, errNoSession) {
		fmt.Fprintln(a.stderr, "сохранённого сеанса нет — выходить не из чего")

		return nil
	}

	if err != nil {
		return err
	}

	requestErr := a.logOutRequest(def, stored)

	if err = sessionFiles.remove(); err != nil {
		return joinErrors(requestErr, err)
	}

	var refusal *serviceRefusalError

	switch {
	case requestErr == nil:
		fmt.Fprintln(a.stderr, "сеанс завершён: локальные токены удалены")

		return nil
	case errors.As(requestErr, &refusal):
		fmt.Fprintf(a.stderr, "%sсервис не принял завершение сеанса — на сервисе оно ничего не отзывает, "+
			"локальные токены удалены\n", refusal.description())

		return nil
	default:
		return fmt.Errorf("%w; локальные токены удалены", requestErr)
	}
}

// logOutRequest отправляет выход: просроченный токен доступа сначала обновляется тем же порядком, что у
// команд встреч, иначе завершение сеанса падало бы именно там, где пользователь наводит порядок после
// долгого перерыва.
func (a *app) logOutRequest(def commandDef, stored session) error {
	token := stored.AccessToken

	if stored.accessExpired(time.Now()) {
		updated, err := a.refresh(def.name, stored)
		if err != nil {
			return err
		}

		token = updated.AccessToken
	}

	path := def.route("")

	response, err := a.send(def.name, def.method, path, token, nil, requestTimeout)
	if err != nil {
		return err
	}

	defer closeBody(response)

	return outcome(def.name, def.method, path, response, nil)
}

// collectCredentials собирает данные учётной записи: логин из настроек или сеанса, затем пароль с
// терминала. Проверяется до запроса и то, что сеанс куда положить: создать учётную запись, ключи от
// которой негде сохранить, хуже, чем не создать вовсе.
func (a *app) collectCredentials(command string) (login, password string, err error) {
	login, err = a.accountLogin(command)
	if err != nil {
		return "", "", err
	}

	if err = sessionFiles.ensureWritable(); err != nil {
		return "", "", err
	}

	password, err = a.readPassword(command, login)
	if err != nil {
		return "", "", err
	}

	return login, password, nil
}

// anonymous выполняет запрос маршруту, которому сеанс не нужен: регистрация, вход, обновление пары.
func (a *app) anonymous(def commandDef, factory bodyFactory, out any) error {
	path := def.route("")

	response, err := a.send(def.name, def.method, path, "", factory, requestTimeout)
	if err != nil {
		return err
	}

	defer closeBody(response)

	return outcome(def.name, def.method, path, response, out)
}

// authorized выполняет запрос команды с токеном доступа. Просроченная пара обновляется до запроса, а
// отказ с кодом авторизации — ровно один раз после него: вторая попытка отправила бы те же токены.
func (a *app) authorized(def commandDef, meetingID, query string, factory bodyFactory, out any) error {
	stored, err := sessionFiles.read()
	if err != nil {
		return err
	}

	path := def.route(meetingID) + query

	timeout := requestTimeout
	if def.heavy() {
		timeout = heavyRequestTimeout
	}

	token := stored.AccessToken

	if stored.accessExpired(time.Now()) {
		if stored, err = a.refresh(def.name, stored); err != nil {
			return err
		}

		token = stored.AccessToken
	}

	response, err := a.send(def.name, def.method, path, token, factory, timeout)
	if err != nil {
		return err
	}

	if response.StatusCode != statusUnauthorized {
		defer closeBody(response)

		return outcome(def.name, def.method, path, response, out)
	}

	// Тело отказа вычитывается до закрытия: тело запроса загрузки отдаётся горутной, пишущей в io.Pipe, и
	// если transport не успеет его вычитать, закрытие тела эту горутину не освобождает — повтор загрузки
	// оставлял бы в процессу висящую горутину и открытый файл (вычитывание ограничено сроком запроса).
	drainBody(response.Body, timeout)
	closeBody(response)

	if stored, err = a.refresh(def.name, stored); err != nil {
		return err
	}

	retry, err := a.send(def.name, def.method, path, stored.AccessToken, factory, timeout)
	if err != nil {
		return err
	}

	defer closeBody(retry)

	return outcome(def.name, def.method, path, retry, out)
}

// refresh меняет пару токенов одной попыткой и сохраняет результат; неудача возвращается как есть, чтобы
// команда остановилась с текстом сервиса.
func (a *app) refresh(command string, stored session) (session, error) {
	var issued authResponse

	err := a.anonymous(refreshRoute, jsonBody(refreshRequest{RefreshToken: stored.RefreshToken}), &issued)
	if err != nil {
		return session{}, fmt.Errorf("%s: обновить пару токенов не удалось: %w", command, err)
	}

	updated := issued.toSession(time.Now())
	if updated.Login == "" {
		updated.Login = stored.Login
	}

	if err = sessionFiles.save(updated); err != nil {
		return session{}, err
	}

	return updated, nil
}

// accountLogin возвращает логин команд входа: из настроек запуска, а при его отсутствии — из
// сохранённого сеанса. Пустой логин сервис обязан отклонить, поэтому отказывает сама утилита — до сети.
func (a *app) accountLogin(command string) (string, error) {
	if a.settings.login != "" {
		return a.settings.login, nil
	}

	stored, err := sessionFiles.read()
	if err != nil && !errors.Is(err, errNoSession) {
		// Сохранённый сеанс читается с ошибкой: войти всё равно можно — файл будет заменён, но о причине
		// молчать нельзя.
		fmt.Fprintf(a.stderr, "%v\n", err)
	}

	if err == nil && stored.Login != "" {
		return stored.Login, nil
	}

	return "", fmt.Errorf("команде %q нужен логин: передайте флаг %s или переменную %s", command, flagLogin,
		envLogin)
}

// readPassword запрашивает пароль, когда логин уже известен: приглашение называет учётную запись, а
// значение не сохраняется нигде, кроме памяти на время одного запроса.
func (a *app) readPassword(command, login string) (string, error) {
	password, err := a.secrets.readSecret(fmt.Sprintf("Пароль учётной записи %s: ", login))
	if err != nil {
		return "", err
	}

	if password == "" {
		return "", fmt.Errorf("команда %q не выполнена: пароль не введён", command)
	}

	return password, nil
}

// saveSession сохраняет полученную пару и сообщает об успехе: без записи сеанса команда считается
// невыполненной, даже если сервис её принял.
func (a *app) saveSession(issued authResponse, message string) error {
	if issued.AccessToken == "" || issued.RefreshToken == "" {
		return fmt.Errorf("сервис вернул ответ без пары токенов: выполните команду %q повторно", commandLogin)
	}

	if err := sessionFiles.ensureWritable(); err != nil {
		return err
	}

	if err := sessionFiles.save(issued.toSession(time.Now())); err != nil {
		return err
	}

	fmt.Fprintln(a.stdout, message)

	return nil
}

// joinErrors соединяет причину отказа запроса с причиной, по которой не удалось удалить сеанс: потерять
// одну из них означало бы оставить пользователя с половиной картины. Одна причина не обрамляется второй,
// если второй нет.
func joinErrors(requestErr, removeErr error) error {
	if requestErr == nil {
		return removeErr
	}

	if removeErr == nil {
		return requestErr
	}

	return fmt.Errorf("%w; к тому же сеанс не удалён: %w", requestErr, removeErr)
}
