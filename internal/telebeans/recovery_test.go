package telebeans

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type recoveryTransport func(*http.Request) (*http.Response, error)

func (f recoveryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func recoveryResponse(t *testing.T, body any) (*http.Response, error) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
}

type recoveryMessage struct {
	Text      string `json:"text"`
	MessageID int64  `json:"message_id"`
	Markup    struct {
		Keyboard Keyboard `json:"inline_keyboard"`
	} `json:"reply_markup"`
}

type recoveryTelegram struct {
	t          *testing.T
	messages   map[int64]recoveryMessage
	nextID     int64
	latest     recoveryMessage
	calls      []string
	failMethod string
	failCount  int
	failCode   int
	failText   string
	network    bool
}

func (fake *recoveryTelegram) request(r *http.Request) (*http.Response, error) {
	method := filepath.Base(r.URL.Path)
	fake.calls = append(fake.calls, method)
	var body recoveryMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fake.t.Fatal(err)
	}
	if fake.failCount > 0 && method == fake.failMethod {
		fake.failCount--
		if fake.network {
			return nil, errors.New("temporary network failure")
		}
		return recoveryResponse(fake.t, map[string]any{"ok": false, "error_code": fake.failCode, "description": fake.failText})
	}
	switch method {
	case "sendMessage":
		fake.nextID++
		body.MessageID = fake.nextID
	case "editMessageText":
		if _, exists := fake.messages[body.MessageID]; !exists {
			return recoveryResponse(fake.t, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message to edit not found"})
		}
	default:
		return recoveryResponse(fake.t, map[string]any{"ok": true, "result": true})
	}
	fake.messages[body.MessageID] = body
	fake.latest = body
	return recoveryResponse(fake.t, map[string]any{"ok": true, "result": map[string]any{"message_id": body.MessageID, "chat": map[string]any{"id": 123, "type": "private"}}})
}

type recoveryFava struct {
	t             *testing.T
	entries       map[string]EntryContext
	writes        []string
	contextReads  int
	failContextAt int
}

func (fake *recoveryFava) request(r *http.Request) (*http.Response, error) {
	var result any
	switch filepath.Base(r.URL.Path) {
	case "changed":
		result = false
	case "ledger_data":
		result = Ledger{Accounts: []string{"Assets:Raif:RSD", "Assets:Cash:RSD", "Expenses:Жизнь:Едим:Дома", "Expenses:Дом:Аренда"}, Currencies: []string{"RSD"}}
	case "query":
		_, id, _ := strings.Cut(r.URL.Query().Get("query_string"), "entry_meta('telebeans_id') = '")
		id = strings.TrimSuffix(id, "'")
		rows := [][]string{}
		if _, exists := fake.entries[id]; exists {
			rows = append(rows, []string{id})
		}
		result = map[string]any{"rows": rows}
	case "context":
		fake.contextReads++
		if fake.contextReads == fake.failContextAt {
			return nil, errors.New("temporary ledger read failure")
		}
		result = fake.entries[r.URL.Query().Get("entry_hash")]
	case "add_entries":
		var body struct{ Entries []Transaction }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			fake.t.Fatal(err)
		}
		for _, entry := range body.Entries {
			id := entry.ID()
			source := entry.Date + " * " + strconv.Quote(entry.Narration) + "\n  telebeans_id: " + strconv.Quote(id) + "\n"
			for _, posting := range entry.Postings {
				source += "  " + posting.Account + "  " + posting.Amount + "\n"
			}
			fake.entries[id] = EntryContext{Entry: entry, Source: source, Checksum: "checksum"}
			fake.writes = append(fake.writes, "add:"+id)
		}
	case "source_slice":
		if r.Method == http.MethodDelete {
			id := r.URL.Query().Get("entry_hash")
			delete(fake.entries, id)
			fake.writes = append(fake.writes, "delete:"+id)
		} else {
			var body struct {
				Hash   string `json:"entry_hash"`
				Source string `json:"source"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				fake.t.Fatal(err)
			}
			entry := fake.entries[body.Hash]
			entry.Source = body.Source
			fake.entries[body.Hash] = entry
			fake.writes = append(fake.writes, "edit:"+body.Hash)
		}
	default:
		fake.t.Fatalf("unexpected Fava request: %s", r.URL.Path)
	}
	return recoveryResponse(fake.t, map[string]any{"data": result})
}

func newRecoveryApp(t *testing.T) (*App, *recoveryTelegram, *recoveryFava, *time.Time) {
	t.Helper()
	cfg := testConfig()
	cfg.DBPath = filepath.Join(t.TempDir(), "state.db")
	state, err := OpenState(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	tg := &recoveryTelegram{t: t, messages: map[int64]recoveryMessage{}, nextID: 1000, failCode: 500, failText: "temporary Telegram failure"}
	fava := &recoveryFava{t: t, entries: map[string]EntryContext{}}
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, cfg.Location)
	app := &App{Config: cfg, State: state, Now: func() time.Time { return now },
		Telegram: &Telegram{Base: "https://telegram.test", HTTP: &http.Client{Transport: recoveryTransport(tg.request)}},
		Fava:     &Fava{URL: "https://fava.test", HTTP: &http.Client{Transport: recoveryTransport(fava.request)}}}
	t.Cleanup(func() { app.State.Close() })
	return app, tg, fava, &now
}

func recoverySend(a *App, id int64, text string) error {
	return a.Handle(context.Background(), Update{Message: &Message{ID: id, From: User{123}, Chat: Chat{123, "private"}, Date: a.now().Unix(), Text: text}})
}

func recoveryClick(a *App, message int64, data string) error {
	return a.Handle(context.Background(), Update{Callback: &Callback{ID: "callback", From: User{123}, Message: Message{ID: message, Chat: Chat{123, "private"}}, Data: data}})
}

func recoveryInteraction(t *testing.T, a *App, key string) *Interaction {
	t.Helper()
	i, err := a.State.Get(key)
	if err != nil || i == nil {
		t.Fatalf("missing interaction %s: %+v %v", key, i, err)
	}
	return i
}

func TestRenderRecoversOnlyMissingMessages(t *testing.T) {
	for _, name := range []string{"missing", "network", "server", "forbidden", "unchanged"} {
		t.Run(name, func(t *testing.T) {
			a, tg, _, _ := newRecoveryApp(t)
			i := &Interaction{Key: "test", ChatID: 123, MessageID: 999, LedgerID: "test"}
			if name != "missing" {
				tg.failMethod, tg.failCount = "editMessageText", 1
				switch name {
				case "network":
					tg.network = true
				case "forbidden":
					tg.failCode, tg.failText = 403, "message to edit not found"
				case "unchanged":
					tg.failCode, tg.failText = 400, "Bad Request: message is not modified"
				}
			}
			err := a.render(context.Background(), i, "saved", Keyboard{{{Text: "Undo", Data: "undo:test"}}})
			wantSuccess := name == "missing" || name == "unchanged"
			if (err == nil) != wantSuccess {
				t.Fatalf("render: %v", err)
			}
			wantCalls := "editMessageText"
			if name == "missing" {
				wantCalls += ",sendMessage"
			}
			if strings.Join(tg.calls, ",") != wantCalls {
				t.Fatalf("unexpected fallback: %v", tg.calls)
			}
			stored := recoveryInteraction(t, a, "test")
			if stored.Key != "test" || stored.LedgerID != "test" || (stored.MessageID != 999) != (name == "missing") {
				t.Fatalf("lost reference or message ID: %+v", stored)
			}
		})
	}
}

func TestSnoozeAlwaysSendsFreshReminder(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprint(deleted), func(t *testing.T) {
			a, tg, fava, now := newRecoveryApp(t)
			a.Config.Reminders = []Reminder{{ID: "rent", Day: 1, Time: "10:00", Narration: "Rent", Postings: []ReminderPosting{{"Expenses:Дом:Аренда", "1000"}}}}
			if err := a.Reminders(context.Background(), *now); err != nil {
				t.Fatal(err)
			}
			i := recoveryInteraction(t, a, "rrent_202610")
			*now = now.Add(time.Hour)
			if err := recoveryClick(a, i.MessageID, "snooze:"+i.Key); err != nil {
				t.Fatal(err)
			}
			if deleted {
				delete(tg.messages, i.MessageID)
			}
			*now = now.Add(24*time.Hour - time.Second)
			tg.calls = nil
			if err := a.Reminders(context.Background(), *now); err != nil || len(tg.calls) != 0 {
				t.Fatalf("early reminder: %v %v", err, tg.calls)
			}
			*now = now.Add(time.Second)
			if err := a.Reminders(context.Background(), *now); err != nil {
				t.Fatal(err)
			}
			if strings.Join(tg.calls, ",") != "sendMessage" || recoveryInteraction(t, a, i.Key).MessageID == i.MessageID {
				t.Fatalf("reminder was not newly sent: %v", tg.calls)
			}
			if len(fava.writes) != 0 {
				t.Fatal("snooze wrote to ledger")
			}
			status, _, err := a.State.Reminder("rent/2026-10")
			if err != nil || status != "prompted" {
				t.Fatalf("reminder state: %s %v", status, err)
			}
			tg.calls = nil
			if err := a.Reminders(context.Background(), *now); err != nil || len(tg.calls) != 0 {
				t.Fatalf("repeated reminder: %v %v", err, tg.calls)
			}
		})
	}
}

func TestExpiredEditsDoNotConsumeNewExpenses(t *testing.T) {
	for _, mode := range []string{"amount", "narration", "date", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			a, tg, fava, now := newRecoveryApp(t)
			if err := recoverySend(a, 1, "дома 350"); err != nil {
				t.Fatal(err)
			}
			i := recoveryInteraction(t, a, "m123_1")
			oldMessage := i.MessageID
			action := mode
			if mode == "legacy" {
				action = "narration"
			}
			if err := recoveryClick(a, i.MessageID, action+":"+i.Key); err != nil {
				t.Fatal(err)
			}
			i = recoveryInteraction(t, a, i.Key)
			if i.MessageID == oldMessage || i.PendingUntil != now.Add(editTimeout).Unix() {
				t.Fatalf("edit lifetime: %+v", i)
			}
			if mode == "legacy" {
				i.PendingUntil = 0
				if err := a.State.Save(i); err != nil {
					t.Fatal(err)
				}
			} else {
				*now = now.Add(editTimeout)
			}
			delete(tg.messages, i.MessageID)
			if err := recoverySend(a, 2, "дома 500"); err != nil {
				t.Fatal(err)
			}
			if strings.Join(fava.writes, ",") != "add:m123_1,add:m123_2" || fava.entries["m123_1"].Entry.Narration != "Еда" {
				t.Fatalf("new expense edited old record: %v", fava.writes)
			}
			pending, err := a.State.Pending(123)
			if err != nil || pending != nil {
				t.Fatalf("expired pending survived: %+v %v", pending, err)
			}
		})
	}
}

func TestSnoozeSurvivesYearBoundary(t *testing.T) {
	a, tg, fava, now := newRecoveryApp(t)
	*now = time.Date(2026, 12, 31, 12, 0, 0, 0, a.Config.Location)
	a.Config.Reminders = []Reminder{{ID: "rent", Day: 31, Time: "10:00", Narration: "Rent", Postings: []ReminderPosting{{"Expenses:Дом:Аренда", "1000"}}}}
	if err := a.Reminders(context.Background(), *now); err != nil {
		t.Fatal(err)
	}
	i := recoveryInteraction(t, a, "rrent_202612")
	if err := recoveryClick(a, i.MessageID, "snooze:"+i.Key); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(24 * time.Hour)
	delete(tg.messages, i.MessageID)
	tg.calls = nil
	if err := a.Reminders(context.Background(), *now); err != nil {
		t.Fatal(err)
	}
	i = recoveryInteraction(t, a, i.Key)
	if strings.Join(tg.calls, ",") != "sendMessage" || i.Reminder != "rent/2026-12" || i.Draft.Date != "2026-12-31" || len(fava.writes) != 0 {
		t.Fatalf("snooze moved to another month or lost draft: %+v %v", i, tg.calls)
	}
}

func TestDeliveryReconcilesExternallyDeletedTransaction(t *testing.T) {
	a, tg, fava, _ := newRecoveryApp(t)
	tg.failMethod, tg.failCount = "sendMessage", 1
	if err := recoverySend(a, 1, "дома 350"); err == nil {
		t.Fatal("expected failed confirmation")
	}
	delete(fava.entries, "m123_1")
	if err := a.Deliveries(context.Background()); err != nil {
		t.Fatal(err)
	}
	i := recoveryInteraction(t, a, "m123_1")
	if !i.Deleted || i.DeliveryPending || len(fava.writes) != 1 || !strings.Contains(tg.latest.Text, "уже удалена") {
		t.Fatalf("recovery did not reconcile ledger deletion: %+v %s", i, tg.latest.Text)
	}
}

func TestFailedEditPromptDoesNotLeavePendingInput(t *testing.T) {
	a, tg, _, _ := newRecoveryApp(t)
	if err := recoverySend(a, 1, "дома 350"); err != nil {
		t.Fatal(err)
	}
	i := recoveryInteraction(t, a, "m123_1")
	tg.failMethod, tg.failCount = "sendMessage", 1
	if err := recoveryClick(a, i.MessageID, "narration:"+i.Key); err == nil {
		t.Fatal("expected failed prompt")
	}
	pending, err := a.State.Pending(123)
	if err != nil || pending != nil {
		t.Fatalf("invisible prompt captured input: %+v %v", pending, err)
	}
}

func TestLedgerDeliveryRecoveryDoesNotRepeatWrites(t *testing.T) {
	for _, action := range []string{"add", "edit", "undo"} {
		t.Run(action, func(t *testing.T) {
			a, tg, fava, now := newRecoveryApp(t)
			var err error
			if action == "add" {
				tg.failMethod, tg.failCount = "sendMessage", 1
				err = recoverySend(a, 1, "дома 350")
			} else {
				if err = recoverySend(a, 1, "дома 350"); err != nil {
					t.Fatal(err)
				}
				i := recoveryInteraction(t, a, "m123_1")
				if action == "edit" {
					if err = recoveryClick(a, i.MessageID, "amount:"+i.Key); err != nil {
						t.Fatal(err)
					}
				}
				fava.writes = nil
				tg.failMethod, tg.failCount = "editMessageText", 1
				if action == "edit" {
					err = recoverySend(a, 2, "450")
				} else {
					err = recoveryClick(a, i.MessageID, "undo:"+i.Key)
				}
			}
			var committed *ledgerActionError
			if !errors.As(err, &committed) || !committed.retry {
				t.Fatalf("lost ledger success: %v", err)
			}
			if strings.Contains(tg.latest.Text, "Не получилось") || !strings.Contains(tg.latest.Text, "Fava") {
				t.Fatalf("misleading failure message: %s", tg.latest.Text)
			}
			i := recoveryInteraction(t, a, "m123_1")
			if i.LedgerID != i.Key || !i.DeliveryPending || i.Draft != nil || i.Mode != "" || i.Deleted != (action == "undo") {
				t.Fatalf("outcome was not durable: %+v", i)
			}
			if len(fava.writes) != 1 {
				t.Fatalf("unexpected ledger writes: %v", fava.writes)
			}
			// Restart and expire the old card before retrying delivery.
			if err = a.State.Close(); err != nil {
				t.Fatal(err)
			}
			a.State, err = OpenState(a.Config.DBPath)
			if err != nil {
				t.Fatal(err)
			}
			delete(tg.messages, i.MessageID)
			*now = now.Add(24 * time.Hour)
			if err = a.Deliveries(context.Background()); err != nil {
				t.Fatal(err)
			}
			i = recoveryInteraction(t, a, i.Key)
			if i.DeliveryPending || i.MessageID == 0 || len(fava.writes) != 1 {
				t.Fatalf("delivery repeated write or remained pending: %+v %v", i, fava.writes)
			}
			tg.calls = nil
			if err = a.Deliveries(context.Background()); err != nil || len(tg.calls) != 0 {
				t.Fatalf("delivery repeated after success: %v %v", err, tg.calls)
			}
		})
	}
}

func TestLedgerOutcomePersistsBeforeConfirmationRead(t *testing.T) {
	a, _, fava, _ := newRecoveryApp(t)
	// Add's first context read succeeds; the confirmation read fails.
	fava.failContextAt = 2
	err := recoverySend(a, 1, "дома 350")
	var committed *ledgerActionError
	if !errors.As(err, &committed) {
		t.Fatalf("confirmation failure lost committed outcome: %v", err)
	}
	i := recoveryInteraction(t, a, "m123_1")
	if i.LedgerID != i.Key || !i.DeliveryPending || i.Draft != nil {
		t.Fatalf("confirmation read preceded persistence: %+v", i)
	}
	if err = a.Deliveries(context.Background()); err != nil || len(fava.writes) != 1 {
		t.Fatalf("recovery wrote again: %v %v", err, fava.writes)
	}
}

func TestBillStatusPersistsBeforeConfirmationRead(t *testing.T) {
	a, _, fava, now := newRecoveryApp(t)
	a.Config.Reminders = []Reminder{{ID: "rent", Day: 1, Time: "10:00", Narration: "Rent", Postings: []ReminderPosting{{"Expenses:Дом:Аренда", "1000"}}}}
	if err := a.Reminders(context.Background(), *now); err != nil {
		t.Fatal(err)
	}
	i := recoveryInteraction(t, a, "rrent_202610")
	fava.failContextAt = 2
	err := recoveryClick(a, i.MessageID, "add:"+i.Key)
	var committed *ledgerActionError
	if !errors.As(err, &committed) {
		t.Fatalf("expected confirmation read failure: %v", err)
	}
	status, _, err := a.State.Reminder("rent/2026-10")
	if err != nil || status != "added" || !recoveryInteraction(t, a, i.Key).DeliveryPending {
		t.Fatalf("confirmation failure hid payment status: %s %v", status, err)
	}
	if err = a.Deliveries(context.Background()); err != nil || len(fava.writes) != 1 {
		t.Fatalf("confirmation recovery repeated payment: %v %v", err, fava.writes)
	}
}

func TestRecentRestoresCardsFromCurrentLedger(t *testing.T) {
	a, tg, fava, now := newRecoveryApp(t)
	for id := int64(1); id <= 12; id++ {
		if err := recoverySend(a, id, "дома 350"); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(time.Minute)
	}
	entry := fava.entries["m123_12"]
	entry.Entry.Narration = "Changed in Fava"
	fava.entries["m123_12"] = entry
	if err := recoverySend(a, 20, "/recent"); err != nil {
		t.Fatal(err)
	}
	if len(tg.latest.Markup.Keyboard) != 10 || !strings.Contains(tg.latest.Text, "Changed in Fava") || tg.latest.Markup.Keyboard[0][0].Data != "open:m123_12" {
		t.Fatalf("recent did not use current data in order: %+v", tg.latest)
	}
	i := recoveryInteraction(t, a, "m123_12")
	oldMessage := i.MessageID
	if err := recoveryClick(a, tg.latest.MessageID, tg.latest.Markup.Keyboard[0][0].Data); err != nil {
		t.Fatal(err)
	}
	i = recoveryInteraction(t, a, i.Key)
	if i.MessageID == oldMessage || !strings.Contains(tg.latest.Text, "Changed in Fava") || len(fava.writes) != 12 {
		t.Fatalf("opening did not recreate card without writes: %+v", i)
	}
	if err := recoveryClick(a, oldMessage, "undo:"+i.Key); err == nil || len(fava.writes) != 12 {
		t.Fatal("stale card changed ledger")
	}
	before := len(tg.calls)
	if err := a.Handle(context.Background(), Update{Callback: &Callback{From: User{999}, Message: Message{Chat: Chat{123, "private"}}, Data: "open:" + i.Key}}); err != nil || len(tg.calls) != before {
		t.Fatal("unauthorized user opened a card")
	}
	delete(fava.entries, i.Key)
	if err := recoverySend(a, 21, "/recent"); err != nil || strings.Contains(tg.latest.Text, "Changed in Fava") {
		t.Fatalf("externally deleted record listed: %v %s", err, tg.latest.Text)
	}
}

func TestBillsShowStatusesAndUndoRestoresUnpaidBill(t *testing.T) {
	a, tg, _, now := newRecoveryApp(t)
	for n, status := range []string{"", "prompted", "added", "skipped", "snoozed"} {
		id := fmt.Sprintf("bill%d", n)
		a.Config.Reminders = append(a.Config.Reminders, Reminder{ID: id, Narration: id, Day: 1, Time: "10:00", Postings: []ReminderPosting{{"Expenses:Дом:Аренда", "1000"}}})
		if status != "" {
			if err := a.State.SetReminder(id+"/2026-10", status, now.Add(24*time.Hour).Unix()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := recoverySend(a, 1, "/bills"); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"не добавлен", "ожидает оплаты", "оплачен", "пропущен", "отложен до 04.10 12:00"} {
		if !strings.Contains(tg.latest.Text, label) {
			t.Fatalf("missing bill status %s: %s", label, tg.latest.Text)
		}
	}
	if err := recoverySend(a, 2, "/bill bill0"); err != nil {
		t.Fatal(err)
	}
	i := recoveryInteraction(t, a, "rbill0_202610")
	if err := recoveryClick(a, i.MessageID, "add:"+i.Key); err != nil {
		t.Fatal(err)
	}
	i = recoveryInteraction(t, a, i.Key)
	if err := recoveryClick(a, i.MessageID, "undo:"+i.Key); err != nil {
		t.Fatal(err)
	}
	status, _, err := a.State.Reminder("bill0/2026-10")
	if err != nil || status != "prompted" {
		t.Fatalf("undo kept bill paid: %s %v", status, err)
	}
	delete(tg.messages, i.MessageID)
	if err := recoverySend(a, 3, "/bill bill0"); err != nil {
		t.Fatal(err)
	}
	i = recoveryInteraction(t, a, i.Key)
	if i.Deleted || i.LedgerID != "" || i.Draft == nil {
		t.Fatalf("undone bill could not reopen: %+v", i)
	}
}
