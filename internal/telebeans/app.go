package telebeans

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"
)

type App struct {
	Config   Config
	Fava     *Fava
	Telegram *Telegram
	State    *State
	Now      func() time.Time
}

const editTimeout = 30 * time.Minute

var errTransactionDeleted = errors.New("транзакция уже удалена")

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

const helpText = `Формат: [дата] категория сумма [валюта] [@оплата] [описание]

дома 350
дома 350 хлеб и молоко
кафе 500. блины
дома 350 @нал
вчера аренда 400 EUR за октябрь
дома 350 хлеб 2026-09-30
евро 500 @@ 59000

Дата YYYY-MM-DD может стоять в любом месте сообщения.

Число без категории (1337) — поиск 5 последних списаний на эту сумму
или на 1 больше/меньше за последние 3 месяца в основной валюте.

По умолчанию: RSD, Raif. Для EUR выбираем оплату кнопками.
/accounts — категории
/bills — счета и их статус за текущий месяц
/bill ID — открыть шаблон
/recent — последние сохранённые записи
/cancel — закончить текущий ввод`

func (a *App) Run(ctx context.Context) error {
	if a.Config.Token == "" || a.Config.UserID <= 0 {
		return fmt.Errorf("set TELEGRAM_BOT_TOKEN and TELEGRAM_USER_ID in .env (use 'telebeans whoami' to find the ID)")
	}
	if err := a.Telegram.Identity(ctx); err != nil {
		return err
	}
	if _, err := a.Fava.Ledger(ctx); err != nil {
		return err
	}
	offset, err := a.State.Offset()
	if err != nil {
		return err
	}
	log.Print("Bot is running; send /start in your private Telegram chat")
	var nextDelivery time.Time
	for ctx.Err() == nil {
		now := a.now()
		if !now.Before(nextDelivery) {
			nextDelivery = now.Add(time.Minute)
			if err = a.Deliveries(ctx); err != nil {
				log.Printf("Message delivery: %v", err)
			}
		}
		if err = a.Reminders(ctx, now); err != nil {
			log.Printf("Reminders: %v", err)
		}
		updates, err := a.Telegram.Updates(ctx, offset, 20)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			log.Print(err)
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
			continue
		}
		for _, u := range updates {
			if err = a.Handle(ctx, u); err != nil {
				log.Printf("Update %d: %v", u.ID, err)
			}
			offset = u.ID + 1
			if err = a.State.SetOffset(offset); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) Handle(ctx context.Context, u Update) error {
	var chat int64
	var err error
	if u.Message != nil && u.Message.From.ID == a.Config.UserID && u.Message.Chat.Type == "private" {
		chat = u.Message.Chat.ID
		err = a.message(ctx, *u.Message)
	} else if u.Callback != nil && u.Callback.From.ID == a.Config.UserID && u.Callback.Message.Chat.Type == "private" {
		chat = u.Callback.Message.Chat.ID
		if err = a.Telegram.Answer(ctx, u.Callback.ID); err != nil {
			return err
		}
		err = a.callback(ctx, *u.Callback)
	} else {
		return nil
	}
	if err != nil {
		text := "Не получилось: " + err.Error()
		var committed *ledgerActionError
		if errors.As(err, &committed) {
			text = "Изменения сохранены в Fava. Не вводите расход повторно."
			if committed.deleted {
				text = "Транзакция удалена из Fava."
			}
			if committed.retry {
				text += " Не удалось обновить сообщение; бот повторит отправку автоматически."
			} else {
				text += " Не удалось сохранить состояние бота; проверьте запись в Fava."
			}
			if committed.retry && !committed.deleted {
				text += " Карточку можно открыть через /recent."
			}
		}
		_, sendErr := a.Telegram.Send(ctx, chat, text, nil)
		if sendErr != nil {
			return fmt.Errorf("%w; %v", err, sendErr)
		}
	}
	return err
}

func (a *App) message(ctx context.Context, m Message) error {
	text := strings.TrimSpace(m.Text)
	if text == "" {
		return nil
	}
	if text == "/start" || text == "/help" {
		_, err := a.Telegram.Send(ctx, m.Chat.ID, helpText, nil)
		return err
	}
	if text == "/cancel" {
		if err := a.State.ClearPending(m.Chat.ID); err != nil {
			return err
		}
		_, err := a.Telegram.Send(ctx, m.Chat.ID, "Ввод отменён.", nil)
		return err
	}
	if text == "/accounts" {
		cfg, err := a.withAliases()
		if err != nil {
			return err
		}
		keys := []string{}
		for k := range cfg.Aliases {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var lines []string
		for _, k := range keys {
			lines = append(lines, k+" → "+cfg.Aliases[k].Account)
		}
		_, err = a.Telegram.Send(ctx, m.Chat.ID, strings.Join(lines, "\n"), nil)
		return err
	}
	if text == "/bills" {
		return a.listBills(ctx, m.Chat.ID)
	}
	if text == "/recent" {
		return a.recent(ctx, m.Chat.ID)
	}
	if strings.HasPrefix(text, "/bill ") {
		id := strings.TrimSpace(strings.TrimPrefix(text, "/bill "))
		for _, r := range a.Config.Reminders {
			if r.ID == id {
				return a.promptBill(ctx, r, a.now().In(a.Config.Location), false)
			}
		}
		return fmt.Errorf("неизвестный шаблон; используйте /bills")
	}
	if strings.HasPrefix(text, "/") {
		return fmt.Errorf("неизвестная команда; используйте /help")
	}
	pending, err := a.State.Pending(m.Chat.ID)
	if err != nil {
		return err
	}
	expired := pending != nil && pending.PendingUntil <= a.now().Unix()
	if expired {
		if err = a.State.ClearPending(m.Chat.ID); err != nil {
			return err
		}
		pending = nil
	}
	if pending != nil {
		return a.finishInput(ctx, pending, text)
	}
	if len(strings.Fields(text)) == 1 && text[0] >= '0' && text[0] <= '9' {
		amount, err := ParseAmount(text)
		if err != nil {
			return err
		}
		return a.searchAmount(ctx, m.Chat.ID, amount)
	}
	cfg, err := a.withAliases()
	if err != nil {
		return err
	}
	d, err := ParseInput(text, time.Unix(m.Date, 0), cfg)
	if err != nil {
		if expired {
			return fmt.Errorf("время редактирования истекло; откройте запись через /recent или счёт через /bill ID: %w", err)
		}
		return err
	}
	key := fmt.Sprintf("m%d_%d", m.Chat.ID, m.ID)
	i, err := a.State.Get(key)
	if err != nil {
		return err
	}
	if i == nil {
		i = &Interaction{Key: key, ChatID: m.Chat.ID, Draft: &d, Alias: d.UnknownAlias}
	}
	return a.finish(ctx, i)
}

func (a *App) withAliases() (Config, error) {
	cfg := a.Config
	cfg.Aliases = map[string]Alias{}
	for k, v := range a.Config.Aliases {
		cfg.Aliases[k] = v
	}
	learned, err := a.State.Aliases()
	if err != nil {
		return cfg, err
	}
	for k, v := range learned {
		cfg.Aliases[k] = v
	}
	return cfg, nil
}
func (a *App) render(ctx context.Context, i *Interaction, text string, k Keyboard) error {
	return a.display(ctx, i, text, k, false)
}

func (a *App) display(ctx context.Context, i *Interaction, text string, k Keyboard, fresh bool) error {
	if err := a.State.Save(i); err != nil {
		return err
	}
	if err := a.syncLedgerReminder(i); err != nil {
		return err
	}
	if !fresh && i.MessageID != 0 {
		err := a.Telegram.Edit(ctx, i.ChatID, i.MessageID, text, k)
		if err == nil {
			i.DeliveryPending = false
			return a.State.Save(i)
		}
		if !telegramErrorIs(err, "editMessageText", "message to edit not found") {
			return err
		}
	}
	m, err := a.Telegram.Send(ctx, i.ChatID, text, k)
	if err != nil {
		return err
	}
	i.MessageID = m.ID
	i.DeliveryPending = false
	return a.State.Save(i)
}
func summary(d Draft) string {
	lines := []string{d.Date + " · " + d.Narration}
	if d.Exchange != nil {
		e := d.Exchange
		return strings.Join(append(lines, "Получено: "+FormatAmount(e.Minor)+" "+d.Currency+" → "+e.Account, "Оплата: "+FormatAmount(e.TotalMinor)+" "+e.TotalCurrency+" ← "+d.Payment), "\n")
	}
	for _, e := range d.Expenses {
		lines = append(lines, FormatAmount(e.Minor)+" "+d.Currency+" → "+e.Account)
	}
	lines = append(lines, "Оплата: "+d.Payment)
	return strings.Join(lines, "\n")
}
func shortAccount(s string) string {
	s = strings.TrimPrefix(s, "Assets:")
	s = strings.TrimPrefix(s, "Expenses:")
	return strings.ReplaceAll(s, ":", " › ")
}
func (a *App) current(ctx context.Context, i *Interaction) (Draft, error) {
	if i.Deleted {
		return Draft{}, errTransactionDeleted
	}
	if i.LedgerID == "" {
		if i.Draft == nil {
			return Draft{}, fmt.Errorf("ввод уже отменён")
		}
		return *i.Draft, nil
	}
	e, err := a.Fava.Find(ctx, i.LedgerID)
	if err != nil {
		return Draft{}, err
	}
	if e == nil {
		return Draft{}, errTransactionDeleted
	}
	return DraftFromContext(*e)
}
func (a *App) showSaved(ctx context.Context, i *Interaction) error {
	if i.DeliveryPending {
		return a.deliverLedgerResult(ctx, i, false)
	}
	return a.savedMessage(ctx, i, false)
}

func (a *App) savedMessage(ctx context.Context, i *Interaction, fresh bool) error {
	if i.Deleted {
		return a.display(ctx, i, "Транзакция удалена из Fava.", nil, fresh)
	}
	d, err := a.current(ctx, i)
	if errors.Is(err, errTransactionDeleted) {
		i.Deleted = true
		i.Draft = nil
		i.Mode = ""
		return a.display(ctx, i, "Транзакция уже удалена из Fava.", nil, fresh)
	}
	if err != nil {
		return err
	}
	i.Draft = nil
	i.Mode = ""
	i.Choices = nil
	k := Keyboard{{{Text: "Оплата: " + shortAccount(d.Payment) + " ▾", Data: "pay:" + i.Key}}, {{Text: "Изменить", Data: "edit:" + i.Key}, {Text: "Отменить", Data: "undo:" + i.Key}}}
	if i.Alias != "" {
		k = append(k, []Button{{Text: "Запомнить «" + i.Alias + "»", Data: "remember:" + i.Key}})
	}
	return a.display(ctx, i, "Добавлено в Fava\n"+summary(d), k, fresh)
}
func (a *App) finish(ctx context.Context, i *Interaction) error {
	if i.LedgerID != "" {
		return a.showSaved(ctx, i)
	}
	if i.Draft == nil {
		return fmt.Errorf("ввод отменён")
	}
	d := *i.Draft
	l, err := a.Fava.Ledger(ctx)
	if err != nil {
		return err
	}
	if d.Exchange == nil && d.Expenses[0].Account == "" {
		return a.choose(ctx, i, "category", l.Choices("Expenses:", "", d.Date), 0)
	}
	if d.Payment == "" {
		return a.choose(ctx, i, "payment", l.Choices("Assets:", d.PaymentCurrency(), d.Date), 0)
	}
	if err = a.State.Save(i); err != nil {
		return err
	}
	e, err := a.Fava.Add(ctx, d, i.Key)
	if err != nil {
		return a.render(ctx, i, "Не удалось сохранить: "+err.Error(), Keyboard{{{Text: "Повторить", Data: "add:" + i.Key}, {Text: "Отменить", Data: "cancel:" + i.Key}}})
	}
	i.LedgerID = e.Entry.ID()
	return a.ledgerChanged(ctx, i, false)
}

func (a *App) choose(ctx context.Context, i *Interaction, mode string, choices []string, page int) error {
	if len(choices) == 0 {
		return fmt.Errorf("нет подходящих счетов в Fava")
	}
	i.Mode = mode
	i.Choices = choices
	const size = 8
	if page < 0 || page*size >= len(choices) {
		page = 0
	}
	k := Keyboard{}
	for n := page * size; n < len(choices) && n < (page+1)*size; n++ {
		k = append(k, []Button{{Text: shortAccount(choices[n]), Data: fmt.Sprintf("pick:%s:%d", i.Key, n)}})
	}
	nav := []Button{}
	if page > 0 {
		nav = append(nav, Button{"←", fmt.Sprintf("page:%s:%d", i.Key, page-1)})
	}
	if (page+1)*size < len(choices) {
		nav = append(nav, Button{"→", fmt.Sprintf("page:%s:%d", i.Key, page+1)})
	}
	if len(nav) > 0 {
		k = append(k, nav)
	}
	back := "cancel:" + i.Key
	if i.LedgerID != "" {
		back = "back:" + i.Key
	}
	k = append(k, []Button{{Text: "Назад / отмена", Data: back}})
	d, err := a.current(ctx, i)
	if err != nil {
		return err
	}
	label := "Выберите оплату"
	if mode == "category" {
		label = "Выберите категорию для «" + i.Alias + "»"
	}
	return a.render(ctx, i, label+"\n"+summary(d), k)
}

func (a *App) callback(ctx context.Context, c Callback) error {
	p := strings.Split(c.Data, ":")
	if len(p) < 2 {
		return fmt.Errorf("неизвестная кнопка")
	}
	i, err := a.State.Get(p[1])
	if err != nil {
		return err
	}
	if i == nil || i.ChatID != c.Message.Chat.ID {
		return fmt.Errorf("это действие больше недоступно")
	}
	if p[0] == "open" && len(p) == 2 && i.LedgerID != "" {
		if i.DeliveryPending {
			return a.deliverLedgerResult(ctx, i, true)
		}
		return a.savedMessage(ctx, i, true)
	}
	if i.MessageID != c.Message.ID {
		return fmt.Errorf("это действие больше недоступно")
	}
	switch p[0] {
	case "add":
		return a.finish(ctx, i)
	case "cancel":
		i.Draft = nil
		i.Mode = ""
		return a.render(ctx, i, "Ввод отменён.", nil)
	case "back":
		return a.showSaved(ctx, i)
	case "undo":
		if i.LedgerID == "" {
			return fmt.Errorf("транзакция ещё не сохранена")
		}
		if i.Deleted {
			return a.deliverLedgerResult(ctx, i, false)
		}
		if err = a.Fava.Delete(ctx, i.LedgerID); err != nil {
			return err
		}
		return a.ledgerChanged(ctx, i, true)
	case "pay":
		d, err := a.current(ctx, i)
		if err != nil {
			return err
		}
		l, err := a.Fava.Ledger(ctx)
		if err != nil {
			return err
		}
		return a.choose(ctx, i, "payment", l.Choices("Assets:", d.PaymentCurrency(), d.Date), 0)
	case "page":
		if len(p) != 3 {
			return fmt.Errorf("неверная кнопка")
		}
		page, err := strconv.Atoi(p[2])
		if err != nil {
			return err
		}
		return a.choose(ctx, i, i.Mode, i.Choices, page)
	case "pick":
		if len(p) != 3 {
			return fmt.Errorf("неверная кнопка")
		}
		n, err := strconv.Atoi(p[2])
		if err != nil || n < 0 || n >= len(i.Choices) {
			return fmt.Errorf("выбор больше недоступен")
		}
		d, err := a.current(ctx, i)
		if err != nil {
			return err
		}
		if i.Mode == "category" {
			d.Expenses[0].Account = i.Choices[n]
			d.UnknownAlias = ""
		} else if i.Mode == "payment" {
			d.Payment = i.Choices[n]
		} else {
			return fmt.Errorf("выбор больше недоступен")
		}
		i.Mode = ""
		i.Choices = nil
		if i.LedgerID == "" {
			i.Draft = &d
			return a.finish(ctx, i)
		}
		if _, err = a.Fava.Edit(ctx, i.LedgerID, d); err != nil {
			return err
		}
		return a.ledgerChanged(ctx, i, false)
	case "remember":
		if i.Alias == "" {
			return a.showSaved(ctx, i)
		}
		d, err := a.current(ctx, i)
		if err != nil {
			return err
		}
		if err = a.State.Remember(strings.ToLower(i.Alias), Alias{d.Expenses[0].Account, d.Narration}); err != nil {
			return err
		}
		i.Alias = ""
		return a.showSaved(ctx, i)
	case "edit":
		return a.render(ctx, i, "Что изменить?", Keyboard{{{Text: "Сумма", Data: "amount:" + i.Key}, {Text: "Описание", Data: "narration:" + i.Key}, {Text: "Дата", Data: "date:" + i.Key}}, {{Text: "Назад", Data: "back:" + i.Key}}})
	case "amount", "narration", "date":
		if err = a.State.ClearPending(i.ChatID); err != nil {
			return err
		}
		d, err := a.current(ctx, i)
		if err != nil {
			return err
		}
		// Only unsaved drafts are persisted. Edits read the transaction again on reply.
		i.Mode = p[0]
		i.PendingUntil = a.now().Add(editTimeout).Unix()
		label := "Введите описание"
		if p[0] == "date" {
			label = "Введите дату YYYY-MM-DD"
		}
		if p[0] == "amount" {
			label = "Введите сумму"
			if d.Exchange != nil {
				label = "Введите сумму " + d.Currency + " и общую сумму " + d.PaymentCurrency() + " через пробел (например: 500 59000)"
			} else if len(d.Expenses) > 1 {
				label = "Введите суммы проводок через пробел, в указанном порядке"
			}
		}
		back := "cancel:" + i.Key
		if i.LedgerID != "" {
			back = "back:" + i.Key
		}
		// A fresh prompt gets a full message lifetime even if the original card is old.
		if err = a.display(ctx, i, label+"\n"+summary(d)+"\n\nОтветьте в течение 30 минут; /cancel для отмены.", Keyboard{{{Text: "Отмена", Data: back}}}, true); err != nil {
			i.Mode = ""
			return errors.Join(err, a.State.Save(i))
		}
		return nil
	case "skip":
		if i.Reminder == "" {
			return fmt.Errorf("это не напоминание")
		}
		if i.LedgerID != "" && !i.Deleted {
			return a.showSaved(ctx, i)
		}
		if err = a.State.SetReminder(i.Reminder, "skipped", 0); err != nil {
			return err
		}
		i.Mode = ""
		i.Draft = nil
		return a.render(ctx, i, "Пропущено в этом месяце.", nil)
	case "snooze":
		if i.Reminder == "" {
			return fmt.Errorf("это не напоминание")
		}
		if i.LedgerID != "" && !i.Deleted {
			return a.showSaved(ctx, i)
		}
		if err = a.State.SetReminder(i.Reminder, "snoozed", a.now().Add(24*time.Hour).Unix()); err != nil {
			return err
		}
		i.Mode = ""
		return a.render(ctx, i, "Напомню через 24 часа.", nil)
	}
	return fmt.Errorf("неизвестная кнопка")
}

func (a *App) finishInput(ctx context.Context, i *Interaction, text string) error {
	d, err := a.current(ctx, i)
	if err != nil {
		return err
	}
	switch i.Mode {
	case "amount":
		values := strings.Fields(text)
		if d.Exchange != nil {
			if len(values) != 2 {
				return fmt.Errorf("введите две суммы через пробел: сумма %s и общая сумма %s", d.Currency, d.PaymentCurrency())
			}
			received, err := ParseAmount(values[0])
			if err != nil {
				return err
			}
			total, err := ParseAmount(values[1])
			if err != nil {
				return err
			}
			d.Exchange.Minor = received
			d.Exchange.TotalMinor = total
			break
		}
		if len(values) != len(d.Expenses) {
			return fmt.Errorf("нужно ввести %d сумм через пробел; /cancel для отмены", len(d.Expenses))
		}
		for n, s := range values {
			amount, err := ParseAmount(s)
			if err != nil {
				return err
			}
			d.Expenses[n].Minor = amount
		}
	case "narration":
		d.Narration = text
	case "date":
		if _, err := time.Parse("2006-01-02", text); err != nil {
			return fmt.Errorf("дата должна быть YYYY-MM-DD")
		}
		d.Date = text
	default:
		return fmt.Errorf("используйте кнопки или /cancel")
	}
	i.Mode = ""
	if i.LedgerID != "" {
		if _, err = a.Fava.Edit(ctx, i.LedgerID, d); err != nil {
			return err
		}
		return a.ledgerChanged(ctx, i, false)
	}
	i.Draft = &d
	return a.showBill(ctx, i)
}

func (a *App) billDraft(r Reminder, now time.Time) (Draft, error) {
	d := Draft{Date: now.Format("2006-01-02"), Narration: r.Narration, Currency: r.Currency, Payment: r.Payment}
	if d.Currency == "" {
		d.Currency = a.Config.DefaultCurrency
	}
	if d.Payment == "" && d.Currency == a.Config.DefaultCurrency {
		d.Payment = a.Config.DefaultPayment
	}
	for _, p := range r.Postings {
		n, err := ParseAmount(p.Amount)
		if err != nil {
			return d, err
		}
		d.Expenses = append(d.Expenses, Expense{p.Account, n})
	}
	return d, nil
}
func (a *App) promptBill(ctx context.Context, r Reminder, now time.Time, fresh bool) error {
	period := r.ID + "/" + now.Format("2006-01")
	d, err := a.billDraft(r, now)
	if err != nil {
		return err
	}
	key := "r" + r.ID + "_" + now.Format("200601")
	i, err := a.State.Get(key)
	if err != nil {
		return err
	}
	if i == nil {
		i = &Interaction{Key: key, ChatID: a.Config.UserID, Reminder: period, Draft: &d}
	}
	if i.Deleted {
		i.LedgerID = ""
		i.Deleted = false
		i.SavedAt = 0
		i.DeliveryPending = false
	}
	if i.LedgerID != "" {
		if i.DeliveryPending {
			return a.deliverLedgerResult(ctx, i, fresh)
		}
		return a.savedMessage(ctx, i, fresh)
	}
	if i.Draft == nil {
		i.Draft = &d
	}
	i.Mode = ""
	if err = a.billMessage(ctx, i, fresh); err != nil {
		return err
	}
	return a.State.SetReminder(period, "prompted", 0)
}
func (a *App) showBill(ctx context.Context, i *Interaction) error {
	return a.billMessage(ctx, i, false)
}

func (a *App) billMessage(ctx context.Context, i *Interaction, fresh bool) error {
	if i.Draft == nil {
		return fmt.Errorf("нет шаблона")
	}
	return a.display(ctx, i, "Записать оплату?\n"+summary(*i.Draft), Keyboard{{{Text: "Добавить", Data: "add:" + i.Key}, {Text: "Изменить сумму", Data: "amount:" + i.Key}}, {{Text: "Напомнить позже", Data: "snooze:" + i.Key}, {Text: "Пропустить", Data: "skip:" + i.Key}}}, fresh)
}

func (a *App) Reminders(ctx context.Context, now time.Time) error {
	now = now.In(a.Config.Location)
	periods, err := a.State.DueSnoozes(now.Unix())
	if err != nil {
		return err
	}
	// A 24-hour snooze may belong to the previous month or year.
	for _, period := range periods {
		id, month, _ := strings.Cut(period, "/")
		periodDate, err := time.ParseInLocation("2006-01", month, a.Config.Location)
		if err != nil {
			return err
		}
		for _, r := range a.Config.Reminders {
			if r.ID == id {
				if err = a.promptBill(ctx, r, periodDate, true); err != nil {
					return err
				}
				break
			}
		}
	}
	for _, r := range a.Config.Reminders {
		lastDay := time.Date(now.Year(), now.Month()+1, 0, 0, 0, 0, 0, a.Config.Location).Day()
		day := r.Day
		if day > lastDay {
			day = lastDay
		}
		clock, _ := time.Parse("15:04", r.Time)
		due := time.Date(now.Year(), now.Month(), day, clock.Hour(), clock.Minute(), 0, 0, a.Config.Location)
		status, _, err := a.State.Reminder(r.ID + "/" + now.Format("2006-01"))
		if err != nil {
			return err
		}
		if status != "" || now.Before(due) {
			continue
		}
		if err = a.promptBill(ctx, r, now, true); err != nil {
			return err
		}
	}
	return nil
}
