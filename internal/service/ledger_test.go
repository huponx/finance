package service

import (
	"context"
	"strings"
	"testing"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

func (e *tenv) month() string { return e.now.Format("2006-01") }

func (e *tenv) dash(ctx context.Context, ws string) *financev1.GetDashboardResponse {
	e.t.Helper()
	r, err := e.svc.GetDashboard(ctx, &financev1.GetDashboardRequest{WorkspaceId: ws, Month: e.month()})
	e.ok(err)
	return r
}

// Cash 5m, Bank 20m, transfer 2m from Bank to Cash: Bank 18m, Cash 7m, total assets 25m, income and expense unchanged.
func TestTransferIsNotIncomeOrExpense(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Cash", cash, 5_000_000)
	b := e.account(ctx, ws, "Bank", bank, 20_000_000)
	tr := e.transfer(ctx, ws, b.Id, c.Id, 2_000_000, nil)
	if e.balance(ctx, ws, b.Id) != 18_000_000 || e.balance(ctx, ws, c.Id) != 7_000_000 {
		t.Fatalf("balances %d %d", e.balance(ctx, ws, b.Id), e.balance(ctx, ws, c.Id))
	}
	d := e.dash(ctx, ws)
	if money(d.Assets, "VND") != 25_000_000 {
		t.Errorf("assets %d, want 25000000", money(d.Assets, "VND"))
	}
	if money(d.Income, "VND") != 0 || money(d.Expense, "VND") != 0 {
		t.Errorf("income %d expense %d, want 0 and 0", money(d.Income, "VND"), money(d.Expense, "VND"))
	}
	if tr.AmountMinor != 2_000_000 || tr.Type != financev1.TransactionType_TRANSACTION_TYPE_TRANSFER {
		t.Errorf("transfer %+v", tr)
	}
	// the opening balances are not income either, and are not listed as transactions
	l, err := e.svc.ListTransactions(ctx, &financev1.ListTransactionsRequest{WorkspaceId: ws, Month: e.month()})
	e.ok(err)
	if len(l.Transactions) != 1 {
		t.Errorf("%d transactions listed, want only the transfer", len(l.Transactions))
	}
	e.reconcile(ws)
}

// A fee is an expense in its own category; the principal is not.
func TestTransferFeeIsAnExpenseInItsOwnCategory(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Cash", cash, 5_000_000)
	b := e.account(ctx, ws, "Bank", bank, 20_000_000)
	e.transfer(ctx, ws, b.Id, c.Id, 2_000_000, &financev1.TransferFee{AmountMinor: 10_000})
	if got := e.balance(ctx, ws, b.Id); got != 17_990_000 {
		t.Errorf("bank %d, want 17990000", got)
	}
	d := e.dash(ctx, ws)
	if money(d.Expense, "VND") != 10_000 {
		t.Errorf("expense %d, want only the fee 10000", money(d.Expense, "VND"))
	}
	fee := e.cat(ws, "Transfer fee")
	found := false
	for _, r := range d.ExpenseByCategory {
		if r.Id == fee && r.AmountMinor == 10_000 {
			found = true
		}
	}
	if !found {
		t.Errorf("the fee is not in the Transfer fee category: %+v", d.ExpenseByCategory)
	}
	// an income category for the fee is refused
	_, err := e.svc.CreateTransfer(ctx, &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: key(), FromAccountId: b.Id, ToAccountId: c.Id,
		AmountMinor: 1000, Fee: &financev1.TransferFee{AmountMinor: 10, Splits: []*financev1.Split{{CategoryId: e.cat(ws, "Salary")}}}})
	e.want(err, codes.InvalidArgument, "income category for a fee")
	// same account, and different currencies
	_, err = e.svc.CreateTransfer(ctx, &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: key(), FromAccountId: b.Id, ToAccountId: b.Id, AmountMinor: 1})
	e.want(err, codes.InvalidArgument, "from = to")
	usd := e.account(ctx, ws, "USD", bank, 100, func(r *financev1.CreateAccountRequest) { r.Currency = "USD" })
	_, err = e.svc.CreateTransfer(ctx, &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: key(), FromAccountId: b.Id, ToAccountId: usd.Id, AmountMinor: 1})
	e.want(err, codes.FailedPrecondition, "cross currency")
	// a VND and a USD account are never summed
	d = e.dash(ctx, ws)
	if money(d.Assets, "USD") != 100 || money(d.Assets, "VND") != 24_990_000 {
		t.Errorf("assets %+v, want 100 USD and 24990000 VND apart", d.Assets)
	}
	e.reconcile(ws)
}

// The posting matrix at the service level: the 2,000,000 purchase and its repayment.
func TestCreditCardPostingMatrix(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 10_000_000)
	cc := e.account(ctx, ws, "Visa", card, 3_000_000, func(r *financev1.CreateAccountRequest) { r.CreditLimitMinor = 50_000_000 })
	if !cc.Liability || cc.BalanceMinor != 3_000_000 || cc.OpeningBalanceMinor != 3_000_000 {
		t.Fatalf("card opening: %+v (owed 3m)", cc)
	}
	food := e.cat(ws, "Food")
	// a purchase of 2m: owed +2m, one expense, nothing else moves
	e.expense(ctx, ws, cc.Id, 2_000_000, food)
	if e.balance(ctx, ws, cc.Id) != 5_000_000 || e.balance(ctx, ws, b.Id) != 10_000_000 {
		t.Fatalf("after the purchase: card %d bank %d", e.balance(ctx, ws, cc.Id), e.balance(ctx, ws, b.Id))
	}
	d := e.dash(ctx, ws)
	if money(d.Expense, "VND") != 2_000_000 || money(d.Liabilities, "VND") != 5_000_000 {
		t.Errorf("expense %d liabilities %d", money(d.Expense, "VND"), money(d.Liabilities, "VND"))
	}
	// the credit limit is information only: assets are the bank, net worth = assets - owed
	if money(d.Assets, "VND") != 10_000_000 || money(d.NetWorth, "VND") != 5_000_000 {
		t.Errorf("assets %d net worth %d, want 10m and 5m", money(d.Assets, "VND"), money(d.NetWorth, "VND"))
	}
	// repay 2m from the bank: bank -2m, owed -2m, income 0 and expense still 2m, net worth unchanged
	e.transfer(ctx, ws, b.Id, cc.Id, 2_000_000, nil)
	if e.balance(ctx, ws, cc.Id) != 3_000_000 || e.balance(ctx, ws, b.Id) != 8_000_000 {
		t.Fatalf("after the repayment: card %d bank %d", e.balance(ctx, ws, cc.Id), e.balance(ctx, ws, b.Id))
	}
	d = e.dash(ctx, ws)
	if money(d.Expense, "VND") != 2_000_000 || money(d.Income, "VND") != 0 || money(d.NetWorth, "VND") != 5_000_000 {
		t.Errorf("expense %d income %d net worth %d: the repayment must not count again", money(d.Expense, "VND"), money(d.Income, "VND"), money(d.NetWorth, "VND"))
	}
	// a cash advance of 1m raises the owed and the cash, and is neither income nor expense
	w := e.account(ctx, ws, "Wallet", cash, 0)
	e.transfer(ctx, ws, cc.Id, w.Id, 1_000_000, nil)
	if e.balance(ctx, ws, cc.Id) != 4_000_000 || e.balance(ctx, ws, w.Id) != 1_000_000 {
		t.Errorf("cash advance: card %d wallet %d", e.balance(ctx, ws, cc.Id), e.balance(ctx, ws, w.Id))
	}
	if d = e.dash(ctx, ws); money(d.Expense, "VND") != 2_000_000 {
		t.Errorf("expense %d after the advance", money(d.Expense, "VND"))
	}
	// income on a card is refused
	_, err := e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: income, AccountId: cc.Id, AmountMinor: 1, Splits: []*financev1.Split{{CategoryId: e.cat(ws, "Salary")}}})
	e.want(err, codes.InvalidArgument, "income on a card")
	// adjustments: raising the owed, lowering it; neither is income or expense
	r, err := e.svc.AdjustAccountBalance(ctx, &financev1.AdjustAccountBalanceRequest{WorkspaceId: ws, AccountId: cc.Id, IdempotencyKey: key(), RealBalanceMinor: 4_500_000, Reason: "statement"})
	e.ok(err)
	if r.Account.BalanceMinor != 4_500_000 || r.Entry.Direction != financev1.Direction_DIRECTION_DEBIT {
		t.Errorf("raise the owed: %+v %+v", r.Account, r.Entry)
	}
	r, err = e.svc.AdjustAccountBalance(ctx, &financev1.AdjustAccountBalanceRequest{WorkspaceId: ws, AccountId: cc.Id, IdempotencyKey: key(), RealBalanceMinor: 4_000_000, Reason: "statement"})
	e.ok(err)
	if r.Account.BalanceMinor != 4_000_000 || r.Entry.Direction != financev1.Direction_DIRECTION_CREDIT {
		t.Errorf("lower the owed: %+v %+v", r.Account, r.Entry)
	}
	if d = e.dash(ctx, ws); money(d.Expense, "VND") != 2_000_000 || money(d.Income, "VND") != 0 {
		t.Errorf("adjustments counted as income or expense: %d %d", money(d.Income, "VND"), money(d.Expense, "VND"))
	}
	// the adjustment needs a reason and a difference
	_, err = e.svc.AdjustAccountBalance(ctx, &financev1.AdjustAccountBalanceRequest{WorkspaceId: ws, AccountId: cc.Id, IdempotencyKey: key(), RealBalanceMinor: 1})
	e.want(err, codes.InvalidArgument, "no reason")
	_, err = e.svc.AdjustAccountBalance(ctx, &financev1.AdjustAccountBalanceRequest{WorkspaceId: ws, AccountId: cc.Id, IdempotencyKey: key(), RealBalanceMinor: 4_000_000, Reason: "x"})
	e.want(err, codes.InvalidArgument, "zero difference")
	e.reconcile(ws)
}

// A refund is not income: it lowers the expense in the purchase's categories and what the card owes.
func TestRefundIsNotIncome(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	cc := e.account(ctx, ws, "Visa", card, 0)
	food, fun := e.cat(ws, "Food"), e.cat(ws, "Fun")
	p := e.txn(ctx, ws, spend, cc.Id, 2_000_000, "", func(r *financev1.CreateTransactionRequest) {
		r.Splits = []*financev1.Split{{CategoryId: food, AmountMinor: 1_200_000}, {CategoryId: fun, AmountMinor: 800_000}}
	})
	r, err := e.svc.CreateRefund(ctx, &financev1.CreateRefundRequest{WorkspaceId: ws, IdempotencyKey: key(), RefundOfTransactionId: p.Id, AmountMinor: 500_000,
		OccurredOn: e.now.Format("2006-01-02"), Splits: []*financev1.Split{{CategoryId: fun, AmountMinor: 500_000}}})
	e.ok(err)
	if e.balance(ctx, ws, cc.Id) != 1_500_000 {
		t.Errorf("owed %d, want 1500000", e.balance(ctx, ws, cc.Id))
	}
	d := e.dash(ctx, ws)
	if money(d.Expense, "VND") != 1_500_000 || money(d.Income, "VND") != 0 {
		t.Errorf("expense %d income %d, want 1500000 and 0", money(d.Expense, "VND"), money(d.Income, "VND"))
	}
	by := map[string]int64{}
	for _, x := range d.ExpenseByCategory {
		by[x.Id] = x.AmountMinor
	}
	if by[food] != 1_200_000 || by[fun] != 300_000 {
		t.Errorf("by category %v, want food 1.2m and fun 300k", by)
	}
	got, _ := e.svc.GetTransaction(ctx, &financev1.GetTransactionRequest{WorkspaceId: ws, TransactionId: p.Id})
	if got.Transaction.RefundedMinor != 500_000 {
		t.Errorf("refunded %d", got.Transaction.RefundedMinor)
	}
	// per category cap: fun had 800k, 500k refunded, so 400k more is too much; the whole cap per purchase
	_, err = e.svc.CreateRefund(ctx, &financev1.CreateRefundRequest{WorkspaceId: ws, IdempotencyKey: key(), RefundOfTransactionId: p.Id, AmountMinor: 400_000,
		Splits: []*financev1.Split{{CategoryId: fun, AmountMinor: 400_000}}})
	e.want(err, codes.FailedPrecondition, "category cap")
	_, err = e.svc.CreateRefund(ctx, &financev1.CreateRefundRequest{WorkspaceId: ws, IdempotencyKey: key(), RefundOfTransactionId: p.Id, AmountMinor: 1_600_000,
		Splits: []*financev1.Split{{CategoryId: food, AmountMinor: 1_600_000}}})
	e.want(err, codes.FailedPrecondition, "purchase cap")
	// refund the rest, then one more is refused
	_, err = e.svc.CreateRefund(ctx, &financev1.CreateRefundRequest{WorkspaceId: ws, IdempotencyKey: key(), RefundOfTransactionId: p.Id, AmountMinor: 1_500_000,
		Splits: []*financev1.Split{{CategoryId: food, AmountMinor: 1_200_000}, {CategoryId: fun, AmountMinor: 300_000}}})
	e.ok(err)
	_, err = e.svc.CreateRefund(ctx, &financev1.CreateRefundRequest{WorkspaceId: ws, IdempotencyKey: key(), RefundOfTransactionId: p.Id, AmountMinor: 1,
		Splits: []*financev1.Split{{CategoryId: fun}}})
	e.want(err, codes.FailedPrecondition, "fully refunded")
	// only an expense can be refunded
	inc := e.income(ctx, ws, e.account(ctx, ws, "Bank", bank, 0).Id, 10, e.cat(ws, "Salary"))
	_, err = e.svc.CreateRefund(ctx, &financev1.CreateRefundRequest{WorkspaceId: ws, IdempotencyKey: key(), RefundOfTransactionId: inc.Id, AmountMinor: 1, Splits: []*financev1.Split{{CategoryId: e.cat(ws, "Food")}}})
	e.want(err, codes.FailedPrecondition, "refund of an income")
	// voiding the purchase while it has refunds is refused; voiding a refund restores the expense
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: p.Id})
	e.want(err, codes.FailedPrecondition, "void a refunded purchase")
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: r.Transaction.Id})
	e.ok(err)
	e.reconcile(ws)
}

func TestSplitsAreValidated(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 0)
	food, fun, salary := e.cat(ws, "Food"), e.cat(ws, "Fun"), e.cat(ws, "Salary")
	try := func(typ financev1.TransactionType, amount int64, splits ...*financev1.Split) error {
		_, err := e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: typ, AccountId: b.Id, AmountMinor: amount, Splits: splits})
		return err
	}
	e.want(try(spend, 100, &financev1.Split{CategoryId: food, AmountMinor: 0}, &financev1.Split{CategoryId: fun, AmountMinor: 100}), codes.InvalidArgument, "zero split")
	e.want(try(spend, 100, &financev1.Split{CategoryId: food, AmountMinor: -5}, &financev1.Split{CategoryId: fun, AmountMinor: 105}), codes.InvalidArgument, "negative split")
	e.want(try(spend, 100, &financev1.Split{CategoryId: food, AmountMinor: 60}, &financev1.Split{CategoryId: fun, AmountMinor: 30}), codes.InvalidArgument, "does not add up")
	e.want(try(spend, 100, &financev1.Split{CategoryId: food, AmountMinor: 50}, &financev1.Split{CategoryId: food, AmountMinor: 50}), codes.InvalidArgument, "duplicate category")
	e.want(try(spend, 100, &financev1.Split{CategoryId: salary, AmountMinor: 100}), codes.InvalidArgument, "income category on an expense")
	e.want(try(income, 100, &financev1.Split{CategoryId: food, AmountMinor: 100}), codes.InvalidArgument, "expense category on an income")
	e.want(try(spend, 100), codes.InvalidArgument, "no split")
	many := make([]*financev1.Split, 21)
	for i := range many {
		many[i] = &financev1.Split{CategoryId: food, AmountMinor: 1}
	}
	e.want(try(spend, 21, many...), codes.InvalidArgument, "too many")
	// a category of another workspace
	u2, ctx2 := e.user("b")
	ws2 := e.personal(u2)
	b2 := e.account(ctx2, ws2, "B2", bank, 0)
	mine, err := e.newCat(ctx, ws, "Only mine", nil)
	e.ok(err)
	_, err = e.svc.CreateTransaction(ctx2, &financev1.CreateTransactionRequest{WorkspaceId: ws2, IdempotencyKey: key(), Type: spend, AccountId: b2.Id, AmountMinor: 100,
		Splits: []*financev1.Split{{CategoryId: mine.Id, AmountMinor: 100}}})
	e.want(err, codes.InvalidArgument, "category of another workspace")
	// 30 / 70: both categories get their part and the bars add up to the total
	e.txn(ctx, ws, spend, b.Id, 100, "", func(r *financev1.CreateTransactionRequest) {
		r.Splits = []*financev1.Split{{CategoryId: food, AmountMinor: 30}, {CategoryId: fun, AmountMinor: 70}}
	})
	d := e.dash(ctx, ws)
	by := map[string]int64{}
	var sum int64
	for _, x := range d.ExpenseByCategory {
		by[x.Id] = x.AmountMinor
		sum += x.AmountMinor
	}
	if by[food] != 30 || by[fun] != 70 || sum != money(d.Expense, "VND") {
		t.Errorf("by category %v sum %d expense %d", by, sum, money(d.Expense, "VND"))
	}
	// the database refuses what the service would: a split that does not add up, written directly
	_, err = e.pool.Exec(context.Background(), `UPDATE finance_transaction_splits SET amount_minor = 1 WHERE category_id = $1`, food)
	if err == nil {
		t.Error("the database accepted splits that do not add up")
	}
	e.reconcile(ws)
}

// A card paid beyond its debt has a credit balance: it is an asset, never a negative liability, and net worth is the same.
func TestOverpaidCardIsACreditBalanceNotANegativeLiability(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 10_000_000)
	cc := e.account(ctx, ws, "Visa", card, 1_000_000)
	e.transfer(ctx, ws, b.Id, cc.Id, 3_000_000, nil) // pays 2m more than owed
	if e.balance(ctx, ws, cc.Id) != -2_000_000 {
		t.Fatalf("card balance %d, want -2000000", e.balance(ctx, ws, cc.Id))
	}
	d := e.dash(ctx, ws)
	if money(d.Liabilities, "VND") != 0 || money(d.Assets, "VND") != 7_000_000+2_000_000 || money(d.NetWorth, "VND") != 9_000_000 {
		t.Errorf("liabilities %d assets %d net worth %d, want 0, 9000000, 9000000", money(d.Liabilities, "VND"), money(d.Assets, "VND"), money(d.NetWorth, "VND"))
	}
	l, _ := e.svc.ListAccounts(ctx, &financev1.ListAccountsRequest{WorkspaceId: ws})
	if money(l.Liabilities, "VND") != 0 || money(l.Assets, "VND") != 9_000_000 {
		t.Errorf("list totals: liabilities %d assets %d", money(l.Liabilities, "VND"), money(l.Assets, "VND"))
	}
}

// Within a day the transaction entered last is first, on every page: the id is a random uuid and says nothing about the order.
func TestListTransactionsNewestFirstWithinADay(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Cash", cash, 0)
	b := e.account(ctx, ws, "Bank", bank, 100_000_000)
	var made []string
	for i := 1; i <= 5; i++ {
		made = append([]string{e.transfer(ctx, ws, b.Id, c.Id, int64(i)*1_000, nil).Id}, made...)
	}
	var got []string
	token := ""
	for {
		l, err := e.svc.ListTransactions(ctx, &financev1.ListTransactionsRequest{WorkspaceId: ws, Month: e.month(), PageSize: 2, PageToken: token})
		e.ok(err)
		for _, tx := range l.Transactions {
			got = append(got, tx.Id)
		}
		if token = l.NextPageToken; token == "" {
			break
		}
	}
	if strings.Join(got, ",") != strings.Join(made, ",") {
		t.Errorf("listed %v, want newest first %v", got, made)
	}
}
