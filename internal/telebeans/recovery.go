package telebeans

import (
	"context"
	"errors"
	"fmt"
)

// The ledger write has completed. Any remaining work must not repeat that write.
type ledgerActionError struct {
	deleted bool
	retry   bool
	err     error
}

func (e *ledgerActionError) Error() string {
	return fmt.Sprintf("Fava write completed; bot recovery: %v", e.err)
}

func (e *ledgerActionError) Unwrap() error { return e.err }

func (a *App) ledgerChanged(ctx context.Context, i *Interaction, deleted bool) error {
	i.Deleted = deleted
	i.Draft = nil
	i.Mode = ""
	i.Choices = nil
	i.DeliveryPending = true
	if i.SavedAt == 0 {
		i.SavedAt = a.now().Unix()
	}
	// Persist the ledger outcome before re-reading Fava or contacting Telegram.
	if err := a.State.Save(i); err != nil {
		return &ledgerActionError{deleted: deleted, err: err}
	}
	return a.deliverLedgerResult(ctx, i, false)
}

func (a *App) deliverLedgerResult(ctx context.Context, i *Interaction, fresh bool) error {
	if err := a.syncLedgerReminder(i); err != nil {
		return &ledgerActionError{deleted: i.Deleted, retry: true, err: err}
	}
	if err := a.savedMessage(ctx, i, fresh); err != nil {
		return &ledgerActionError{deleted: i.Deleted, retry: true, err: err}
	}
	return nil
}

func (a *App) syncLedgerReminder(i *Interaction) error {
	if !i.DeliveryPending || i.Reminder == "" {
		return nil
	}
	status := "added"
	if i.Deleted {
		status = "prompted"
	}
	return a.State.SetReminder(i.Reminder, status, 0)
}

// Deliveries retries completed ledger actions, including after a restart.
// It only reads the ledger and updates Telegram messages and local state.
func (a *App) Deliveries(ctx context.Context) error {
	interactions, err := a.State.Deliveries(a.Config.UserID)
	if err != nil {
		return err
	}
	var failures []error
	for _, i := range interactions {
		if err = a.deliverLedgerResult(ctx, i, false); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", i.Key, err))
		}
	}
	return errors.Join(failures...)
}
