// СайтМастер — Telegram-бот, который принимает заказы на сайты и передаёт их владельцу.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	welcome = "Привет! Я СайтМастер. Опиши, какой сайт тебе нужен: о чём он, какие разделы, какой стиль. " +
		"Можно приложить фото или файл.\n\nЯ передам заказ, а готовый сайт пришлю в личку."
	maxLen = 3000
)

type User struct {
	ID       int64  `json:"id"`
	Name     string `json:"first_name"`
	Username string `json:"username"`
}
type Message struct {
	ID   int64 `json:"message_id"`
	From *User `json:"from"`
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	Text    string   `json:"text"`
	Caption string   `json:"caption"`
	ReplyTo *Message `json:"reply_to_message"`
}
type Callback struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
}
type Update struct {
	ID       int64     `json:"update_id"`
	Message  *Message  `json:"message"`
	Callback *Callback `json:"callback_query"`
}

type Bot struct {
	token, tgBase string
	owner         int64
	client        *http.Client
	dailyLimit    int
	every         time.Duration // пауза между напоминаниями
	callUser      string        // @username для звонка; пусто — без звонков
	callURL       string
	now           func() time.Time

	mu      sync.Mutex
	used    map[int64]int
	day     string
	seen    map[int64]time.Time
	waiting map[int64]bool // сообщения о заказах, на которые владелец ещё не ответил
}

func NewBot(token, tgBase string, owner int64, limit int, every time.Duration) *Bot {
	return &Bot{token: token, tgBase: tgBase, owner: owner, dailyLimit: limit, every: every,
		callURL: "https://api.callmebot.com/start.php", now: time.Now,
		client: &http.Client{Timeout: 70 * time.Second},
		used:   map[int64]int{}, seen: map[int64]time.Time{}, waiting: map[int64]bool{}}
}

// clean убирает токен из текста ошибок, чтобы он не попал в логи.
func (b *Bot) clean(err error) error {
	return errors.New(strings.ReplaceAll(err.Error(), b.token, "***"))
}

func (b *Bot) call(ctx context.Context, method string, params, out any) error {
	data, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", b.tgBase+"/bot"+b.token+"/"+method, bytes.NewReader(data))
	if err != nil {
		return b.clean(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return b.clean(err)
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if !r.OK {
		return fmt.Errorf("%s: %s", method, r.Description)
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

func (b *Bot) say(ctx context.Context, chat int64, text string) {
	if err := b.call(ctx, "sendMessage", map[string]any{"chat_id": chat, "text": text}, nil); err != nil {
		log.Print(err)
	}
}

func (b *Bot) copyTo(ctx context.Context, to int64, m *Message) error {
	return b.call(ctx, "copyMessage", map[string]any{"chat_id": to, "from_chat_id": m.Chat.ID, "message_id": m.ID}, nil)
}

// isNew отсекает повторы: Telegram присылает обновление снова, если ответ задержался.
func (b *Bot) isNew(id int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.seen[id]; ok {
		return false
	}
	for k, t := range b.seen {
		if time.Since(t) > time.Hour {
			delete(b.seen, k)
		}
	}
	b.seen[id] = time.Now()
	return true
}

func (b *Bot) allow(user int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if today := time.Now().UTC().Format(time.DateOnly); b.day != today {
		b.day, b.used = today, map[int64]int{}
	}
	if user != b.owner && b.used[user] >= b.dailyLimit {
		return false
	}
	b.used[user]++
	return true
}

// take снимает заказ с напоминаний; false — его уже сняли.
func (b *Bot) take(msg int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	was := b.waiting[msg]
	delete(b.waiting, msg)
	return was
}

// Номер заказа — это id чата клиента: так ответ дойдёт даже после перезапуска бота.
var orderRe = regexp.MustCompile(`^🔔 Заказ #(\d+)\n`)

func customerOf(m *Message) (int64, bool) {
	if m == nil {
		return 0, false
	}
	g := orderRe.FindStringSubmatch(m.Text)
	if g == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(g[1], 10, 64)
	return id, err == nil
}

func (b *Bot) Handle(ctx context.Context, u Update) {
	if !b.isNew(u.ID) {
		return
	}
	if c := u.Callback; c != nil {
		b.accept(ctx, c)
		return
	}
	m := u.Message
	if m == nil || m.From == nil || m.Chat.Type != "private" {
		return
	}
	switch {
	case m.Text == "/id":
		b.say(ctx, m.Chat.ID, fmt.Sprintf("Твой OWNER_ID: %d", m.From.ID))
	case strings.HasPrefix(m.Text, "/"):
		b.say(ctx, m.Chat.ID, welcome)
	case b.owner == 0:
		b.say(ctx, m.Chat.ID, "Бот ещё настраивается, зайди позже.")
	case m.From.ID == b.owner && m.ReplyTo != nil:
		b.answer(ctx, m)
	default:
		b.order(ctx, m)
	}
}

func (b *Bot) accept(ctx context.Context, c *Callback) {
	if err := b.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": c.ID, "text": "Принято"}, nil); err != nil {
		log.Print(err)
	}
	client, ok := customerOf(c.Message)
	if !ok || c.From.ID != b.owner {
		return
	}
	b.take(c.Message.ID)
	if err := b.call(ctx, "editMessageReplyMarkup", map[string]any{"chat_id": b.owner, "message_id": c.Message.ID}, nil); err != nil {
		log.Print(err)
		return // кнопку уже нажимали
	}
	b.say(ctx, client, "Заказ взят в работу! Сайт пришлю в личку.")
}

// answer пересылает клиенту ответ владельца: текст или файл сайта.
func (b *Bot) answer(ctx context.Context, m *Message) {
	client, ok := customerOf(m.ReplyTo)
	if !ok {
		b.say(ctx, b.owner, "Ответь именно на сообщение «🔔 Заказ #…», чтобы я понял, кому отправить.")
		return
	}
	b.take(m.ReplyTo.ID)
	if err := b.copyTo(ctx, client, m); err != nil {
		log.Print(err)
		b.say(ctx, b.owner, "Не доставлено: "+err.Error())
		return
	}
	b.say(ctx, b.owner, "Отправлено клиенту ✅")
}

func (b *Bot) order(ctx context.Context, m *Message) {
	text := strings.TrimSpace(m.Text + m.Caption)
	if utf8.RuneCountInString(text) > maxLen {
		b.say(ctx, m.Chat.ID, fmt.Sprintf("Слишком длинно, уложись в %d символов.", maxLen))
		return
	}
	if !b.allow(m.From.ID) {
		b.say(ctx, m.Chat.ID, "На сегодня лимит сообщений. Напиши завтра!")
		return
	}
	who := m.From.Name
	if m.From.Username != "" {
		who += " @" + m.From.Username
	}
	if text == "" {
		text = "(без текста, вложение ниже)"
	}
	var sent Message
	err := b.call(ctx, "sendMessage", map[string]any{"chat_id": b.owner,
		"text": fmt.Sprintf("🔔 Заказ #%d\nОт: %s\n\n%s", m.Chat.ID, who, text),
		"reply_markup": map[string]any{"inline_keyboard": []any{[]any{
			map[string]string{"text": "✅ Беру", "callback_data": "take"}}}}}, &sent)
	if err == nil && m.Text == "" {
		err = b.copyTo(ctx, b.owner, m)
	}
	if err != nil {
		log.Print(err)
		b.say(ctx, m.Chat.ID, "Не получилось передать заказ, попробуй ещё раз позже.")
		return
	}
	b.mu.Lock()
	b.waiting[sent.ID] = true
	b.mu.Unlock()
	go b.alarm(sent.ID)
	done := "Заказ передан! Когда сайт будет готов, пришлю его в личку."
	if m.From.Username == "" {
		done += "\n\nУ тебя не задано имя пользователя, поэтому пришли отдельным сообщением номер, по которому тебе написать."
	}
	b.say(ctx, m.Chat.ID, done)
}

// Казахстан живёт по UTC+5, а сервер — по UTC.
var almaty = time.FixedZone("Almaty", 5*60*60)

// night — с 23:00 до 08:00 по Алматы не звоним и напоминаем без звука.
func night(t time.Time) bool {
	h := t.In(almaty).Hour()
	return h >= 23 || h < 8
}

// alarm напоминает о заказе, пока владелец не нажмёт «Беру» или не ответит.
func (b *Bot) alarm(msg int64) {
	for {
		time.Sleep(b.every)
		b.mu.Lock()
		waiting := b.waiting[msg]
		b.mu.Unlock()
		if !waiting {
			return
		}
		quiet := night(b.now())
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		if err := b.call(ctx, "sendMessage", map[string]any{"chat_id": b.owner, "text": "⏰ Заказ ждёт ответа!",
			"disable_notification": quiet, "reply_parameters": map[string]any{"message_id": msg}}, nil); err != nil {
			log.Print(err)
		}
		if !quiet {
			b.ring(ctx)
		}
		cancel()
	}
}

// ring звонит владельцу в Telegram через сторонний сервис CallMeBot.
func (b *Bot) ring(ctx context.Context) {
	if b.callUser == "" {
		return
	}
	q := url.Values{"user": {b.callUser}, "text": {"Новый заказ на сайт ждёт ответа"},
		"lang": {"ru-RU-Standard-A"}, "rpt": {"2"}}
	req, err := http.NewRequestWithContext(ctx, "GET", b.callURL+"?"+q.Encode(), nil)
	if err != nil {
		log.Print(err)
		return
	}
	resp, err := b.client.Do(req)
	if err != nil {
		log.Print("звонок: ", err)
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
	log.Printf("звонок: HTTP %d: %s", resp.StatusCode, body)
}

func (b *Bot) spawn(u Update) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		b.Handle(ctx, u)
	}()
}

func (b *Bot) webhook(secret string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var u Update
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&u); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		b.spawn(u)
	}
}

func (b *Bot) poll(ctx context.Context) {
	var offset int64
	for {
		var ups []Update
		err := b.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": 50,
			"allowed_updates": []string{"message", "callback_query"}}, &ups)
		if err != nil {
			log.Print(err)
			time.Sleep(3 * time.Second)
			continue
		}
		for _, u := range ups {
			offset = u.ID + 1
			b.spawn(u)
		}
	}
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func main() {
	token := env("BOT_TOKEN", "")
	if token == "" {
		log.Fatal("не задан BOT_TOKEN (токен от @BotFather)")
	}
	owner, err := strconv.ParseInt(env("OWNER_ID", "0"), 10, 64)
	if err != nil {
		log.Fatal("OWNER_ID должен быть числом")
	}
	if owner == 0 {
		log.Print("OWNER_ID не задан: напиши боту /id и перезапусти его с этим числом")
	}
	limit, err := strconv.Atoi(env("DAILY_LIMIT", "10"))
	if err != nil {
		log.Fatal("DAILY_LIMIT должен быть числом")
	}
	b := NewBot(token, "https://api.telegram.org", owner, limit,
		30*time.Minute)
	if u := strings.TrimPrefix(env("CALL_USER", ""), "@"); u != "" {
		b.callUser = "@" + u
	}
	ctx := context.Background()

	public := env("PUBLIC_URL", env("RENDER_EXTERNAL_URL", ""))
	if public == "" {
		if err := b.call(ctx, "deleteWebhook", map[string]any{}, nil); err != nil {
			log.Fatal(err)
		}
		log.Print("бот запущен (long polling)")
		b.poll(ctx)
		return
	}
	sum := sha256.Sum256([]byte("webhook:" + token))
	secret := hex.EncodeToString(sum[:])
	http.HandleFunc("POST /webhook", b.webhook(secret))
	http.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })
	go func() {
		time.Sleep(time.Second)
		if err := b.call(ctx, "setWebhook", map[string]any{"url": strings.TrimRight(public, "/") + "/webhook",
			"secret_token": secret, "allowed_updates": []string{"message", "callback_query"}}, nil); err != nil {
			log.Fatal(err)
		}
		log.Print("бот запущен (webhook)")
	}()
	log.Fatal(http.ListenAndServe(":"+env("PORT", "8080"), nil))
}
