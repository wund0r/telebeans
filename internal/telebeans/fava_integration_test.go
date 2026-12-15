package telebeans

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testFavaBinary = flag.String("fava-test-binary", os.Getenv("TELEBEANS_TEST_FAVA"), "Fava executable for integration tests")

const fixture = `option "title" "Test"
option "operating_currency" "RSD"
option "operating_currency" "EUR"
include "current.beancount"
`
const currentFixture = `2020-01-01 custom "fava-option" "default-file" "current.beancount"
2020-01-01 open Assets:Raif:RSD RSD
2020-01-01 open Assets:Cash:RSD RSD
2020-01-01 open Assets:Cash:EUR EUR
2020-01-01 open Assets:Raif:EUR EUR
2020-01-01 open Expenses:Жизнь:Едим:Дома
2020-01-01 open Expenses:Жизнь:Едим:Кафе
2020-01-01 open Expenses:Дом:Аренда
`

func disposableFava(t *testing.T) (*Fava, string) {
	t.Helper()
	return disposableFavaWithSource(t, currentFixture)
}

func disposableFavaWithSource(t *testing.T, source string) (*Fava, string) {
	t.Helper()
	binary := *testFavaBinary
	if binary == "" {
		t.Skip("set TELEBEANS_TEST_FAVA to a Fava executable to run real API integration tests")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "all.beancount")
	current := filepath.Join(dir, "current.beancount")
	for p, s := range map[string]string{root: fixture, current: source} {
		if err := os.WriteFile(p, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	cmd := exec.Command(binary, "--host", "127.0.0.1", "--port", fmt.Sprint(port), root)
	cmd.Dir = dir
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	f := NewFava(fmt.Sprintf("http://127.0.0.1:%d/test", port))
	for n := 0; n < 100; n++ {
		if _, err = f.Ledger(context.Background()); err == nil {
			return f, current
		}
		if strings.Contains(err.Error(), "HTTP 500") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cmd.Process.Kill()
	cmd.Wait()
	t.Fatalf("Fava failed to start: %v\n%s", err, output.String())
	return nil, ""
}

type telegramFake struct {
	t          *testing.T
	latest     string
	keyboard   Keyboard
	id         int64
	calls      int
	missing    map[int64]bool
	failMethod string
	failCount  int
}

func (fake *telegramFake) serve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text      string `json:"text"`
		ChatID    int64  `json:"chat_id"`
		MessageID int64  `json:"message_id"`
		Markup    struct {
			Keyboard Keyboard `json:"inline_keyboard"`
		} `json:"reply_markup"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fake.t.Error(err)
	}
	fake.calls++
	method := filepath.Base(r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	if method == fake.failMethod && fake.failCount > 0 {
		fake.failCount--
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 500, "description": "temporary Telegram failure"})
		return
	}
	if method == "editMessageText" && fake.missing[body.MessageID] {
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message to edit not found"})
		return
	}
	switch method {
	case "sendMessage":
		fake.id++
		fallthrough
	case "editMessageText":
		fake.latest = body.Text
		fake.keyboard = body.Markup.Keyboard
	}
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": fake.id, "chat": map[string]any{"id": body.ChatID, "type": "private"}}})
}

func TestFavaWritesSurviveMissingMessagesAndDeliveryFailure(t *testing.T) {
	f, current := disposableFava(t)
	cfg := testConfig()
	cfg.DBPath = filepath.Join(t.TempDir(), "state.db")
	state, err := OpenState(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	fake := &telegramFake{t: t, missing: map[int64]bool{}}
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer server.Close()
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, cfg.Location)
	app := &App{Config: cfg, State: state, Fava: f, Telegram: &Telegram{Base: server.URL, HTTP: server.Client()}, Now: func() time.Time { return now }}
	t.Cleanup(func() { app.State.Close() })
	if err = recoverySend(app, 1, "дома 350"); err != nil {
		t.Fatal(err)
	}
	i := recoveryInteraction(t, app, "m123_1")
	fake.missing[i.MessageID] = true
	// An in-flight button press races with auto-deletion of its card.
	if err = recoveryClick(app, i.MessageID, "edit:"+i.Key); err != nil {
		t.Fatal(err)
	}
	replaced := recoveryInteraction(t, app, i.Key)
	if replaced.MessageID == i.MessageID {
		t.Fatal("missing message was not replaced")
	}
	if err = recoveryClick(app, replaced.MessageID, "amount:"+i.Key); err != nil {
		t.Fatal(err)
	}
	fake.failMethod, fake.failCount = "editMessageText", 1
	err = recoverySend(app, 2, "450")
	var committed *ledgerActionError
	if !errors.As(err, &committed) {
		t.Fatalf("lost successful edit outcome: %v", err)
	}
	i = recoveryInteraction(t, app, i.Key)
	if !i.DeliveryPending || i.Draft != nil || i.Mode != "" {
		t.Fatalf("edit outcome not persisted: %+v", i)
	}
	entry, err := f.Find(context.Background(), i.LedgerID)
	if err != nil || entry == nil {
		t.Fatalf("missing edited transaction: %v", err)
	}
	draft, err := DraftFromContext(*entry)
	if err != nil || draft.Expenses[0].Minor != 45000 {
		t.Fatalf("failed Telegram delivery lost edit: %+v %v", draft, err)
	}
	if err = app.State.Close(); err != nil {
		t.Fatal(err)
	}
	app.State, err = OpenState(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	fake.missing[i.MessageID] = true
	now = now.Add(24 * time.Hour)
	if err = app.Deliveries(context.Background()); err != nil {
		t.Fatal(err)
	}
	i = recoveryInteraction(t, app, i.Key)
	if i.DeliveryPending || !strings.Contains(fake.latest, "450 RSD") {
		t.Fatalf("confirmation did not recover current contents: %+v %s", i, fake.latest)
	}
	contents, err := os.ReadFile(current)
	if err != nil || strings.Count(string(contents), `telebeans_id: "m123_1"`) != 1 {
		t.Fatalf("recovery duplicated the expense: %s %v", contents, err)
	}
	if err = recoverySend(app, 3, "/recent"); err != nil {
		t.Fatal(err)
	}
	if err = recoveryClick(app, fake.id, fake.button(t, "Открыть")); err != nil {
		t.Fatal(err)
	}
	i = recoveryInteraction(t, app, i.Key)
	fake.failMethod, fake.failCount = "editMessageText", 1
	err = recoveryClick(app, i.MessageID, "undo:"+i.Key)
	if !errors.As(err, &committed) {
		t.Fatalf("lost successful undo outcome: %v", err)
	}
	if err = app.Deliveries(context.Background()); err != nil {
		t.Fatal(err)
	}
	entry, err = f.Find(context.Background(), i.LedgerID)
	if err != nil || entry != nil || recoveryInteraction(t, app, i.Key).DeliveryPending {
		t.Fatalf("undo did not survive delivery failure: %+v %v", entry, err)
	}
}
func (fake *telegramFake) button(t *testing.T, text string) string {
	t.Helper()
	for _, row := range fake.keyboard {
		for _, b := range row {
			if strings.Contains(b.Text, text) {
				return b.Data
			}
		}
	}
	t.Fatalf("no button %s: %+v", text, fake.keyboard)
	return ""
}

func TestTelegramFavaWorkflow(t *testing.T) {
	f, current := disposableFava(t)
	ctx := context.Background()
	state, err := OpenState(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	fake := &telegramFake{t: t}
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer server.Close()
	app := App{Config: testConfig(), Fava: f, Telegram: &Telegram{Base: server.URL, HTTP: server.Client()}, State: state}
	messageID := int64(0)
	send := func(text string) {
		t.Helper()
		messageID++
		err := app.Handle(ctx, Update{ID: messageID, Message: &Message{ID: messageID, From: User{123}, Chat: Chat{123, "private"}, Date: time.Date(2026, 10, 3, 10, 0, 0, 0, time.UTC).Unix(), Text: text}})
		if err != nil {
			t.Fatal(err)
		}
	}
	click := func(label string) {
		t.Helper()
		data := fake.button(t, label)
		err := app.Handle(ctx, Update{Callback: &Callback{ID: "callback", From: User{123}, Message: Message{ID: fake.id, Chat: Chat{123, "private"}}, Data: data}})
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(id, payment, amount, narration string) {
		t.Helper()
		e, err := f.Find(ctx, id)
		if err != nil || e == nil {
			t.Fatalf("missing %s: %v; Telegram: %s", id, err, fake.latest)
		}
		d, err := DraftFromEntry(e.Entry)
		if err != nil || d.Payment != payment || FormatAmount(d.Expenses[0].Minor) != amount || d.Narration != narration {
			t.Fatalf("wrong entry %+v: %v", d, err)
		}
		i, err := state.Get(id)
		if err != nil || i == nil || i.Draft != nil {
			t.Fatalf("saved transaction must only be a ledger reference: %+v %v", i, err)
		}
	}
	send("дома 350 2026-09-30")
	check("m123_1", "Assets:Raif:RSD", "350", "Еда")
	entry, err := f.Find(ctx, "m123_1")
	if err != nil || entry == nil || entry.Entry.Date != "2026-09-30" {
		t.Fatalf("explicit date did not reach Fava: %+v %v", entry, err)
	}
	contents, _ := os.ReadFile(current)
	if !strings.Contains(string(contents), "telebeans_id: \"m123_1\"") {
		t.Fatal("entry did not reach configured current.beancount")
	}
	click("Оплата:")
	click("Cash › RSD")
	check("m123_1", "Assets:Cash:RSD", "350", "Еда")
	click("Изменить")
	click("Сумма")
	send("350,50")
	check("m123_1", "Assets:Cash:RSD", "350.50", "Еда")
	click("Изменить")
	click("Описание")
	send("хлеб и \"молоко\"")
	check("m123_1", "Assets:Cash:RSD", "350.50", "хлеб и \"молоко\"")
	// Re-delivery of the original Telegram message keeps one transaction.
	if err = app.Handle(ctx, Update{Message: &Message{ID: 1, From: User{123}, Chat: Chat{123, "private"}, Date: time.Now().Unix(), Text: "дома 350"}}); err != nil {
		t.Fatal(err)
	}
	check("m123_1", "Assets:Cash:RSD", "350.50", "хлеб и \"молоко\"")
	send("аренда 400 EUR за октябрь")
	if e, err := f.Find(ctx, "m123_4"); err != nil || e != nil {
		t.Fatalf("EUR saved before choosing payment: %v %+v", err, e)
	}
	click("Cash › EUR")
	check("m123_4", "Assets:Cash:EUR", "400", "за октябрь")
	send("блины 500")
	click("Жизнь › Едим › Кафе")
	check("m123_5", "Assets:Raif:RSD", "500", "блины")
	click("Запомнить")
	send("блины 600")
	check("m123_6", "Assets:Raif:RSD", "600", "блины")
	click("Отменить")
	e, err := f.Find(ctx, "m123_6")
	if err != nil || e != nil {
		t.Fatalf("undo failed: %+v %v", e, err)
	}
	before := fake.calls
	if err = app.Handle(ctx, Update{Message: &Message{ID: 100, From: User{999}, Chat: Chat{123, "private"}, Text: "дома 100"}}); err != nil {
		t.Fatal(err)
	}
	if fake.calls != before {
		t.Fatal("replied to unauthorized user")
	}
	app.Config.Reminders = []Reminder{{ID: "rent", Narration: "Счёт", Day: 1, Time: "10:00", Currency: "RSD", Postings: []ReminderPosting{{"Expenses:Дом:Аренда", "1000"}, {"Expenses:Жизнь:Едим:Дома", "200"}}}}
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, app.Config.Location)
	if err = app.Reminders(ctx, now); err != nil {
		t.Fatal(err)
	}
	click("Изменить сумму")
	send("1100 250")
	click("Добавить")
	check("rrent_202610", "Assets:Raif:RSD", "1100", "Счёт")
	e, err = f.Find(ctx, "rrent_202610")
	if err != nil || len(e.Entry.Postings) != 3 || e.Entry.Postings[2].Amount != "-1350 RSD" {
		t.Fatalf("split bill: %+v %v", e, err)
	}
	before = fake.calls
	if err = app.Reminders(ctx, now); err != nil {
		t.Fatal(err)
	}
	if fake.calls != before {
		t.Fatal("repeated paid reminder")
	}

	checkExchange := func(id, date, payment, received, total, narration string) {
		t.Helper()
		e, err := f.Find(ctx, id)
		if err != nil || e == nil {
			t.Fatalf("missing exchange %s: %v; Telegram: %s", id, err, fake.latest)
		}
		d, err := DraftFromContext(*e)
		if err != nil || d.Exchange == nil || d.Date != date || d.Currency != "EUR" || d.Payment != payment || d.Narration != narration || d.Exchange.Account != "Assets:Cash:EUR" || FormatAmount(d.Exchange.Minor) != received || FormatAmount(d.Exchange.TotalMinor) != total || d.Exchange.TotalCurrency != "RSD" {
			t.Fatalf("wrong exchange: %+v %v", d, err)
		}
		foundTotal, foundInferred := false, false
		for _, line := range strings.Split(e.Source, "\n") {
			fields := strings.Join(strings.Fields(line), " ")
			if fields == "Assets:Cash:EUR "+received+" EUR @@ "+total+" RSD" {
				foundTotal = true
			}
			if fields == payment {
				foundInferred = true
			}
		}
		if !foundTotal || !foundInferred {
			t.Fatalf("exchange source does not retain @@ and inferred payment:\n%s", e.Source)
		}
		i, err := state.Get(id)
		if err != nil || i == nil || i.Draft != nil {
			t.Fatalf("exchange mirrored in bot state: %+v %v", i, err)
		}
		var errors []json.RawMessage
		if err = f.call(ctx, "GET", "errors", nil, nil, &errors); err != nil || len(errors) != 0 {
			t.Fatalf("unbalanced exchange: %s %v", errors, err)
		}
	}
	send("2026-09-12 евро 500 @@ 59000")
	exchangeID := fmt.Sprintf("m123_%d", messageID)
	checkExchange(exchangeID, "2026-09-12", "Assets:Cash:RSD", "500", "59000", "купил евро")
	click("Оплата:")
	for _, row := range fake.keyboard {
		for _, button := range row {
			if strings.Contains(button.Text, "EUR") {
				t.Fatal("offered EUR as payment for an RSD purchase")
			}
		}
	}
	click("Raif › RSD")
	checkExchange(exchangeID, "2026-09-12", "Assets:Raif:RSD", "500", "59000", "купил евро")
	click("Изменить")
	click("Сумма")
	send("3 100")
	checkExchange(exchangeID, "2026-09-12", "Assets:Raif:RSD", "3", "100", "купил евро")
	click("Изменить")
	click("Дата")
	send("2026-09-11")
	checkExchange(exchangeID, "2026-09-11", "Assets:Raif:RSD", "3", "100", "купил евро")
	click("Изменить")
	click("Описание")
	send("обмен валюты")
	checkExchange(exchangeID, "2026-09-11", "Assets:Raif:RSD", "3", "100", "обмен валюты")
	click("Отменить")
	e, err = f.Find(ctx, exchangeID)
	if err != nil || e != nil {
		t.Fatalf("exchange undo failed: %+v %v", e, err)
	}
	send("евро 3 @@ 100")
	exchangeID = fmt.Sprintf("m123_%d", messageID)
	checkExchange(exchangeID, "2026-10-03", "Assets:Cash:RSD", "3", "100", "купил евро")
	click("Отменить")
}
