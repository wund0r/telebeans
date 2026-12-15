package telebeans

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

const amountSearchLimit = 5

type AssetWithdrawal struct {
	Account string
	Minor   int64
}

type AmountMatch struct {
	Date        string
	Payee       string
	Narration   string
	Withdrawals []AssetWithdrawal
}

func nearbyAmounts(amount int64) []int64 {
	amounts := []int64{}
	if amount > 100 {
		amounts = append(amounts, amount-100)
	}
	amounts = append(amounts, amount)
	if amount <= math.MaxInt64-100 {
		amounts = append(amounts, amount+100)
	}
	return amounts
}

// Clamp to the target month's last day instead of letting AddDate roll into
// the next month (for example, May 31 minus three months becomes February 28).
func amountSearchSince(now time.Time) time.Time {
	month := time.Date(now.Year(), now.Month()-3, 1, 0, 0, 0, 0, now.Location())
	day := min(now.Day(), month.AddDate(0, 1, -1).Day())
	return month.AddDate(0, 0, day-1)
}

// FindOutflows searches the ledger itself, including entries without bot metadata.
// Select distinct transaction hashes before limiting: multiple matching postings
// in the same transaction must not consume additional result slots.
func (f *Fava) FindOutflows(ctx context.Context, amount int64, currency string, now time.Time) ([]AmountMatch, error) {
	if amount <= 0 || !currencyPattern.MatchString(currency) {
		return nil, fmt.Errorf("неверная сумма или валюта поиска")
	}
	values := []string{}
	for _, candidate := range nearbyAmounts(amount) {
		values = append(values, "number = -"+FormatAmount(candidate))
	}
	query := fmt.Sprintf(`SELECT DISTINCT id, date
WHERE account ~ '^Assets:' AND currency = '%s'
AND (%s) AND date >= %s AND date <= %s
ORDER BY date DESC, id DESC LIMIT %d`, currency, strings.Join(values, " OR "), amountSearchSince(now).Format("2006-01-02"), now.Format("2006-01-02"), amountSearchLimit)
	if err := f.Refresh(ctx); err != nil {
		return nil, err
	}
	var result struct {
		Rows [][]string `json:"rows"`
	}
	if err := f.call(ctx, "GET", "query", url.Values{"query_string": {query}}, nil, &result); err != nil {
		return nil, err
	}
	if len(result.Rows) > amountSearchLimit {
		return nil, fmt.Errorf("Fava: слишком много результатов поиска")
	}
	matches := []AmountMatch{}
	for _, row := range result.Rows {
		if len(row) != 2 || row[0] == "" {
			return nil, fmt.Errorf("Fava: неверный результат поиска")
		}
		var entry EntryContext
		if err := f.call(ctx, "GET", "context", url.Values{"entry_hash": {row[0]}}, nil, &entry); err != nil {
			return nil, err
		}
		match := AmountMatch{Date: entry.Entry.Date, Payee: entry.Entry.Payee, Narration: entry.Entry.Narration}
		for _, posting := range entry.Entry.Postings {
			if minor, ok := matchingWithdrawal(posting, amount, currency); ok {
				match.Withdrawals = append(match.Withdrawals, AssetWithdrawal{Account: posting.Account, Minor: minor})
			}
		}
		// The ledger may have changed between the query and the context request.
		if len(match.Withdrawals) > 0 {
			matches = append(matches, match)
		}
	}
	return matches, nil
}

func matchingWithdrawal(posting Posting, amount int64, currency string) (int64, bool) {
	parts := strings.Fields(posting.Amount)
	if !strings.HasPrefix(posting.Account, "Assets:") || len(parts) < 2 || parts[1] != currency || !strings.HasPrefix(parts[0], "-") {
		return 0, false
	}
	number := strings.TrimPrefix(parts[0], "-")
	// Fava can retain more decimal places than the input parser accepts.
	// Strip insignificant zeros, without rounding actual fractional differences.
	if strings.Contains(number, ".") {
		number = strings.TrimSuffix(strings.TrimRight(number, "0"), ".")
	}
	minor, err := ParseAmount(number)
	if err != nil {
		return 0, false
	}
	for _, candidate := range nearbyAmounts(amount) {
		if minor == candidate {
			return minor, true
		}
	}
	return 0, false
}
