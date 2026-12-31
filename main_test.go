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

func setup(t *testing.T, limit int, remind ...time.Duration) (*Bot, func() string) {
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
	return NewBot("TOK", s.URL, 1, limit, remind), func() string { mu.Lock(); defer mu.Unlock(); return logs.String() }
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
	b, logs := setup(t, 5, 10*time.Millisecond, 10*time.Millisecond)
	b.Handle(context.Background(), msg(1, 77, "Сайт кофейни"))
	b.Handle(context.Background(), msg(1, 77, "Сайт кофейни"))
	time.Sleep(200 * time.Millisecond)
	l := logs()
	has(t, l, `Заказ #77\nОт: Аня\n\nСайт кофейни`, "Заказ передан")
	if strings.Count(l, "⏰") != 2 || strings.Count(l, "🔔") != 1 {
		t.Fatal(l)
	}
}

func TestAcceptStopsAlarm(t *testing.T) {
	b, logs := setup(t, 5, 100*time.Millisecond)
	b.Handle(context.Background(), msg(1, 77, "Сайт кофейни"))
	cb := &Callback{ID: "c", From: User{ID: 1}, Message: &Message{ID: 50, Text: "🔔 Заказ #77\nОт: Аня"}}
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
