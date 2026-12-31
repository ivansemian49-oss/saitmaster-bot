package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func setup(t *testing.T, limit int, every ...time.Duration) (*Bot, func() string) {
	var mu sync.Mutex
	var logs strings.Builder
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		logs.WriteString(r.URL.Path + " " + string(body) + "\n")
		mu.Unlock()
		io.WriteString(w, `{"ok":true,"result":{"message_id":50}}`)
	}))
	t.Cleanup(s.Close)
	d := time.Hour
	if len(every) > 0 {
		d = every[0]
	}
	b := NewBot("TOK", s.URL, 1, limit, d)
	b.callURL = s.URL + "/call"
	b.pushURL = s.URL + "/push"
	b.now = func() time.Time { return time.Date(2027, 1, 2, 12, 0, 0, 0, almaty) }
	return b, func() string { mu.Lock(); defer mu.Unlock(); return logs.String() }
}

func msg(id, from int64, text string) Update {
	m := &Message{ID: id, From: &User{ID: from, Name: "Аня"}, Text: text}
	m.Chat.ID, m.Chat.Type = from, "private"
	return Update{ID: id, Message: m}
}

func has(t *testing.T, l string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(l, w) {
			t.Fatalf("нет %q в:\n%s", w, l)
		}
	}
}

func TestOrderAndAlarm(t *testing.T) {
	b, logs := setup(t, 5, 20*time.Millisecond)
	b.callUser = "@boss"
	b.Handle(context.Background(), msg(1, 77, "Сайт кофейни"))
	b.Handle(context.Background(), msg(1, 77, "Сайт кофейни"))
	time.Sleep(200 * time.Millisecond)
	b.take(context.Background(), 77, 50)
	time.Sleep(60 * time.Millisecond)
	l := logs()
	has(t, l, `Заказ #77\nОт: Аня\n\nСайт кофейни`, "Заказ передан", "/call")
	if strings.Count(l, "⏰") < 4 || strings.Count(l, "🔔") != 1 {
		t.Fatal(l)
	}
	time.Sleep(100 * time.Millisecond)
	if logs() != l {
		t.Fatal("напоминания не остановились")
	}
}

func TestNoCallAtNight(t *testing.T) {
	for h, want := range map[int]bool{22: false, 23: true, 3: true, 7: true, 8: false} {
		if night(time.Date(2027, 1, 2, h, 0, 0, 0, almaty)) != want {
			t.Fatal(h)
		}
	}
	b, logs := setup(t, 5, 20*time.Millisecond)
	b.callUser = "@boss"
	b.now = func() time.Time { return time.Date(2027, 1, 2, 23, 30, 0, 0, almaty) }
	b.Handle(context.Background(), msg(1, 77, "Сайт кофейни"))
	time.Sleep(70 * time.Millisecond)
	b.take(context.Background(), 77, 50)
	has(t, logs(), "⏰", `"disable_notification":true`)
	if strings.Contains(logs(), "/call") || strings.Contains(logs(), "/push") {
		t.Fatal(logs())
	}
}

func TestAcceptStopsAlarm(t *testing.T) {
	b, logs := setup(t, 5, 100*time.Millisecond)
	b.Handle(context.Background(), msg(1, 77, "Сайт кофейни"))
	cb := &Callback{ID: "c", Data: "take", From: User{ID: 1}, Message: &Message{ID: 50, Text: "🔔 Заказ #77\nОт: Аня"}}
	b.Handle(context.Background(), Update{ID: 2, Callback: cb})
	time.Sleep(250 * time.Millisecond)
	has(t, logs(), "взят в работу")
	if strings.Contains(logs(), "⏰") {
		t.Fatal(logs())
	}
}

func TestOwnerReply(t *testing.T) {
	b, logs := setup(t, 5)
	u := msg(9, 1, "")
	u.Message.ReplyTo = &Message{ID: 50, Text: "🔔 Заказ #77\nОт: Аня"}
	b.Handle(context.Background(), u)
	has(t, logs(), "copyMessage", `"chat_id":77`, "Отправлено клиенту")
}

func TestStrangerCannotAnswer(t *testing.T) {
	b, logs := setup(t, 5)
	u := msg(9, 66, "спам")
	u.Message.ReplyTo = &Message{Text: "🔔 Заказ #77\n"}
	b.Handle(context.Background(), u)
	if strings.Contains(logs(), `"chat_id":77`) {
		t.Fatal(logs())
	}
}

func TestLimitAndID(t *testing.T) {
	b, logs := setup(t, 1)
	for i := int64(1); i < 3; i++ {
		b.Handle(context.Background(), msg(i, 77, "Сайт кофейни"))
	}
	b.Handle(context.Background(), msg(3, 77, "/id"))
	has(t, logs(), "лимит", "OWNER_ID: 77")
}

func TestWebhookSecret(t *testing.T) {
	b, _ := setup(t, 5)
	for sec, want := range map[string]int{"s": 200, "bad": 403} {
		r := httptest.NewRequest("POST", "/webhook", strings.NewReader(`{"update_id":1}`))
		r.Header.Set("X-Telegram-Bot-Api-Secret-Token", sec)
		w := httptest.NewRecorder()
		b.webhook("s")(w, r)
		if w.Code != want {
			t.Fatal(sec, w.Code)
		}
	}
}

func count(l, s string) int { return strings.Count(l, s) }

func TestCallsAtOnceAndOnlyOnce(t *testing.T) {
	b, logs := setup(t, 5)
	b.callUser = "@boss"
	b.Handle(context.Background(), msg(1, 77, "Сайт кофейни"))
	b.Handle(context.Background(), msg(2, 77, "И ещё меню"))
	time.Sleep(100 * time.Millisecond)
	l := logs()
	has(t, l, "pinChatMessage", b.pushTopic, `"priority":5`)
	if count(l, "/call ") != 1 || count(l, "/push ") != 1 || count(l, "🔔") != 2 {
		t.Fatal(l)
	}
}

func TestFailedCallRetriesAndReports(t *testing.T) {
	b, logs := setup(t, 5)
	var mu sync.Mutex
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(503)
	}))
	defer s.Close()
	b.pushURL, b.retry = s.URL, time.Millisecond
	b.ring()
	mu.Lock()
	defer mu.Unlock()
	if calls != 3 {
		t.Fatal(calls)
	}
	has(t, logs(), "Не смог отправить громкий сигнал", "HTTP 503")
}

func TestRestoreAfterRestart(t *testing.T) {
	b, _ := setup(t, 5)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"ok":true,"result":{"pinned_message":{"message_id":50,"text":"🔔 Заказ #77\nОт: Аня"}}}`)
	}))
	defer s.Close()
	b.tgBase = s.URL
	b.restore(context.Background())
	if !b.isWaiting(77, 50) {
		t.Fatal("заказ не восстановлен")
	}
}

func TestKeepAwakeOnlyWithOrders(t *testing.T) {
	b, logs := setup(t, 5)
	go b.keepAwake(b.tgBase+"/ping", 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(logs(), "/ping") {
		t.Fatal("лишний запрос")
	}
	b.wait(77, 50)
	time.Sleep(100 * time.Millisecond)
	has(t, logs(), "/ping")
}

func TestGreetingAndStrangers(t *testing.T) {
	b, logs := setup(t, 5)
	b.callUser = "@boss"
	b.Handle(context.Background(), msg(1, 77, "/start"))
	b.Handle(context.Background(), msg(2, 77, "/call"))
	b.Handle(context.Background(), Update{ID: 3, Callback: &Callback{ID: "c", Data: "example", From: User{ID: 77}}})
	b.Handle(context.Background(), Update{ID: 4, Callback: &Callback{ID: "d", Data: "take", From: User{ID: 66},
		Message: &Message{ID: 50, Text: "🔔 Заказ #77\nОт: Аня"}}})
	l := logs()
	has(t, l, "Привет, Аня!", "Пример заказа:")
	if strings.Contains(l, b.pushTopic) || strings.Contains(l, "/call ") || strings.Contains(l, "взят в работу") {
		t.Fatal(l)
	}
}

func TestFlood(t *testing.T) {
	b, _ := setup(t, 5)
	b.minute = time.Now().Unix() / 60
	n := 0
	for i := 0; i < perMinute+5; i++ {
		if b.flood(77) {
			n++
		}
	}
	if n == 0 || b.flood(1) {
		t.Fatal(n)
	}
}

func TestPushHidesCustomerAndToken(t *testing.T) {
	b, logs := setup(t, 5)
	b.Handle(context.Background(), msg(1, 77, "Сайт кофейни"))
	time.Sleep(50 * time.Millisecond)
	found := false
	for _, line := range strings.Split(logs(), "\n") {
		if strings.HasPrefix(line, "/push ") {
			found = true
			if strings.Contains(line, "Аня") || strings.Contains(line, "кофейни") || strings.Contains(line, "TOK") {
				t.Fatal(line)
			}
		}
	}
	if !found {
		t.Fatal("сигнала нет")
	}
}

func TestOwnerCallCommand(t *testing.T) {
	b, logs := setup(t, 5)
	b.Handle(context.Background(), msg(1, 1, "/call"))
	has(t, logs(), "/push ", b.pushTopic, "Пробный сигнал отправлен")
}
