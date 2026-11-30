package ledger

import "testing"

// One test per row of the posting matrix, for each column (class).
func TestPostingMatrix(t *testing.T) {
	type cell struct {
		typ EntryType
		dir Direction
	}
	cases := []struct {
		name  string
		ev    Event
		asset *cell // nil: not allowed
		card  *cell
	}{
		{"opening balance", EvOpening, &cell{OpeningBalance, Credit}, &cell{OpeningBalance, Debit}},
		{"purchase / expense", EvExpense, &cell{Expense, Debit}, &cell{Expense, Debit}},
		{"refund of a purchase", EvRefund, &cell{Refund, Credit}, &cell{Refund, Credit}},
		{"transfer out (card repayment source / cash advance)", EvTransferOut, &cell{TransferOut, Debit}, &cell{TransferOut, Debit}},
		{"transfer in (cash advance target / card repayment)", EvTransferIn, &cell{TransferIn, Credit}, &cell{TransferIn, Credit}},
		{"adjustment that raises", EvAdjustRaise, &cell{Adjustment, Credit}, &cell{Adjustment, Debit}},
		{"adjustment that lowers", EvAdjustLower, &cell{Adjustment, Debit}, &cell{Adjustment, Credit}},
		{"income", EvIncome, &cell{Income, Credit}, nil},
		{"lend", EvLend, &cell{Lend, Debit}, nil},
		{"borrow", EvBorrow, &cell{Borrow, Credit}, nil},
		{"repay a borrow", EvRepayBorrow, &cell{DebtRepayment, Debit}, nil},
		{"collect a lend", EvCollectLend, &cell{DebtRepayment, Credit}, nil},
	}
	for _, c := range cases {
		for _, col := range []struct {
			class Class
			want  *cell
		}{{Asset, c.asset}, {Liability, c.card}} {
			typ, dir, err := Side(col.class, c.ev)
			if col.want == nil {
				if err == nil {
					t.Errorf("%s on %s: allowed, want refused", c.name, col.class)
				}
				continue
			}
			if err != nil || typ != col.want.typ || dir != col.want.dir {
				t.Errorf("%s on %s: %s %s (%v), want %s %s", c.name, col.class, typ, dir, err, col.want.typ, col.want.dir)
			}
		}
	}
}

// Balance = credits - debits for an asset, owed = debits - credits for a card.
func TestSignedReadsTheSideByClass(t *testing.T) {
	if Signed(Asset, Credit, 5) != 5 || Signed(Asset, Debit, 5) != -5 {
		t.Error("asset: a credit raises, a debit lowers")
	}
	if Signed(Liability, Debit, 5) != 5 || Signed(Liability, Credit, 5) != -5 {
		t.Error("card: a debit raises the amount owed, a credit lowers it")
	}
}

// The 2,000,000 example: a purchase on the card and its repayment from the bank.
func TestPurchaseAndRepaymentExample(t *testing.T) {
	type acct struct {
		class Class
		sum   int64
	}
	bank := &acct{class: Asset, sum: 10_000_000}
	card := &acct{class: Liability}
	post := func(a *acct, e Event, amount int64) {
		_, d, err := Side(a.class, e)
		if err != nil {
			t.Fatal(err)
		}
		a.sum += Signed(a.class, d, amount)
	}
	post(card, EvExpense, 2_000_000) // purchase: card Debit, owed +2m
	if card.sum != 2_000_000 {
		t.Fatalf("owed %d, want 2000000", card.sum)
	}
	post(bank, EvTransferOut, 2_000_000) // repayment: bank Debit
	post(card, EvTransferIn, 2_000_000)  // card Credit
	if bank.sum != 8_000_000 || card.sum != 0 {
		t.Fatalf("bank %d card owed %d, want 8000000 and 0", bank.sum, card.sum)
	}
	// net worth: bank - owed = 8m; before the purchase it was 10m, the purchase (an expense) cost 2m once
	if bank.sum-card.sum != 8_000_000 {
		t.Errorf("net worth %d", bank.sum-card.sum)
	}
	// a refund of 500k on the card lowers what is owed
	post(card, EvExpense, 2_000_000)
	post(card, EvRefund, 500_000)
	if card.sum != 1_500_000 {
		t.Errorf("owed after a refund %d, want 1500000", card.sum)
	}
}

func TestNetWorthEffect(t *testing.T) {
	// a card purchase is a Debit: net worth goes down by the amount
	if NetWorthEffect(Debit, 7) != -7 || NetWorthEffect(Credit, 7) != 7 {
		t.Error("net worth effect")
	}
}

func TestReverseSide(t *testing.T) {
	if Credit.Opposite() != Debit || Debit.Opposite() != Credit {
		t.Error("opposite")
	}
}

func TestCurrencies(t *testing.T) {
	if e, ok := Exponent("VND"); !ok || e != 0 {
		t.Error("VND has no minor unit")
	}
	if e, ok := Exponent("usd"); !ok || e != 2 {
		t.Error("USD has two")
	}
	if Known("XYZ") || Known("vnd") {
		t.Error("unknown or lower-case currency accepted")
	}
}
