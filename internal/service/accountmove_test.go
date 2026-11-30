package service

import (
	"context"
	"strings"
	"testing"

	"github.com/huponx/gocommon/apperror"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

func (e *tenv) preview(ctx context.Context, from, to string, ids ...string) (*financev1.PreviewAccountMoveResponse, error) {
	return e.svc.PreviewAccountMove(ctx, &financev1.PreviewAccountMoveRequest{WorkspaceId: from, TargetWorkspaceId: to, AccountIds: ids})
}

func (e *tenv) move(ctx context.Context, from, to string, vis financev1.AccountVisibility, ids ...string) (*financev1.MoveAccountsResponse, error) {
	return e.svc.MoveAccounts(ctx, &financev1.MoveAccountsRequest{WorkspaceId: from, TargetWorkspaceId: to, AccountIds: ids, Visibility: vis, IdempotencyKey: key()})
}

func (e *tenv) moveCat(ctx context.Context, ws, name, icon string, kind financev1.CategoryKind, names map[string]string) string {
	e.t.Helper()
	r, err := e.svc.CreateCategory(ctx, &financev1.CreateCategoryRequest{WorkspaceId: ws, Kind: kind, Name: name, Icon: icon, Names: names})
	e.ok(err)
	return r.Category.Id
}

const expenseKind = financev1.CategoryKind_CATEGORY_KIND_EXPENSE

func (e *tenv) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	e.ok(e.pool.QueryRow(context.Background(), q, args...).Scan(&n))
	return n
}

// A personal account and its transfer partner go to the family workspace and back: same ids, same balances, the
// categories follow (by key, by name, created), both workspaces reconcile and the reports follow the money.
func TestMovePersonalToFamilyAndBack(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	pw := e.personal(u)
	fw := e.family(u)
	e.ok(e.st.EnsureWorkspace(context.Background(), pw))
	e.ok(e.st.EnsureWorkspace(context.Background(), fw))
	a := e.account(ctx, pw, "Bank", bank, 1_000_000)
	b := e.account(ctx, pw, "Wallet", cash, 0)
	c := e.account(ctx, pw, "Other", cash, 500)
	pets := e.moveCat(ctx, pw, "Pets", "paw", expenseKind, map[string]string{"vi": "Thú cưng"})
	gym := e.moveCat(ctx, pw, "Gym", "", expenseKind, nil)
	e.moveCat(ctx, fw, "gym", "", expenseKind, nil)
	e.expense(ctx, pw, a.Id, 100_000, e.cat(pw, "Food"))
	e.expense(ctx, pw, a.Id, 40_000, pets)
	e.expense(ctx, pw, a.Id, 10_000, gym)
	e.income(ctx, pw, a.Id, 300_000, e.cat(pw, "Salary"))
	e.transfer(ctx, pw, a.Id, b.Id, 200_000, &financev1.TransferFee{AmountMinor: 1_000, Splits: []*financev1.Split{{CategoryId: e.cat(pw, "Transfer fee")}}})
	e.expense(ctx, pw, c.Id, 100, e.cat(pw, "Food"))
	balA, balB := e.balance(ctx, pw, a.Id), e.balance(ctx, pw, b.Id)
	before := e.dash(ctx, pw)
	fbefore := e.dash(ctx, fw)

	p, err := e.preview(ctx, pw, fw, a.Id)
	e.ok(err)
	if len(p.Group) != 2 || p.Group[0].Reason != "requested" || p.Group[1].AccountId != b.Id || p.Group[1].Reason != "transfer" || len(p.Blockers) != 0 {
		t.Fatalf("group %v blockers %v", p.Group, p.Blockers)
	}
	if p.Counts.Transactions != 5 || p.Counts.LedgerEntries < 6 {
		t.Errorf("counts %v", p.Counts)
	}
	actions := map[string]string{}
	for _, c := range p.Categories {
		actions[c.Name] = c.Action
	}
	if actions["Food"] != "key" || actions["Gym"] != "name" || actions["Pets"] != "create" || actions["Transfer fee"] != "key" {
		t.Errorf("category plan %v", actions)
	}

	_, err = e.move(ctx, pw, fw, 0, a.Id)
	e.want(err, codes.FailedPrecondition, "group left incomplete")
	if ae := apperror.From(err); ae.Reason != "group_incomplete" || !strings.Contains(ae.Params["missing_ids"], b.Id) {
		t.Errorf("the missing id is not told: %v", err)
	}
	r, err := e.move(ctx, pw, fw, financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED, a.Id, b.Id)
	e.ok(err)
	if len(r.Accounts) != 2 || r.Counts.Transactions != 5 {
		t.Fatalf("moved %v", r)
	}
	for _, m := range r.Accounts {
		if m.Visibility != financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED {
			t.Errorf("visibility %v", m.Visibility)
		}
	}
	if e.balance(ctx, fw, a.Id) != balA || e.balance(ctx, fw, b.Id) != balB {
		t.Errorf("balances %d %d, want %d %d", e.balance(ctx, fw, a.Id), e.balance(ctx, fw, b.Id), balA, balB)
	}
	_, err = e.svc.GetAccount(ctx, &financev1.GetAccountRequest{WorkspaceId: pw, AccountId: a.Id})
	e.want(err, codes.NotFound, "the account is gone from the source")
	e.reconcile(pw)
	e.reconcile(fw)
	after, fafter := e.dash(ctx, pw), e.dash(ctx, fw)
	if money(after.Expense, "VND") != 100 || money(before.Expense, "VND") <= 100 {
		t.Errorf("source expense %d -> %d", money(before.Expense, "VND"), money(after.Expense, "VND"))
	}
	if money(fafter.Expense, "VND")-money(fbefore.Expense, "VND") != money(before.Expense, "VND")-money(after.Expense, "VND") {
		t.Errorf("the target did not gain what the source lost")
	}
	// categories of the target
	if e.count(`SELECT count(*) FROM finance_categories WHERE workspace_id = $1 AND lower(name) = 'pets' AND icon = 'paw'`, fw) != 1 ||
		e.count(`SELECT count(*) FROM finance_category_names n JOIN finance_categories c ON c.id = n.category_id WHERE c.workspace_id = $1 AND c.name = 'Pets' AND n.locale = 'vi'`, fw) != 1 {
		t.Error("Pets was not created with its icon and names")
	}
	if e.count(`SELECT count(*) FROM finance_categories WHERE workspace_id = $1 AND lower(name) = 'gym'`, fw) != 1 {
		t.Error("Gym was created twice")
	}
	if e.count(`SELECT count(*) FROM finance_transaction_splits s JOIN finance_categories c ON c.id = s.category_id WHERE s.workspace_id = $1 AND c.workspace_id <> $1`, fw) != 0 {
		t.Error("a split points at a category of another workspace")
	}

	// undo / void works in the new workspace
	var tid string
	e.ok(e.pool.QueryRow(context.Background(), `SELECT id::text FROM finance_transactions WHERE workspace_id = $1 AND type = 'expense' AND amount_minor = 40000`, fw).Scan(&tid))
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: fw, TransactionId: tid})
	e.ok(err)
	_, err = e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: fw, TransactionId: tid})
	e.ok(err)
	e.reconcile(fw)

	// and back to the personal workspace: private
	back, err := e.move(ctx, fw, pw, financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED, a.Id, b.Id)
	e.ok(err)
	for _, m := range back.Accounts {
		if m.Visibility != financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE {
			t.Errorf("personal target visibility %v", m.Visibility)
		}
	}
	if e.balance(ctx, pw, a.Id) != balA || e.balance(ctx, pw, b.Id) != balB {
		t.Error("balances changed on the way back")
	}
	e.reconcile(pw)
	e.reconcile(fw)
}

// A debt pulls in the account of its payments; a refund the account of its purchase.
func TestMoveGroupsDebtsAndRefunds(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	pw := e.personal(u)
	fw := e.family(u)
	a := e.account(ctx, pw, "Bank", bank, 10_000_000)
	b := e.account(ctx, pw, "Wallet", cash, 1_000_000)
	d := e.debt(ctx, pw, lend, a.Id, 3_000_000)
	_, err := e.pay(ctx, pw, d.Id, b.Id, 1_000_000, 50_000, 10_000)
	e.ok(err)
	p, err := e.preview(ctx, pw, fw, a.Id)
	e.ok(err)
	if len(p.Group) != 2 || p.Group[1].AccountId != b.Id || p.Group[1].Reason != "debt" {
		t.Fatalf("group %v", p.Group)
	}
	if p.Counts.Debts != 1 || p.Counts.Payments != 1 {
		t.Errorf("counts %v", p.Counts)
	}
	r, err := e.move(ctx, pw, fw, 0, b.Id, a.Id)
	e.ok(err)
	if r.Counts.Debts != 1 || r.Counts.Payments != 1 {
		t.Errorf("moved %v", r.Counts)
	}
	got, err := e.svc.GetDebt(ctx, &financev1.GetDebtRequest{WorkspaceId: fw, DebtId: d.Id})
	e.ok(err)
	if got.Debt.OutstandingMinor != 2_000_000 {
		t.Errorf("outstanding %d", got.Debt.OutstandingMinor)
	}
	// the interest and the fee categories of the payment follow
	if e.count(`SELECT count(*) FROM finance_debt_payments p JOIN finance_categories c ON c.id = p.interest_category_id WHERE p.workspace_id = $1 AND c.workspace_id <> $1`, fw) != 0 {
		t.Error("the payment points at a category of another workspace")
	}
	var linked *financev1.Transaction
	lt, err := e.svc.ListTransactions(ctx, &financev1.ListTransactionsRequest{WorkspaceId: fw, Month: e.now.Format("2006-01")})
	e.ok(err)
	for _, tx := range lt.Transactions {
		if tx.DebtPaymentId != "" {
			linked = tx
		}
	}
	if linked == nil || linked.Note != "" || linked.DebtCounterparty != "Nam" {
		t.Errorf("the interest/fee transaction of the payment: %v", linked)
	}
	e.reconcile(pw)
	e.reconcile(fw)
	_, err = e.pay(ctx, fw, d.Id, b.Id, 500_000, 0, 0)
	e.ok(err)
	e.reconcile(fw)

	// a refund on another account
	x := e.account(ctx, fw, "Card", bank, 1_000_000)
	y := e.account(ctx, fw, "Cash", cash, 0)
	buy := e.expense(ctx, fw, x.Id, 100_000, e.cat(fw, "Food"))
	_, err = e.svc.CreateRefund(ctx, &financev1.CreateRefundRequest{WorkspaceId: fw, IdempotencyKey: key(), RefundOfTransactionId: buy.Id, AccountId: y.Id,
		AmountMinor: 10_000, OccurredOn: e.now.Format("2006-01-02"), Splits: []*financev1.Split{{CategoryId: e.cat(fw, "Food")}}})
	e.ok(err)
	p, err = e.preview(ctx, fw, pw, x.Id)
	e.ok(err)
	if len(p.Group) != 2 || p.Group[1].AccountId != y.Id || p.Group[1].Reason != "refund" {
		t.Errorf("refund group %v", p.Group)
	}
}

func TestMoveRefusals(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	u2, ctx2 := e.user("b")
	u3, ctx3 := e.user("c")
	pw := e.personal(u)
	fw := e.family(u)
	e.join(fw, u2, "member")
	other := e.family(u3)
	mine := e.account(ctx, pw, "Mine", bank, 100)
	sh := e.account(ctx2, fw, "Theirs", bank, 100, func(r *financev1.CreateAccountRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED
		r.Grants = []*financev1.AccessGrant{{UserId: u, Level: financev1.AccessLevel_ACCESS_LEVEL_VIEW}}
	})
	_ = ctx3

	_, err := e.move(ctx, fw, pw, 0, sh.Id)
	e.want(err, codes.PermissionDenied, "an account of another member")
	p, err := e.preview(ctx, fw, pw, sh.Id)
	e.ok(err)
	if len(p.Blockers) != 1 || p.Blockers[0].Code != "not_owner" {
		t.Errorf("blockers %v", p.Blockers)
	}
	_, err = e.move(ctx, pw, other, 0, mine.Id)
	e.want(err, codes.NotFound, "a workspace the caller is not in")
	_, err = e.preview(ctx, pw, other, mine.Id)
	e.want(err, codes.NotFound, "preview of a workspace the caller is not in")
	_, err = e.move(ctx, pw, pw, 0, mine.Id)
	e.want(err, codes.InvalidArgument, "the same workspace")
	_, err = e.move(ctx, pw, fw, 0)
	e.want(err, codes.InvalidArgument, "no account")
	// shared needs a manager of the target: u2 is a member of the family
	own2 := e.account(ctx2, fw, "Own", bank, 100)
	pw2 := e.personal(u2)
	_, err = e.move(ctx2, pw2, fw, financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED, e.account(ctx2, pw2, "P", cash, 0).Id)
	e.want(err, codes.PermissionDenied, "shared without being a manager of the target")
	_ = own2
	// an account that is not visible to the caller is not found
	priv := e.account(ctx2, fw, "Private", bank, 100)
	_, err = e.preview(ctx, fw, pw, priv.Id)
	e.want(err, codes.NotFound, "an account the caller cannot see")
	// the key of another request
	k := key()
	req := &financev1.MoveAccountsRequest{WorkspaceId: pw, TargetWorkspaceId: fw, AccountIds: []string{mine.Id}, IdempotencyKey: k}
	_, err = e.svc.MoveAccounts(ctx, req)
	e.ok(err)
	r2, err := e.svc.MoveAccounts(ctx, req)
	e.ok(err)
	if !r2.Replayed || len(r2.Accounts) != 1 {
		t.Errorf("replay %v", r2)
	}
	e.reconcile(fw)
	if e.count(`SELECT count(*) FROM finance_accounts WHERE id = $1 AND workspace_id = $2`, mine.Id, fw) != 1 {
		t.Error("not moved once")
	}
	_, err = e.svc.MoveAccounts(ctx, &financev1.MoveAccountsRequest{WorkspaceId: pw, TargetWorkspaceId: fw, AccountIds: []string{mine.Id},
		Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED, IdempotencyKey: k})
	e.want(err, codes.FailedPrecondition, "the key of another request")
}

func TestMoveDropsGrants(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	u2, _ := e.user("b")
	u3, _ := e.user("c")
	f1 := e.family(u)
	e.join(f1, u2, "member")
	e.join(f1, u3, "member")
	f2 := e.family(u)
	e.join(f2, u3, "member")
	pw := e.personal(u)
	acc := e.account(ctx, f1, "Joint", bank, 100)
	_, err := e.svc.SetAccountAccess(ctx, &financev1.SetAccountAccessRequest{WorkspaceId: f1, AccountId: acc.Id, ExpectedVersion: acc.Version,
		Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED,
		Grants:     []*financev1.AccessGrant{{UserId: u2, Level: financev1.AccessLevel_ACCESS_LEVEL_VIEW}, {UserId: u3, Level: financev1.AccessLevel_ACCESS_LEVEL_WRITE}}})
	e.ok(err)
	p, err := e.preview(ctx, f1, f2, acc.Id)
	e.ok(err)
	if len(p.DroppedGrants) != 1 || p.DroppedGrants[0].UserId != u2 {
		t.Errorf("dropped %v", p.DroppedGrants)
	}
	_, err = e.move(ctx, f1, f2, financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED, acc.Id)
	e.ok(err)
	if e.count(`SELECT count(*) FROM finance_account_access WHERE account_id = $1`, acc.Id) != 1 {
		t.Error("the grant of a member of both was dropped, or the other one kept")
	}
	_, err = e.move(ctx, f2, pw, 0, acc.Id)
	e.ok(err)
	if e.count(`SELECT count(*) FROM finance_account_access WHERE account_id = $1`, acc.Id) != 0 {
		t.Error("a personal workspace keeps grants")
	}
}

// The relaxations of V59 are confined to a move.
func TestLedgerStaysImmutableOutsideMove(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	pw := e.personal(u)
	fw := e.family(u)
	a := e.account(ctx, pw, "Bank", bank, 1000)
	_, err := e.pool.Exec(context.Background(), `UPDATE finance_ledger_entries SET amount_minor = 1 WHERE account_id = $1`, a.Id)
	if err == nil {
		t.Error("an ordinary update of a ledger entry was allowed")
	}
	_, err = e.pool.Exec(context.Background(), `UPDATE finance_ledger_entries SET workspace_id = $1 WHERE account_id = $2`, fw, a.Id)
	if err == nil {
		t.Error("a change of workspace outside a move was allowed")
	}
	tx, err := e.pool.Begin(context.Background())
	e.ok(err)
	defer tx.Rollback(context.Background())
	_, err = tx.Exec(context.Background(), `SELECT set_config('finance.account_move', 'on', true)`)
	e.ok(err)
	if _, err := tx.Exec(context.Background(), `UPDATE finance_ledger_entries SET amount_minor = 1 WHERE account_id = $1`, a.Id); err == nil {
		t.Error("inside a move another column changed")
	}
}
