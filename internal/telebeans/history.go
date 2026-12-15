package telebeans

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func (a *App) listBills(ctx context.Context, chat int64) error {
	now := a.now().In(a.Config.Location)
	lines := []string{"Счета за " + now.Format("2006-01") + ":"}
	for _, r := range a.Config.Reminders {
		status, due, err := a.State.Reminder(r.ID + "/" + now.Format("2006-01"))
		if err != nil {
			return err
		}
		label := "не добавлен"
		switch status {
		case "prompted":
			label = "ожидает оплаты"
		case "added":
			label = "оплачен"
		case "skipped":
			label = "пропущен"
		case "snoozed":
			label = "отложен до " + time.Unix(due, 0).In(a.Config.Location).Format("02.01 15:04")
		}
		lines = append(lines, fmt.Sprintf("/bill %s — %s (%d, %s) · %s", r.ID, r.Narration, r.Day, r.Time, label))
	}
	if len(a.Config.Reminders) == 0 {
		lines = append(lines, "Добавьте reminders в config.json и перезапустите бота.")
	}
	_, err := a.Telegram.Send(ctx, chat, strings.Join(lines, "\n"), nil)
	return err
}

func (a *App) recent(ctx context.Context, chat int64) error {
	interactions, err := a.State.Recent(chat, 10)
	if err != nil {
		return err
	}
	lines := []string{"Последние сохранённые записи:"}
	keyboard := Keyboard{}
	for _, i := range interactions {
		entry, err := a.Fava.Find(ctx, i.LedgerID)
		if err != nil {
			return err
		}
		if entry == nil {
			continue
		}
		d, err := DraftFromContext(*entry)
		if err != nil {
			return err
		}
		label := d.Date + " · " + shortText(d.Narration, 80)
		lines = append(lines, fmt.Sprintf("%d. %s", len(keyboard)+1, label))
		keyboard = append(keyboard, []Button{{Text: fmt.Sprintf("Открыть %d", len(keyboard)+1), Data: "open:" + i.Key}})
	}
	if len(keyboard) == 0 {
		lines = []string{"Сохранённых записей не найдено."}
	}
	_, err = a.Telegram.Send(ctx, chat, strings.Join(lines, "\n"), keyboard)
	return err
}

func (a *App) searchAmount(ctx context.Context, chat, amount int64) error {
	currency := a.Config.DefaultCurrency
	matches, err := a.Fava.FindOutflows(ctx, amount, currency, a.now().In(a.Config.Location))
	if err != nil {
		return err
	}
	amounts := []string{}
	for _, candidate := range nearbyAmounts(amount) {
		amounts = append(amounts, FormatAmount(candidate))
	}
	lines := []string{"Списания за последние 3 месяца: " + strings.Join(amounts, ", ") + " " + currency}
	if len(matches) == 0 {
		lines = append(lines, "Ничего не найдено.")
	}
	for n, match := range matches {
		description := []string{}
		for _, part := range []string{match.Payee, match.Narration} {
			if strings.TrimSpace(part) != "" {
				description = append(description, part)
			}
		}
		label := fmt.Sprintf("\n%d. %s", n+1, match.Date)
		if len(description) > 0 {
			label += " · " + shortText(strings.Join(description, " · "), 150)
		}
		lines = append(lines, label)
		// Keep even unusually large split transactions within Telegram's text limit.
		for _, withdrawal := range match.Withdrawals[:min(3, len(match.Withdrawals))] {
			lines = append(lines, FormatAmount(withdrawal.Minor)+" "+currency+" ← "+shortText(withdrawal.Account, 90))
		}
		if len(match.Withdrawals) > 3 {
			lines = append(lines, fmt.Sprintf("…ещё списаний: %d", len(match.Withdrawals)-3))
		}
	}
	_, err = a.Telegram.Send(ctx, chat, strings.Join(lines, "\n"), nil)
	return err
}

func shortText(text string, limit int) string {
	chars := []rune(strings.Join(strings.Fields(text), " "))
	if len(chars) > limit {
		return string(chars[:limit]) + "…"
	}
	return string(chars)
}
