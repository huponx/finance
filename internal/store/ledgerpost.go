package store

import (
	"context"
	"time"

	"github.com/huponx/finance/internal/ledger"
	"github.com/jackc/pgx/v5"
)

// link ties an entry to what caused it: exactly one of the three, or none for an opening balance and an adjustment.
type link struct {
	TransactionID, DebtID, PaymentID string
}

// post writes one ledger entry. It is the ONLY writer of finance_ledger_entries (besides reverse). The side comes from
// the posting matrix (ledger.Side) by the class of the account; a caller cannot choose it.
func post(ctx context.Context, tx pgx.Tx, a Actor, acc acct, ev ledger.Event, amount int64, date time.Time, l link, reason string) (string, error) {
	typ, dir, err := ledger.Side(ledger.Class(acc.Class), ev)
	if err != nil {
		return "", precondition("event_not_allowed", "this operation is not allowed on the account "+acc.Name)
	}
	var id string
	err = tx.QueryRow(ctx, `INSERT INTO finance_ledger_entries (workspace_id, account_id, entry_type, direction, amount_minor, currency,
		occurred_on, transaction_id, debt_id, debt_payment_id, reason, posted_by)
		VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, NULLIF($8, '')::uuid, NULLIF($9, '')::uuid, NULLIF($10, '')::uuid, $11, $12::uuid) RETURNING id::text`,
		a.WorkspaceID, acc.ID, string(typ), string(dir), amount, acc.Currency, date, l.TransactionID, l.DebtID, l.PaymentID, reason, a.UserID).Scan(&id)
	return id, err
}

// reverseLinked posts a reversal (the opposite side, same account, amount, currency and date, reverses_entry_id set) for
// every entry linked to the transaction / debt / payment that is not reversed yet. col is the link column. It locks the
// accounts first, in id order. It returns how many entries it reversed.
func reverseLinked(ctx context.Context, tx pgx.Tx, a Actor, col, id string) (int, error) {
	if col != "transaction_id" && col != "debt_id" && col != "debt_payment_id" {
		panic("store: bad link column")
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM finance_accounts WHERE id IN (SELECT account_id FROM finance_ledger_entries WHERE `+col+` = $1::uuid)
		ORDER BY id FOR UPDATE`, id); err != nil {
		return 0, err
	}
	n, err := tx.Exec(ctx, `INSERT INTO finance_ledger_entries (workspace_id, account_id, entry_type, direction, amount_minor, currency,
			occurred_on, transaction_id, debt_id, debt_payment_id, reverses_entry_id, reason, posted_by)
		SELECT e.workspace_id, e.account_id, e.entry_type, CASE e.direction WHEN 'credit' THEN 'debit' ELSE 'credit' END, e.amount_minor, e.currency,
			e.occurred_on, e.transaction_id, e.debt_id, e.debt_payment_id, e.id, e.reason, $2::uuid
		FROM finance_ledger_entries e
		WHERE e.`+col+` = $1::uuid AND e.reverses_entry_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM finance_ledger_entries r WHERE r.reverses_entry_id = e.id)`, id, a.UserID)
	if err != nil {
		return 0, err
	}
	return int(n.RowsAffected()), nil
}
