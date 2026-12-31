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
	"html"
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
	welcome = "👋 Привет%s! Я СайтМастер — помогу заказать сайт прямо здесь, в Telegram.\n\n" +
		"Расскажи одним сообщением:\n" +
		"1️⃣ О чём сайт: кафе, услуги, портфолио, магазин…\n" +
		"2️⃣ Какие нужны разделы\n" +
		"3️⃣ Какой стиль и цвета нравятся\n" +
		"4️⃣ К какому сроку нужен\n\n" +
		"📎 Можно приложить фото, логотип или файл.\n" +
		"🔒 Пароли и данные карт не присылай — для заказа они не нужны."
	example = "Пример заказа:\n\n«Нужен сайт для кофейни. Разделы: главная, меню с ценами, фото, контакты с картой. " +
		"Стиль уютный, цвета бежевый и коричневый. Нужен через две недели.»\n\nТеперь опиши свой 👇"
	how = "Как это работает:\n\n1. Ты описываешь сайт.\n2. Я сразу передаю заказ мастеру.\n" +
		"3. Когда мастер возьмёт заказ, я напишу.\n4. Готовый сайт придёт сюда, в этот чат."
	ownerHelp = "👋 Привет! Ты владелец бота, заказы приходят сюда.\n\n" +
		"✅ «Беру» — принять заказ и остановить звонки.\n" +
		"↩️ Ответ на сообщение «🔔 Заказ #…» уйдёт клиенту: текст или файл.\n" +
		"📞 /call — настроить и проверить громкий сигнал."
	maxLen    = 3000
	perMinute = 20              // больше сообщений в минуту от одного человека не обрабатываем
	callPause = 2 * time.Minute // не звоним чаще, даже если заказов несколько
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
	Data    string   `json:"data"`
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
	pushURL       string
	pushTopic     string        // секретный канал ntfy: кто знает имя, тот видит уведомления
	retry         time.Duration // пауза перед повтором неудачного звонка
	now           func() time.Time

	mu      sync.Mutex
	used    map[int64]int
	day     string
	seen    map[int64]time.Time
	waiting map[int64]int64 // клиент → сообщение о заказе, на которое владелец ещё не ответил

	minute   int64
	recent   map[int64]int // сообщений от человека за текущую минуту
	lastCall time.Time
}

func NewBot(token, tgBase string, owner int64, limit int, every time.Duration) *Bot {
	sum := sha256.Sum256([]byte("ntfy:" + token))
	return &Bot{pushURL: "https://ntfy.sh/", pushTopic: "saitmaster-" + hex.EncodeToString(sum[:])[:24], token: token, tgBase: tgBase, owner: owner, dailyLimit: limit, every: every,
		callURL: "https://api.callmebot.com/start.php", now: time.Now, retry: time.Minute,
		client: &http.Client{Timeout: 70 * time.Second},
		used:   map[int64]int{}, seen: map[int64]time.Time{}, waiting: map[int64]int64{}, recent: map[int64]int{}}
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

// flood сообщает, что человек пишет слишком часто.
func (b *Bot) flood(user int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if m := time.Now().Unix() / 60; b.minute != m {
		b.minute, b.recent = m, map[int64]int{}
	}
	b.recent[user]++
	return user != b.owner && b.recent[user] > perMinute
}

// wait ставит заказ на напоминания; false — клиент уже в очереди и второй раз звонить не нужно.
func (b *Bot) wait(client, msg int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.waiting[client]; ok {
		return false
	}
	b.waiting[client] = msg
	return true
}

func (b *Bot) isWaiting(client, msg int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.waiting[client] == msg
}

// take снимает клиента с напоминаний и открепляет его заказ.
func (b *Bot) take(ctx context.Context, client, msg int64) {
	b.mu.Lock()
	pinned, ok := b.waiting[client]
	delete(b.waiting, client)
	b.mu.Unlock()
	if !ok {
		pinned = msg
	}
	if err := b.call(ctx, "unpinChatMessage", map[string]any{"chat_id": b.owner, "message_id": pinned}, nil); err != nil {
		log.Print(err)
	}
	b.restore(ctx)
}

// restore возвращает напоминания после перезапуска: память бота стирается,
// но ожидающий заказ остаётся закреплён в чате владельца.
func (b *Bot) restore(ctx context.Context) {
	if b.owner == 0 {
		return
	}
	var chat struct {
		Pinned *Message `json:"pinned_message"`
	}
	if err := b.call(ctx, "getChat", map[string]any{"chat_id": b.owner}, &chat); err != nil {
		log.Print(err)
		return
	}
	if client, ok := customerOf(chat.Pinned); ok && b.wait(client, chat.Pinned.ID) {
		go b.alarm(client, chat.Pinned.ID)
	}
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
		if !b.flood(c.From.ID) {
			b.press(ctx, c)
		}
		return
	}
	m := u.Message
	if m == nil || m.From == nil || m.Chat.Type != "private" || b.flood(m.From.ID) {
		return
	}
	switch {
	case m.Text == "/id":
		b.say(ctx, m.Chat.ID, fmt.Sprintf("Твой OWNER_ID: %d", m.From.ID))
	case m.Text == "/call" && b.owner != 0 && m.From.ID == b.owner:
		b.testCall(ctx)
	case strings.HasPrefix(m.Text, "/"):
		b.greet(ctx, m)
	case b.owner == 0:
		b.say(ctx, m.Chat.ID, "Бот ещё настраивается, зайди позже.")
	case m.From.ID == b.owner && m.ReplyTo != nil:
		b.answer(ctx, m)
	default:
		b.order(ctx, m)
	}
}

func (b *Bot) greet(ctx context.Context, m *Message) {
	if b.owner != 0 && m.From.ID == b.owner {
		b.say(ctx, m.Chat.ID, ownerHelp)
		return
	}
	name := ""
	if n := oneLine(m.From.Name); n != "" {
		name = ", " + n
	}
	if err := b.call(ctx, "sendMessage", map[string]any{"chat_id": m.Chat.ID, "text": fmt.Sprintf(welcome, name),
		"reply_markup": map[string]any{"inline_keyboard": []any{
			[]any{map[string]string{"text": "📝 Пример заказа", "callback_data": "example"}},
			[]any{map[string]string{"text": "❓ Как это работает", "callback_data": "how"}}}}}, nil); err != nil {
		log.Print(err)
	}
}

// oneLine не даёт подделать строки заказа переносами в имени.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func (b *Bot) press(ctx context.Context, c *Callback) {
	switch {
	case c.Data == "take" && b.owner != 0 && c.From.ID == b.owner:
		b.accept(ctx, c)
		return
	case c.Data == "example":
		b.say(ctx, c.From.ID, example)
	case c.Data == "how":
		b.say(ctx, c.From.ID, how)
	}
	if err := b.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": c.ID}, nil); err != nil {
		log.Print(err)
	}
}

func (b *Bot) accept(ctx context.Context, c *Callback) {
	if err := b.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": c.ID, "text": "Принято"}, nil); err != nil {
		log.Print(err)
	}
	client, ok := customerOf(c.Message)
	if !ok {
		return
	}
	b.take(ctx, client, c.Message.ID)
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
	if err := b.copyTo(ctx, client, m); err != nil {
		log.Print(err)
		b.say(ctx, b.owner, "Не доставлено: "+err.Error())
		return
	}
	b.take(ctx, client, m.ReplyTo.ID) // только после доставки, иначе заказ потеряется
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
	who := oneLine(m.From.Name)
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
	if err != nil {
		log.Print(err)
		b.say(ctx, m.Chat.ID, "Не получилось передать заказ, попробуй ещё раз позже.")
		return
	}
	if b.wait(m.Chat.ID, sent.ID) {
		if err := b.call(ctx, "pinChatMessage", map[string]any{"chat_id": b.owner, "message_id": sent.ID,
			"disable_notification": true}, nil); err != nil {
			log.Print(err)
		}
		if !night(b.now()) {
			go b.ring()
		}
		go b.alarm(m.Chat.ID, sent.ID)
	}
	if m.Text == "" {
		if err := b.copyTo(ctx, b.owner, m); err != nil {
			log.Print(err)
			b.say(ctx, m.Chat.ID, "Заказ передан, но вложение не дошло. Пришли его ещё раз.")
			return
		}
	}
	done := "✅ Заказ передан! Напишу, когда мастер возьмёт его в работу, а готовый сайт пришлю сюда."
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
func (b *Bot) alarm(client, msg int64) {
	for {
		time.Sleep(b.every)
		if !b.isWaiting(client, msg) {
			return
		}
		quiet := night(b.now())
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		if err := b.call(ctx, "sendMessage", map[string]any{"chat_id": b.owner, "text": "⏰ Заказ ждёт ответа!",
			"disable_notification": quiet, "reply_parameters": map[string]any{"message_id": msg}}, nil); err != nil {
			log.Print(err)
		}
		cancel()
		if !quiet {
			go b.ring()
		}
	}
}

// ring зовёт владельца: громкий сигнал через ntfy и, если задан CALL_USER, ещё и звонок в Telegram.
func (b *Bot) ring() {
	b.mu.Lock()
	if !b.lastCall.IsZero() && time.Since(b.lastCall) < callPause {
		b.mu.Unlock()
		return
	}
	b.lastCall = time.Now()
	b.mu.Unlock()

	if b.callUser != "" {
		go func() { // CallMeBot нестабилен, поэтому он только дополняет сигнал
			answer, err := b.dial(context.Background())
			log.Printf("звонок: %q, ошибка: %v", answer, err)
		}()
	}
	var err error
	for try := 0; try < 3; try++ {
		if try > 0 {
			time.Sleep(b.retry)
		}
		if err = b.push(context.Background()); err == nil {
			return
		}
		log.Print("сигнал: ", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	b.say(ctx, b.owner, "⚠️ Не смог отправить громкий сигнал: "+err.Error()+"\nПроверить: /call")
}

// push отправляет срочное уведомление. Данных клиента в нём нет: они остаются в Telegram.
func (b *Bot) push(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := json.Marshal(map[string]any{"topic": b.pushTopic, "title": "Новый заказ на сайт",
		"message": "Заказ ждёт ответа. Открой Telegram.", "priority": 5, "tags": []string{"bell"}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", b.pushURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return errors.New("ntfy: превышен бесплатный лимит, попробую позже")
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("ntfy ответил HTTP %d", resp.StatusCode)
	}
	return nil
}

var tagRe = regexp.MustCompile(`(?s)<(script|style).*?</(script|style)>|<[^>]*>`)

// dial делает один звонок в Telegram через CallMeBot и возвращает ответ сервиса.
// Формат ответа не документирован: отказ может прийти и с HTTP 200, поэтому /call показывает текст.
func (b *Bot) dial(ctx context.Context) (string, error) {
	q := url.Values{"user": {b.callUser}, "text": {"Новый заказ на сайт ждёт ответа"},
		"lang": {"ru-RU-Standard-A"}, "rpt": {"2"}, "cc": {"missed"}}
	req, err := http.NewRequestWithContext(ctx, "GET", b.callURL+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // без адреса запроса, в нём имя владельца
		}
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	text := []rune(oneLine(html.UnescapeString(tagRe.ReplaceAllString(string(body), " "))))
	if len(text) > 500 {
		text = text[:500]
	}
	if resp.StatusCode >= 400 {
		return string(text), fmt.Errorf("сервис звонков ответил HTTP %d", resp.StatusCode)
	}
	return string(text), nil
}

func (b *Bot) testCall(ctx context.Context) {
	b.say(ctx, b.owner, "🔔 Громкий сигнал через бесплатное приложение ntfy:\n\n"+
		"1. Установи ntfy из Google Play или App Store.\n"+
		"2. Нажми «+» и подпишись на канал из следующего сообщения.\n"+
		"3. Android: в настройках ntfy включи «Keep alerting for highest priority» — будет звонить, пока не закроешь.\n\n"+
		"Имя канала никому не показывай: это как пароль.")
	b.say(ctx, b.owner, b.pushTopic)
	if err := b.push(ctx); err != nil {
		b.say(ctx, b.owner, "⚠️ Сигнал не отправлен: "+err.Error())
	} else {
		b.say(ctx, b.owner, "✅ Пробный сигнал отправлен. Если подписался только что, отправь /call ещё раз.")
	}
	if b.callUser == "" {
		return
	}
	b.say(ctx, b.owner, "📞 Звоню на "+b.callUser+"…")
	answer, err := b.dial(ctx)
	if err != nil {
		answer += "\nОшибка: " + err.Error()
	}
	b.say(ctx, b.owner, "Ответ сервиса звонков:\n"+answer+
		"\n\nЕсли звонка не было:\n1. Отправь /start боту @CallMeBot_txtbot\n"+
		"2. Проверь, что CALL_USER совпадает с твоим @username\n"+
		"3. Разреши звонки: Настройки → Конфиденциальность → Звонки")
}

// keepAwake не даёт бесплатному Render усыпить бота (через 15 минут тишины), пока есть ждущие заказы.
func (b *Bot) keepAwake(public string, every time.Duration) {
	for {
		time.Sleep(every)
		b.mu.Lock()
		n := len(b.waiting)
		b.mu.Unlock()
		if n == 0 {
			continue
		}
		resp, err := b.client.Get(public)
		if err != nil {
			log.Print("keepAwake: ", err)
			continue
		}
		resp.Body.Close()
	}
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
	remind, err := strconv.Atoi(env("REMIND_MINUTES", "30"))
	if err != nil || remind < 3 {
		log.Fatal("REMIND_MINUTES должен быть числом не меньше 3")
	}
	b := NewBot(token, "https://api.telegram.org", owner, limit, time.Duration(remind)*time.Minute)
	if u := strings.TrimPrefix(env("CALL_USER", ""), "@"); u != "" {
		b.callUser = "@" + u
	} else {
		log.Print("CALL_USER не задан: звонка в Telegram не будет, только сигнал ntfy")
	}
	ctx := context.Background()
	b.restore(ctx)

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
	go b.keepAwake(public, 10*time.Minute)
	srv := &http.Server{Addr: ":" + env("PORT", "8080"), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute}
	log.Fatal(srv.ListenAndServe())
}
