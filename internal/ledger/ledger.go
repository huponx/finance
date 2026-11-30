// Package ledger holds the rules of the ledger that need no database: on which side of an account an event is posted
// (the posting matrix) and which currencies exist. The store writes the entries; this package only decides them, so
// the matrix is in one place and one test covers each of its rows.
//
// A ledger entry stores the literal side, credit or debit, never a signed number. The class of the account decides how
// a side reads:
//
//	asset account (cash, bank, e-wallet, savings, other): balance = credits - debits
//	credit card (liability):                             amount owed = debits - credits
package ledger

import "fmt"

// Class of an account.
type Class string

// Classes.
const (
	Asset     Class = "asset"
	Liability Class = "liability"
)

// Direction is the literal side of an entry.
type Direction string

// Directions.
const (
	Credit Direction = "credit"
	Debit  Direction = "debit"
)

// Opposite is the side of a reversal.
func (d Direction) Opposite() Direction {
	if d == Credit {
		return Debit
	}
	return Credit
}

// EntryType is what an entry is, as stored.
type EntryType string

// Entry types.
const (
	OpeningBalance EntryType = "opening_balance"
	Income         EntryType = "income"
	Expense        EntryType = "expense"
	Refund         EntryType = "refund"
	TransferOut    EntryType = "transfer_out"
	TransferIn     EntryType = "transfer_in"
	Adjustment     EntryType = "adjustment"
	Lend           EntryType = "lend"
	Borrow         EntryType = "borrow"
	DebtRepayment  EntryType = "debt_repayment"
)

// Event is something that happens to an account. It is richer than EntryType where the side depends on more than the
// type: an adjustment raises or lowers what the account reads, a debt repayment is a payment or a collection.
type Event int

// Events.
const (
	EvOpening Event = iota
	EvIncome
	EvExpense
	EvRefund
	EvTransferOut
	EvTransferIn
	// EvAdjustRaise raises what the account reads: the balance of an asset, the amount owed of a card.
	EvAdjustRaise
	// EvAdjustLower lowers it.
	EvAdjustLower
	EvLend
	EvBorrow
	// EvRepayBorrow: I repay a debt I borrowed (the principal leaves the account).
	EvRepayBorrow
	// EvCollectLend: someone repays me (the principal comes back to the account).
	EvCollectLend
)

// rule is one cell of the matrix: the entry type and the side, or not allowed.
type rule struct {
	typ     EntryType
	dir     Direction
	allowed bool
}

func ok(t EntryType, d Direction) rule { return rule{typ: t, dir: d, allowed: true} }

// matrix is the posting matrix. The columns are the classes of the account.
//
//	Event                                   Asset account            Credit card (liability)
//	Opening balance                         Credit                   Debit  (the amount owed at the start)
//	Purchase (expense on the card)          Debit (an expense)       Debit  (+ the expense transaction)
//	Refund of a purchase                    Credit                   Credit (+ a refund transaction, not income)
//	Card repayment (transfer Bank -> card)  Debit (transfer_out)     Credit (transfer_in)
//	Cash advance (transfer card -> cash)    Credit (transfer_in)     Debit  (transfer_out)
//	Adjustment that raises what it reads    Credit                   Debit  (more owed)
//	Adjustment that lowers what it reads    Debit                    Credit (less owed)
//
// and the events that only happen on an asset account: income Credit, lend Debit, borrow Credit, repaying a borrow Debit,
// collecting a lend Credit. A card takes no income and no debt of a person.
var matrix = map[Event]map[Class]rule{
	EvOpening:     {Asset: ok(OpeningBalance, Credit), Liability: ok(OpeningBalance, Debit)},
	EvIncome:      {Asset: ok(Income, Credit)},
	EvExpense:     {Asset: ok(Expense, Debit), Liability: ok(Expense, Debit)},
	EvRefund:      {Asset: ok(Refund, Credit), Liability: ok(Refund, Credit)},
	EvTransferOut: {Asset: ok(TransferOut, Debit), Liability: ok(TransferOut, Debit)},
	EvTransferIn:  {Asset: ok(TransferIn, Credit), Liability: ok(TransferIn, Credit)},
	EvAdjustRaise: {Asset: ok(Adjustment, Credit), Liability: ok(Adjustment, Debit)},
	EvAdjustLower: {Asset: ok(Adjustment, Debit), Liability: ok(Adjustment, Credit)},
	EvLend:        {Asset: ok(Lend, Debit)},
	EvBorrow:      {Asset: ok(Borrow, Credit)},
	EvRepayBorrow: {Asset: ok(DebtRepayment, Debit)},
	EvCollectLend: {Asset: ok(DebtRepayment, Credit)},
}

// Side returns the entry type and the side of an event on an account of the class, or an error when the class does not
// take the event (income on a card, a loan on a card).
func Side(c Class, e Event) (EntryType, Direction, error) {
	r, found := matrix[e][c]
	if !found || !r.allowed {
		return "", "", fmt.Errorf("ledger: event %d is not allowed on a %s account", e, c)
	}
	return r.typ, r.dir, nil
}

// Signed is the effect of an entry on what the account reads, +amount or -amount: a credit raises an asset balance and
// lowers what a card owes; a debit does the opposite.
func Signed(c Class, d Direction, amount int64) int64 {
	plus := d == Credit
	if c == Liability {
		plus = !plus
	}
	if plus {
		return amount
	}
	return -amount
}

// NetWorthEffect is the effect of an entry on net worth: a credit always raises it (assets up, or debt down).
func NetWorthEffect(d Direction, amount int64) int64 {
	if d == Credit {
		return amount
	}
	return -amount
}
