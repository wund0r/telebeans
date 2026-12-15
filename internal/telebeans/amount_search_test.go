package telebeans

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func stubAmountSearch(t *testing.T, app *App, entries []Transaction, failure bool) *[]string {
	t.Helper()
	base := app.Fava.HTTP.Transport
	queries := []string{}
	app.Fava.HTTP.Transport = recoveryTransport(func(r *http.Request) (*http.Response, error) {
		if filepath.Base(r.URL.Path) == "query" && strings.HasPrefix(r.URL.Query().Get("query_string"), "SELECT DISTINCT id, date") {
			if r.Method != http.MethodGet {
				t.Fatalf("search wrote to Fava: %s", r.Method)
			}
			queries = append(queries, r.URL.Query().Get("query_string"))
			if failure {
				return nil, errors.New("ledger unavailable")
			}
			rows := [][]string{}
			for n, entry := range entries {
				rows = append(rows, []string{fmt.Sprintf("search-%d", n), entry.Date})
			}
			return recoveryResponse(t, map[string]any{"data": map[string]any{"rows": rows}})
		}
		if filepath.Base(r.URL.Path) == "context" && strings.HasPrefix(r.URL.Query().Get("entry_hash"), "search-") {
			var n int
			if _, err := fmt.Sscanf(r.URL.Query().Get("entry_hash"), "search-%d", &n); err != nil || n >= len(entries) {
				t.Fatalf("unexpected context request: %s", r.URL)
			}
			return recoveryResponse(t, map[string]any{"data": EntryContext{Entry: entries[n]}})
		}
		return base.RoundTrip(r)
	})
	return &queries
}

func TestBareAmountSearch(t *testing.T) {
	for _, input := range []string{"1337", "1337.", "1337.50", "1337,50"} {
		t.Run(input, func(t *testing.T) {
			app, tg, ledger, now := newRecoveryApp(t)
			// The configured timezone is already November 7, despite the UTC date.
			*now = time.Date(2026, 11, 6, 23, 30, 0, 0, time.UTC)
			minor, err := ParseAmount(input)
			if err != nil {
				t.Fatal(err)
			}
			queries := stubAmountSearch(t, app, []Transaction{{Date: "2026-11-06", Payee: "Shop", Narration: "Imported purchase", Postings: []Posting{{Account: "Assets:Cash:RSD", Amount: "-" + FormatAmount(minor) + " RSD"}}}}, false)
			if err = recoverySend(app, 1, input); err != nil {
				t.Fatal(err)
			}
			if len(*queries) != 1 || !strings.Contains((*queries)[0], "date >= 2026-08-07 AND date <= 2026-11-07") || !strings.Contains((*queries)[0], "currency = 'RSD'") {
				t.Fatalf("wrong date window or currency: %v", *queries)
			}
			for _, candidate := range nearbyAmounts(minor) {
				if !strings.Contains((*queries)[0], "-"+FormatAmount(candidate)) {
					t.Fatalf("missing neighboring amount: %s", (*queries)[0])
				}
			}
			if !strings.Contains(tg.latest.Text, "2026-11-06 · Shop · Imported purchase") || !strings.Contains(tg.latest.Text, FormatAmount(minor)+" RSD ← Assets:Cash:RSD") || len(tg.latest.Markup.Keyboard) != 0 {
				t.Fatalf("incorrect search result: %+v", tg.latest)
			}
			i, err := app.State.Get("m123_1")
			if err != nil || i != nil || len(ledger.writes) != 0 {
				t.Fatalf("lookup created an interaction or ledger entry: %+v %v %v", i, ledger.writes, err)
			}
		})
	}
}

func TestAmountSearchEmptyAndUnavailable(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprint(failure), func(t *testing.T) {
			app, tg, _, _ := newRecoveryApp(t)
			stubAmountSearch(t, app, nil, failure)
			err := recoverySend(app, 1, "1337")
			if (err != nil) != failure || strings.Join(tg.calls, ",") != "sendMessage" {
				t.Fatalf("expected one reply: %v %v", err, tg.calls)
			}
			if strings.Contains(tg.latest.Text, "Ничего не найдено") == failure {
				t.Fatalf("ledger error was reported as an empty search: %s", tg.latest.Text)
			}
		})
	}
}

func TestAmountSearchPreservesActiveEdits(t *testing.T) {
	for _, mode := range []string{"amount", "narration", "date"} {
		t.Run(mode, func(t *testing.T) {
			app, _, ledger, _ := newRecoveryApp(t)
			if err := recoverySend(app, 1, "дома 350"); err != nil {
				t.Fatal(err)
			}
			i := recoveryInteraction(t, app, "m123_1")
			if err := recoveryClick(app, i.MessageID, mode+":"+i.Key); err != nil {
				t.Fatal(err)
			}
			queries := stubAmountSearch(t, app, nil, false)
			err := recoverySend(app, 2, "1337")
			if (err != nil) != (mode == "date") || len(*queries) != 0 {
				t.Fatalf("numeric edit became a lookup: %v %v", err, *queries)
			}
			if mode != "date" && strings.Join(ledger.writes, ",") != "add:m123_1,edit:m123_1" {
				t.Fatalf("numeric edit did not reach original entry: %v", ledger.writes)
			}
		})
	}
}

func TestAmountSearchAfterExpiredEdit(t *testing.T) {
	app, tg, ledger, now := newRecoveryApp(t)
	if err := recoverySend(app, 1, "дома 350"); err != nil {
		t.Fatal(err)
	}
	i := recoveryInteraction(t, app, "m123_1")
	if err := recoveryClick(app, i.MessageID, "amount:"+i.Key); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(editTimeout)
	queries := stubAmountSearch(t, app, nil, false)
	if err := recoverySend(app, 2, "1337"); err != nil {
		t.Fatal(err)
	}
	pending, err := app.State.Pending(123)
	if err != nil || pending != nil || len(*queries) != 1 || len(ledger.writes) != 1 || !strings.Contains(tg.latest.Text, "Ничего не найдено") {
		t.Fatalf("expired edit consumed lookup: %+v %v %v %v", pending, err, *queries, ledger.writes)
	}
}

func TestAmountSearchRejectsInvalidAndUnauthorizedInput(t *testing.T) {
	for _, text := range []string{"0", "1337.001", "92233720368547758.08", "1337 RSD"} {
		t.Run(text, func(t *testing.T) {
			app, _, ledger, _ := newRecoveryApp(t)
			queries := stubAmountSearch(t, app, nil, false)
			if err := recoverySend(app, 1, text); err == nil || len(*queries) != 0 || len(ledger.writes) != 0 {
				t.Fatalf("invalid input reached search or ledger: %v %v", err, *queries)
			}
		})
	}
	for _, msg := range []Message{{From: User{999}, Chat: Chat{123, "private"}, Text: "1337"}, {From: User{123}, Chat: Chat{123, "group"}, Text: "1337"}} {
		app, tg, _, _ := newRecoveryApp(t)
		queries := stubAmountSearch(t, app, nil, false)
		if err := app.Handle(context.Background(), Update{Message: &msg}); err != nil || len(*queries) != 0 || len(tg.calls) != 0 {
			t.Fatalf("unauthorized lookup: %v %v", err, *queries)
		}
	}
}

func TestMatchingWithdrawalUsesExactAssetUnits(t *testing.T) {
	for _, tc := range []struct {
		account, number, currency string
		want                      bool
	}{
		{"Assets:Bank:RSD", "-1337", "RSD", true},
		{"Assets:Bank:RSD", "-1336", "RSD", true},
		{"Assets:Bank:RSD", "-1338", "RSD", true},
		{"Assets:Bank:RSD", "-1337.000000", "RSD", true},
		{"Assets:Bank:RSD", "-1337.01", "RSD", false},
		{"Assets:Bank:RSD", "-1337.0001", "RSD", false},
		{"Assets:Bank:RSD", "1337", "RSD", false},
		{"Assets:Bank:EUR", "-1337", "EUR", false},
		{"Expenses:Food", "-1337", "RSD", false},
		{"Liabilities:Card:RSD", "-1337", "RSD", false},
	} {
		t.Run(tc.account+tc.number+tc.currency, func(t *testing.T) {
			_, got := matchingWithdrawal(Posting{Account: tc.account, Amount: tc.number + " " + tc.currency}, 133700, "RSD")
			if got != tc.want {
				t.Fatalf("matching withdrawal: %v, want %v", got, tc.want)
			}
		})
	}
	for _, amount := range []int64{1, 100, 101, math.MaxInt64} {
		for _, neighbor := range nearbyAmounts(amount) {
			if neighbor <= 0 || (neighbor != amount && neighbor != amount-100 && (amount > math.MaxInt64-100 || neighbor != amount+100)) {
				t.Fatalf("overflow or invalid neighboring amount: %d => %d", amount, neighbor)
			}
		}
	}
}

func TestAmountSearchCalendarMonthCutoff(t *testing.T) {
	for _, tc := range []struct{ now, since string }{{"2026-11-07", "2026-08-07"}, {"2026-05-31", "2026-02-28"}, {"2024-05-31", "2024-02-29"}, {"2027-01-31", "2026-10-31"}} {
		now, err := time.Parse("2006-01-02", tc.now)
		if err != nil {
			t.Fatal(err)
		}
		if got := amountSearchSince(now).Format("2006-01-02"); got != tc.since {
			t.Errorf("%s: got %s, want %s", tc.now, got, tc.since)
		}
	}
}

func TestAmountSearchKeepsLargeTransactionsWithinMessageLimit(t *testing.T) {
	app, tg, _, _ := newRecoveryApp(t)
	entries := []Transaction{}
	for n := 0; n < amountSearchLimit; n++ {
		entry := Transaction{Date: "2026-10-01", Payee: strings.Repeat("Ж", 1000), Narration: strings.Repeat("длинный текст\n", 100)}
		for p := 0; p < 100; p++ {
			entry.Postings = append(entry.Postings, Posting{Account: "Assets:" + strings.Repeat("A", 500), Amount: "-1337 RSD"})
		}
		entries = append(entries, entry)
	}
	stubAmountSearch(t, app, entries, false)
	if err := recoverySend(app, 1, "1337"); err != nil {
		t.Fatal(err)
	}
	if len([]rune(tg.latest.Text)) > 4096 || !strings.Contains(tg.latest.Text, "ещё списаний: 97") {
		t.Fatalf("large search exceeded Telegram's text limit: %d", len([]rune(tg.latest.Text)))
	}
}

func TestFavaAmountSearch(t *testing.T) {
	source := currentFixture + `
2020-01-01 open Liabilities:Card:RSD RSD

2026-08-06 * "Too old"
  Expenses:Жизнь:Едим:Дома  4444 RSD
  Assets:Raif:RSD
2026-08-07 * "Boundary"
  Expenses:Жизнь:Едим:Дома  4444 RSD
  Assets:Raif:RSD
2026-11-01 * "Older exact"
  Expenses:Жизнь:Едим:Дома  1337 RSD
  Assets:Raif:RSD
2026-11-02 * "Upper"
  Expenses:Жизнь:Едим:Дома  1338 RSD
  Assets:Raif:RSD
2026-11-03 * "Lower"
  Expenses:Жизнь:Едим:Дома  1336 RSD
  Assets:Raif:RSD
2026-11-04 * "Split expenses"
  Expenses:Дом:Аренда  1000 RSD
  Expenses:Жизнь:Едим:Дома  337 RSD
  Assets:Raif:RSD
2026-11-05 * "Multiple matches"
  Expenses:Жизнь:Едим:Дома  2673 RSD
  Assets:Raif:RSD  -1337 RSD
  Assets:Cash:RSD  -1336 RSD
2026-11-06 * "Exchange"
  Assets:Cash:EUR  10 EUR @@ 1337 RSD
  Assets:Raif:RSD
2026-11-07 * "Incoming asset"
  Expenses:Жизнь:Едим:Дома  -1337 RSD
  Assets:Raif:RSD
2026-11-07 * "Only expense matches"
  Expenses:Дом:Аренда  663 RSD
  Expenses:Жизнь:Едим:Дома  1337 RSD
  Assets:Raif:RSD
2026-11-07 * "Separate payments do not add up for search"
  Expenses:Жизнь:Едим:Дома  1337 RSD
  Assets:Raif:RSD  -1000 RSD
  Assets:Cash:RSD  -337 RSD
2026-11-07 * "Not a range"
  Expenses:Жизнь:Едим:Дома  1337.01 RSD
  Assets:Raif:RSD
2026-11-07 * "Other currency"
  Expenses:Дом:Аренда  1337 EUR
  Assets:Cash:EUR
2026-11-07 * "Liability"
  Expenses:Жизнь:Едим:Дома  1337 RSD
  Liabilities:Card:RSD
2026-11-07 * "Decimal lower"
  Expenses:Жизнь:Едим:Дома  1336.50 RSD
  Assets:Raif:RSD
2026-11-07 * "Decimal exact"
  Expenses:Жизнь:Едим:Дома  1337.50 RSD
  Assets:Raif:RSD
2026-11-07 * "Decimal upper"
  Expenses:Жизнь:Едим:Дома  1338.50 RSD
  Assets:Raif:RSD
2026-11-08 * "Future"
  Expenses:Жизнь:Едим:Дома  4444 RSD
  Assets:Raif:RSD
`
	f, current := disposableFavaWithSource(t, source)
	app, tg, _, now := newRecoveryApp(t)
	app.Fava = f
	*now = time.Date(2026, 11, 6, 23, 30, 0, 0, time.UTC)
	matches, err := f.FindOutflows(context.Background(), 133700, "RSD", now.In(app.Config.Location))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Exchange", "Multiple matches", "Split expenses", "Lower", "Upper"}
	if len(matches) != len(want) {
		t.Fatalf("wanted five distinct matches, got %+v", matches)
	}
	for n, match := range matches {
		if match.Narration != want[n] {
			t.Fatalf("wrong global date order or deduplication: %+v", matches)
		}
	}
	for _, tc := range []struct {
		amount   int64
		currency string
		count    int
	}{{444400, "RSD", 1}, {133750, "RSD", 3}, {133700, "EUR", 1}, {999900, "RSD", 0}} {
		matches, err := f.FindOutflows(context.Background(), tc.amount, tc.currency, now.In(app.Config.Location))
		if err != nil || len(matches) != tc.count {
			t.Fatalf("%d %s: got %+v, error %v", tc.amount, tc.currency, matches, err)
		}
	}
	if err = recoverySend(app, 1, "1337"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tg.latest.Text, "Exchange") || !strings.Contains(tg.latest.Text, "Assets:Raif:RSD") || strings.Contains(tg.latest.Text, "Older exact") {
		t.Fatalf("imported or mixed-currency transaction did not display: %s", tg.latest.Text)
	}
	contents, err := os.ReadFile(current)
	if err != nil || !bytes.Equal(contents, []byte(source)) {
		t.Fatalf("search modified ledger source: %v", err)
	}
}
