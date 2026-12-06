package main

// ─── Вход в звонок VK от аккаунта пользователя (куки remixsid + p) ─────────
//
// 02.12.2026 VK закрыл анонимный вход в звонки: messages.getCallPreview
// отвечает 960, legacy-путь — 9005 «Call requires auth: anonymous calls are
// disabled». Работает только залогиненная web-сессия: пользователь входит
// в VK во встроенном окне приложения, приложение забирает куки remixsid (.vk.ru)
// и p (login.vk.ru) и передаёт их клиенту. Дальше TURN-креды выдаются
// от имени этого аккаунта:
//
//   куки → login.vk.ru/?act=web_token          → web access_token
//        → api.vk.ru/method/calls.getSettings   → public_key приложения OK
//        → api.vk.ru/method/messages.getCallToken → auth_token + api_base_url
//        → okcdn auth.anonymLogin (session_data с auth_token) → session_key
//        → okcdn vchat.joinConversationByLink (без anonymToken) → turn_server
//
// Ссылку звонка пользователь не вводит: без неё клиент создаёт звонок сам
// (api.vk.ru/method/calls.start → join_link), см. ensureVKCallHashes.
//
// Рецепт — anton48/vk-turn-proxy-ios, pkg/proxy/creds_vkcookie.go (GPL-3.0),
// тот — из ildarmaga/pwdtt-client. Файл одинаковый в Android go_client
// (package main) и iOS GoBypassClient (package bypassclient) — менять оба.
//
// Куки задаёт приложение: Android — переменная окружения BPM_VK_COOKIE
// (main.go читает и сразу стирает), iOS — SetVKCookie из api.go.
// Если VK куки больше не принимает (вышли из аккаунта, сессия истекла),
// клиент один раз печатает «VK_COOKIE_REJECTED|<причина>» — приложение
// просит войти заново.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	neturl "net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	"github.com/google/uuid"
)

const (
	vkCookieAppID      = "6287487" // VK_WEB app_id
	vkCookieAPIVersion = "5.280"
	vkCookieAppVersion = "1.1"
	vkCookieOKAppKey   = "CGMMEJLGDIHBABABA"
	vkCookieHost       = "vk.ru"
	// vkCookieMaxWorkersPerCall — потоков на одну ссылку звонка при входе
	// аккаунтом. VK даёт аккаунту ~10 TURN-аллокаций на relay, звонок — 2 relay;
	// 12 оставляет запас на переподключения (FreeTurn #33: 12 потоков работают).
	vkCookieMaxWorkersPerCall = 12
)

// errVKCookieRejected — VK не принимает сохранённый вход (нужно войти заново).
var errVKCookieRejected = errors.New("VK не принял вход в аккаунт: войдите в VK заново")

var (
	vkCookieHeaderValue   atomic.Value // string: "remixsid=…; p=…"
	vkCookieRejectedPrint atomic.Bool
)

// setVKCookie задаёт куки аккаунта VK. Пустая строка — вход не используется.
// Из «сырой» строки Cookie берутся только remixsid и p.
func setVKCookie(raw string) bool {
	h := normalizeVKCookie(raw)
	vkCookieHeaderValue.Store(h)
	vkCookieRejectedPrint.Store(false)
	return h != ""
}

func vkCookieHeader() string {
	if v, ok := vkCookieHeaderValue.Load().(string); ok {
		return v
	}
	return ""
}

func vkCookieConfigured() bool { return vkCookieHeader() != "" }

func normalizeVKCookie(raw string) string {
	var remixsid, p string
	for _, part := range strings.Split(raw, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		name, value := strings.TrimSpace(kv[0]), strings.TrimSpace(kv[1])
		if value == "" || strings.ContainsAny(value, "\r\n") {
			continue
		}
		switch name {
		case "remixsid":
			remixsid = value
		case "p":
			p = value
		}
	}
	if remixsid == "" {
		return ""
	}
	if p == "" {
		return "remixsid=" + remixsid
	}
	return "remixsid=" + remixsid + "; p=" + p
}

// reportVKCookieRejected — один раз на запуск сообщает приложению, что вход
// недействителен.
func reportVKCookieRejected(reason string) {
	if !vkCookieRejectedPrint.CompareAndSwap(false, true) {
		return
	}
	reason = truncateVKCallsLog(strings.ReplaceAll(strings.ReplaceAll(reason, "\n", " "), "|", "/"), 200)
	// Android читает stdout процесса, iOS — лог (callback) и VKCookieRejected().
	fmt.Printf("VK_COOKIE_REJECTED|%s\n", reason)
	log.Printf("[VK Аккаунт] VK_COOKIE_REJECTED: %s", reason)
}

// vkCookieWasRejected — VK отклонил вход за этот запуск (для iOS-моста).
func vkCookieWasRejected() bool { return vkCookieRejectedPrint.Load() }

// vkCookieSession — HTTP-клиент с куками аккаунта и web access_token.
type vkCookieSession struct {
	ctx    context.Context
	client tlsclient.HttpClient
	cookie string
	ua     string
	token  string // web access_token (после login)
}

func newVKCookieSession(ctx context.Context) (*vkCookieSession, error) {
	cookieHeader := vkCookieHeader()
	if cookieHeader == "" {
		return nil, fmt.Errorf("нет входа в VK: %w", errVKCookieRejected)
	}
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(),
		tlsclient.WithTimeoutSeconds(20),
		tlsclient.WithClientProfile(profiles.Chrome_146),
		tlsclient.WithDialContext(vkDialContext), // dpisplit.go
	)
	if err != nil {
		return nil, fmt.Errorf("vk-cookie: tls client: %w", err)
	}
	return &vkCookieSession{ctx: ctx, client: client, cookie: cookieHeader, ua: vkCallsProfile.UserAgent}, nil
}

func (s *vkCookieSession) doForm(step, endpoint string, form neturl.Values, bearer string) (map[string]interface{}, error) {
	req, err := fhttp.NewRequestWithContext(s.ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", step, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", s.ua)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "ru-RU,ru;q=0.9,en;q=0.8")
	req.Header.Set("Origin", "https://"+vkCookieHost)
	req.Header.Set("Referer", "https://"+vkCookieHost+"/")
	req.Header.Set("Cookie", s.cookie)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", step, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: read: %w", step, err)
	}
	var out map[string]interface{}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("%s: HTTP %d, не JSON: %s", step, resp.StatusCode, truncateVKCallsLog(string(body), 160))
	}
	return out, nil
}

// login — куки → web access_token (login.vk.ru/?act=web_token).
func (s *vkCookieSession) login() error {
	webResp, err := s.doForm("web_token", "https://login."+vkCookieHost+"/?act=web_token",
		neturl.Values{"version": {"1"}, "app_id": {vkCookieAppID}}, "")
	if err != nil {
		return err
	}
	tok, _ := extractVKCallsStr(webResp, "data", "access_token")
	if tok == "" {
		// Пустой токен = сессия больше не действует (вышли из аккаунта,
		// сменили пароль, истекла). Ответ без самих токенов — в лог.
		return fmt.Errorf("%w (web_token: %s)", errVKCookieRejected, vkCookieSafeResp(webResp))
	}
	s.token = tok
	return nil
}

// apiCall — метод VK API с web access_token.
func (s *vkCookieSession) apiCall(method string, form neturl.Values) (map[string]interface{}, error) {
	if form == nil {
		form = neturl.Values{}
	}
	form.Set("v", vkCookieAPIVersion)
	return s.doForm(method, "https://api."+vkCookieHost+"/method/"+method, form, s.token)
}

// createVKCallLinkViaCookie создаёт звонок от имени аккаунта (calls.start)
// и возвращает хеш его ссылки — пользователю не нужно создавать звонок самому.
func createVKCallLinkViaCookie(ctx context.Context) (string, error) {
	s, err := newVKCookieSession(ctx)
	if err != nil {
		return "", err
	}
	if err := s.login(); err != nil {
		return "", err
	}
	resp, err := s.apiCall("calls.start", nil)
	if err != nil {
		return "", err
	}
	if apiErr := vkCookieAPIError(resp); apiErr != nil {
		return "", fmt.Errorf("calls.start: %w", apiErr)
	}
	link, _ := extractVKCallsStr(resp, "response", "join_link")
	hash := normalizeVKJoinHash(link)
	if hash == "" {
		return "", fmt.Errorf("calls.start: нет join_link (%s)", vkCookieSafeResp(resp))
	}
	log.Printf("[VK Аккаунт] Звонок создан автоматически")
	return hash, nil
}

// ─── Автоссылка: звонок создаёт клиент, «умерший» звонок заменяется ────────
//
// Пользователь только входит в VK. Ссылки нет — клиент создаёт звонок
// (calls.start) при старте. Если звонок перестал существовать (VK отвечает
// «звонок не найден»), создаётся новый и дальше используется он. О каждой
// новой ссылке клиент сообщает приложению строкой
// «VK_CALL_LINK|<старый хеш или пусто>|<новый хеш>» — приложение её запоминает.

var (
	vkCallLinkMu       sync.Mutex
	vkCallLinkOverride = map[string]string{}    // исходный хеш → текущий
	vkCallLinkLastNew  = map[string]time.Time{} // исходный хеш → когда заменяли
)

const vkCallLinkReplaceEvery = 60 * time.Second

func announceVKCallLink(oldHash, newHash string) {
	fmt.Printf("VK_CALL_LINK|%s|%s\n", oldHash, newHash)
	log.Printf("[VK Аккаунт] VK_CALL_LINK: новая ссылка звонка")
	vkCallLinkLatest.Store(newHash)
}

// vkCallLinkLatest — последняя созданная ссылка (для iOS-моста).
var vkCallLinkLatest atomic.Value // string

func latestVKCallLink() string {
	if v, ok := vkCallLinkLatest.Load().(string); ok {
		return v
	}
	return ""
}

// ensureVKCallHashes — при входе аккаунтом и без ссылок создаёт звонок.
func ensureVKCallHashes(ctx context.Context, hashes []string) ([]string, error) {
	if len(hashes) > 0 || !vkCookieConfigured() {
		return hashes, nil
	}
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		h, err := createVKCallLinkViaCookie(ctx)
		if err == nil {
			announceVKCallLink("", h)
			return []string{h}, nil
		}
		lastErr = err
		if errors.Is(err, errVKCookieRejected) {
			reportVKCookieRejected(err.Error())
			break
		}
		log.Printf("[VK Аккаунт] Не удалось создать звонок (попытка %d): %v", attempt, err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * 3 * time.Second):
		}
	}
	return nil, lastErr
}

// currentVKCallLink — хеш, которым сейчас пользоваться вместо исходного.
func currentVKCallLink(orig string) string {
	vkCallLinkMu.Lock()
	defer vkCallLinkMu.Unlock()
	if cur, ok := vkCallLinkOverride[orig]; ok {
		return cur
	}
	return orig
}

// replaceDeadVKCallLink — звонок dead больше не существует: создать новый
// (не чаще раза в минуту на ссылку; параллельные потоки получают уже новый).
func replaceDeadVKCallLink(ctx context.Context, orig, dead string, streamID int) (string, bool) {
	vkCallLinkMu.Lock()
	defer vkCallLinkMu.Unlock()
	cur := orig
	if c, ok := vkCallLinkOverride[orig]; ok {
		cur = c
	}
	if cur != dead {
		return cur, true // другой поток уже заменил
	}
	if t, ok := vkCallLinkLastNew[orig]; ok && time.Since(t) < vkCallLinkReplaceEvery {
		return "", false
	}
	vkCallLinkLastNew[orig] = time.Now()
	h, err := createVKCallLinkViaCookie(ctx)
	if err != nil {
		log.Printf("[STREAM %d] [VK Аккаунт] Звонок не найден, новый создать не удалось: %v", streamID, err)
		return "", false
	}
	vkCallLinkOverride[orig] = h
	announceVKCallLink(dead, h)
	log.Printf("[STREAM %d] [VK Аккаунт] Звонок не найден — создан новый", streamID)
	return h, true
}

// getVKCredsViaCookieAuto — креды по ссылке; «умерший» звонок заменяется новым.
func getVKCredsViaCookieAuto(ctx context.Context, orig string, streamID int) (string, string, []string, error) {
	cur := currentVKCallLink(orig)
	user, pass, addrs, err := getVKCredsViaCookie(ctx, cur, streamID)
	if err == nil {
		return user, pass, addrs, nil
	}
	if _, ok := asCallUnavailableError(err); !ok {
		return "", "", nil, err
	}
	if fresh, ok := replaceDeadVKCallLink(ctx, orig, cur, streamID); ok {
		return getVKCredsViaCookie(ctx, fresh, streamID)
	}
	return "", "", nil, err
}

// getVKCredsViaCookie выдаёт TURN-креды от имени аккаунта пользователя.
// link — хеш звонка (то, что после /call/join/).
func getVKCredsViaCookie(ctx context.Context, link string, streamID int) (string, string, []string, error) {
	link = strings.TrimSpace(link)
	if link == "" {
		return "", "", nil, fmt.Errorf("пустой хеш звонка")
	}
	s, err := newVKCookieSession(ctx)
	if err != nil {
		return "", "", nil, err
	}
	doForm := s.doForm

	// 1. web_token: куки → access_token.
	if err := s.login(); err != nil {
		return "", "", nil, err
	}
	vkToken := s.token

	// 2. calls.getSettings: public_key приложения OK (необязателен).
	appKey := vkCookieOKAppKey
	if settingsResp, err := doForm("calls.getSettings", "https://api."+vkCookieHost+"/method/calls.getSettings",
		neturl.Values{"v": {vkCookieAPIVersion}}, vkToken); err == nil {
		if k, _ := extractVKCallsStr(settingsResp, "response", "settings", "public_key"); k != "" {
			appKey = k
		} else if k, _ := extractVKCallsStr(settingsResp, "response", "public_key"); k != "" {
			appKey = k
		}
	} else {
		log.Printf("[STREAM %d] [VK Аккаунт] calls.getSettings: %v — ключ по умолчанию", streamID, err)
	}

	// 3. messages.getCallToken: токен звонка от аккаунта + адрес API OK.
	callTokResp, err := doForm("messages.getCallToken", "https://api."+vkCookieHost+"/method/messages.getCallToken",
		neturl.Values{"v": {vkCookieAPIVersion}, "env": {"production"}}, vkToken)
	if err != nil {
		return "", "", nil, err
	}
	if apiErr := vkCookieAPIError(callTokResp); apiErr != nil {
		return "", "", nil, fmt.Errorf("messages.getCallToken: %w", apiErr)
	}
	authToken, err := extractVKCallsStr(callTokResp, "response", "token")
	if err != nil || authToken == "" {
		return "", "", nil, fmt.Errorf("messages.getCallToken: нет token (%s)", vkCookieSafeResp(callTokResp))
	}
	apiBaseURL, _ := extractVKCallsStr(callTokResp, "response", "api_base_url")
	apiBaseURL = strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	if apiBaseURL == "" {
		apiBaseURL = "https://calls.okcdn.ru"
	}
	if !strings.HasSuffix(apiBaseURL, "/fb.do") {
		apiBaseURL += "/fb.do"
	}

	// 4. auth.anonymLogin у OK, но session_data несёт auth_token аккаунта.
	sessionData, _ := json.Marshal(map[string]interface{}{
		"version":        3,
		"device_id":      uuid.New().String(),
		"client_version": vkCookieAppVersion,
		"client_type":    "SDK_JS",
		"auth_token":     authToken,
	})
	loginResp, err := doForm("auth.anonymLogin", apiBaseURL, neturl.Values{
		"method":          {"auth.anonymLogin"},
		"application_key": {appKey},
		"format":          {"JSON"},
		"session_data":    {string(sessionData)},
	}, "")
	if err != nil {
		return "", "", nil, err
	}
	if okErr := vkCallsOKError(loginResp); okErr != nil {
		return "", "", nil, fmt.Errorf("auth.anonymLogin: %w", okErr)
	}
	sessionKey, err := extractVKCallsStr(loginResp, "session_key")
	if err != nil || sessionKey == "" {
		return "", "", nil, fmt.Errorf("auth.anonymLogin: нет session_key")
	}

	// 5. Вход в звонок по ссылке — TURN-креды (без anonymToken).
	joinResp, err := doForm("vchat.joinConversationByLink", apiBaseURL, neturl.Values{
		"method":          {"vchat.joinConversationByLink"},
		"session_key":     {sessionKey},
		"application_key": {appKey},
		"format":          {"JSON"},
		"joinLink":        {link},
		"isVideo":         {"false"},
		"isAudio":         {"false"},
		"protocolVersion": {"5"},
		"capabilities":    {"2F7F"},
	}, "")
	if err != nil {
		return "", "", nil, err
	}
	if okErr := vkCallsOKError(joinResp); okErr != nil {
		return "", "", nil, fmt.Errorf("vchat.joinConversationByLink: %w", okErr)
	}
	user, err := extractVKCallsStr(joinResp, "turn_server", "username")
	if err != nil {
		return "", "", nil, fmt.Errorf("join: нет turn_server.username")
	}
	pass, err := extractVKCallsStr(joinResp, "turn_server", "credential")
	if err != nil {
		return "", "", nil, fmt.Errorf("join: нет turn_server.credential")
	}
	addrs := parseVKCallsTURNAddresses(joinResp)
	if len(addrs) == 0 {
		return "", "", nil, fmt.Errorf("join: turn_server.urls пуст")
	}
	log.Printf("[STREAM %d] [VK Аккаунт] Креды TURN получены от аккаунта (relay: %d)", streamID, len(addrs))
	return user, pass, addrs, nil
}

// vkCookieAPIError — ошибка VK API. «Вход недействителен» (5 — User
// authorization failed) превращается в errVKCookieRejected, ошибки самого
// звонка — в CallUnavailableError, как в анонимном пути.
func vkCookieAPIError(resp map[string]interface{}) error {
	errObj, ok := resp["error"].(map[string]interface{})
	if !ok {
		return nil
	}
	code := vkErrorCode(errObj["error_code"])
	msg, _ := errObj["error_msg"].(string)
	if code == 0 && msg == "" {
		return nil
	}
	if code == 5 {
		return fmt.Errorf("%w (error_code=5 %s)", errVKCookieRejected, msg)
	}
	if callErr := fatalCallError(resp); callErr != nil {
		return callErr
	}
	return fmt.Errorf("error_code=%d %s", code, msg)
}

// vkCookieSafeResp — ответ VK для лога без токенов.
func vkCookieSafeResp(resp map[string]interface{}) string {
	b, err := json.Marshal(resp)
	if err != nil {
		return "?"
	}
	s := vkCookieSecretRe.ReplaceAllString(string(b), `"$1":"***"`)
	return truncateVKCallsLog(s, 200)
}

var vkCookieSecretRe = regexp.MustCompile(`"(access_token|token|session_key|auth_token|secret)":"[^"]*"`)
