package store

import (
	"sort"
	"strconv"
	"time"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func itoa(n int) string { return strconv.Itoa(n) }

func moneyList(m map[string]int64) []*financev1.Money {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*financev1.Money, 0, len(keys))
	for _, k := range keys {
		out = append(out, &financev1.Money{Currency: k, AmountMinor: m[k]})
	}
	return out
}

func scanEntries(rows pgx.Rows) ([]*financev1.LedgerEntry, error) {
	var out []*financev1.LedgerEntry
	for rows.Next() {
		var (
			e        financev1.LedgerEntry
			typ, dir string
			date     time.Time
			posted   time.Time
		)
		if err := rows.Scan(&e.Id, &e.AccountId, &typ, &dir, &e.AmountMinor, &e.Currency, &date, &e.TransactionId, &e.DebtId, &e.ReversesEntryId,
			&e.Reason, &e.Reversed, &e.PostedBy, &posted); err != nil {
			return nil, err
		}
		e.EntryType = entryTypeEnum(typ)
		e.Direction = financev1.Direction_DIRECTION_DEBIT
		if dir == "credit" {
			e.Direction = financev1.Direction_DIRECTION_CREDIT
		}
		e.OccurredOn = formatDate(date)
		e.PostedAt = timestamppb.New(posted)
		out = append(out, &e)
	}
	return out, rows.Err()
}

func entryTypeEnum(t string) financev1.EntryType {
	switch t {
	case "opening_balance":
		return financev1.EntryType_ENTRY_TYPE_OPENING_BALANCE
	case "income":
		return financev1.EntryType_ENTRY_TYPE_INCOME
	case "expense":
		return financev1.EntryType_ENTRY_TYPE_EXPENSE
	case "refund":
		return financev1.EntryType_ENTRY_TYPE_REFUND
	case "transfer_out":
		return financev1.EntryType_ENTRY_TYPE_TRANSFER_OUT
	case "transfer_in":
		return financev1.EntryType_ENTRY_TYPE_TRANSFER_IN
	case "adjustment":
		return financev1.EntryType_ENTRY_TYPE_ADJUSTMENT
	case "lend":
		return financev1.EntryType_ENTRY_TYPE_LEND
	case "borrow":
		return financev1.EntryType_ENTRY_TYPE_BORROW
	case "debt_repayment":
		return financev1.EntryType_ENTRY_TYPE_DEBT_REPAYMENT
	}
	return financev1.EntryType_ENTRY_TYPE_UNSPECIFIED
}
