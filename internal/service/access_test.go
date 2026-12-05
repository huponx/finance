package service

import (
	"context"
	"testing"

	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/workspaceclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

type famEnv struct {
	*tenv
	ws                         string
	owner, admin, member, mem2 string
	oc, ac, mc, m2c            context.Context
}

func newFamily(t *testing.T) *famEnv {
	e := newEnv(t)
	f := &famEnv{tenv: e}
	f.owner, f.oc = e.user("owner")
	f.admin, f.ac = e.user("admin")
	f.member, f.mc = e.user("member")
	f.mem2, f.m2c = e.user("member2")
	f.ws = e.family(f.owner)
	e.join(f.ws, f.admin, workspaceclient.Admin)
	e.join(f.ws, f.member, workspaceclient.Member)
	e.join(f.ws, f.mem2, workspaceclient.Member)
	return f
}

func (f *famEnv) canList(ctx context.Context, id string) bool {
	r, err := f.svc.ListAccounts(ctx, &financev1.ListAccountsRequest{WorkspaceId: f.ws, IncludeArchived: 1})
	f.ok(err)
	for _, a := range r.Accounts {
		if a.Id == id {
			return true
		}
	}
	return false
}

// An account is private by default; being the owner or an admin of the workspace opens nothing private.
func TestAccountAccessMatrix(t *testing.T) {
	f := newFamily(t)
	food := f.cat(f.ws, "Food")
	// the account of a member: private by default (nothing asked)
	priv := f.account(f.mc, f.ws, "Husband bank", bank, 1_000)
	if priv.Visibility != financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE {
		t.Fatalf("visibility %v, want private by default", priv.Visibility)
	}
	if !f.canList(f.mc, priv.Id) {
		t.Error("the owner of a private account does not see it")
	}
	for name, ctx := range map[string]context.Context{"workspace owner": f.oc, "admin": f.ac, "other member": f.m2c} {
		if f.canList(ctx, priv.Id) {
			t.Errorf("%s sees a private account", name)
		}
		_, err := f.svc.GetAccount(ctx, &financev1.GetAccountRequest{WorkspaceId: f.ws, AccountId: priv.Id})
		f.want(err, codes.NotFound, name+" reads it")
		_, err = f.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: f.ws, IdempotencyKey: key(), Type: spend, AccountId: priv.Id, AmountMinor: 1, Splits: []*financev1.Split{{CategoryId: food}}})
		f.want(err, codes.NotFound, name+" writes to it")
		_, err = f.svc.AdjustAccountBalance(ctx, &financev1.AdjustAccountBalanceRequest{WorkspaceId: f.ws, AccountId: priv.Id, IdempotencyKey: key(), RealBalanceMinor: 5, Reason: "x"})
		f.want(err, codes.NotFound, name+" adjusts it")
		_, err = f.svc.SetAccountAccess(ctx, &financev1.SetAccountAccessRequest{WorkspaceId: f.ws, AccountId: priv.Id, Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED})
		f.want(err, codes.NotFound, name+" shares it")
	}
	// the owner records a transaction on it: invisible to the others, in lists, dashboards, quick add and the account list
	f.expense(f.mc, f.ws, priv.Id, 100, food)
	for name, ctx := range map[string]context.Context{"owner": f.oc, "admin": f.ac, "other": f.m2c} {
		l, lerr := f.svc.ListTransactions(ctx, &financev1.ListTransactionsRequest{WorkspaceId: f.ws, Month: f.month()})
		f.ok(lerr)
		if len(l.Transactions) != 0 {
			t.Errorf("%s lists %d transactions of a private account", name, len(l.Transactions))
		}
		q, qerr := f.svc.GetQuickAdd(ctx, &financev1.GetQuickAddRequest{WorkspaceId: f.ws})
		f.ok(qerr)
		for _, a := range q.Accounts {
			if a.Account.Id == priv.Id {
				t.Errorf("%s gets the private account in the quick add", name)
			}
		}
		d := f.dash(ctx, f.ws)
		if money(d.Expense, "VND") != 0 || money(d.Assets, "VND") != 0 {
			t.Errorf("%s: the private account is in the family numbers (expense %d assets %d) although the owner did not opt in", name, money(d.Expense, "VND"), money(d.Assets, "VND"))
		}
	}
	// restricted: only the granted, view or write
	rest := f.account(f.mc, f.ws, "Joint", bank, 500, func(r *financev1.CreateAccountRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED
		r.Grants = []*financev1.AccessGrant{{UserId: f.mem2, Level: financev1.AccessLevel_ACCESS_LEVEL_VIEW}}
	})
	if !f.canList(f.m2c, rest.Id) || f.canList(f.ac, rest.Id) || f.canList(f.oc, rest.Id) {
		t.Error("a restricted account is visible to the wrong people")
	}
	_, err := f.svc.CreateTransaction(f.m2c, &financev1.CreateTransactionRequest{WorkspaceId: f.ws, IdempotencyKey: key(), Type: spend, AccountId: rest.Id, AmountMinor: 1, Splits: []*financev1.Split{{CategoryId: food}}})
	f.want(err, codes.PermissionDenied, "a view grant cannot write")
	_, err = f.svc.SetAccountAccess(f.mc, &financev1.SetAccountAccessRequest{WorkspaceId: f.ws, AccountId: rest.Id, ExpectedVersion: rest.Version,
		Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED, Grants: []*financev1.AccessGrant{{UserId: f.mem2, Level: financev1.AccessLevel_ACCESS_LEVEL_WRITE}}})
	f.ok(err)
	f.expense(f.m2c, f.ws, rest.Id, 1, food)
	// sharing with everybody is for an owner or an admin of the workspace
	_, err = f.svc.SetAccountAccess(f.mc, &financev1.SetAccountAccessRequest{WorkspaceId: f.ws, AccountId: priv.Id, ExpectedVersion: priv.Version, Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED})
	f.want(err, codes.PermissionDenied, "a member shares with everybody")
	_, err = f.svc.CreateAccount(f.mc, &financev1.CreateAccountRequest{WorkspaceId: f.ws, IdempotencyKey: key(), Name: "S", Type: cash, Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED})
	f.want(err, codes.PermissionDenied, "a member creates a shared account")
	// shared: everybody reads and writes; only an admin or the owner manages
	sh := f.account(f.ac, f.ws, "Family cash", cash, 1_000, shared)
	for _, ctx := range []context.Context{f.oc, f.ac, f.mc, f.m2c} {
		if !f.canList(ctx, sh.Id) {
			t.Error("a shared account is not visible to a member")
		}
	}
	_, err = f.svc.UpdateAccount(f.mc, &financev1.UpdateAccountRequest{WorkspaceId: f.ws, AccountId: sh.Id, ExpectedVersion: sh.Version, Name: "x"})
	f.want(err, codes.PermissionDenied, "a member edits a shared account")
	_, err = f.svc.UpdateAccount(f.oc, &financev1.UpdateAccountRequest{WorkspaceId: f.ws, AccountId: sh.Id, ExpectedVersion: sh.Version, Name: "Family cash 2"})
	f.ok(err)
	// a transfer needs write on both sides; a hidden counterpart is masked
	_, err = f.svc.CreateTransfer(f.m2c, &financev1.CreateTransferRequest{WorkspaceId: f.ws, IdempotencyKey: key(), FromAccountId: sh.Id, ToAccountId: priv.Id, AmountMinor: 1})
	f.want(err, codes.NotFound, "transfer to an account the caller cannot see")
	tr := f.transfer(f.mc, f.ws, sh.Id, priv.Id, 10, nil)
	l, _ := f.svc.ListTransactions(f.m2c, &financev1.ListTransactionsRequest{WorkspaceId: f.ws, Month: f.month(), Type: financev1.TransactionType_TRANSACTION_TYPE_TRANSFER})
	if len(l.Transactions) != 1 || !l.Transactions[0].MaskedTo || l.Transactions[0].ToAccountId != "" || l.Transactions[0].FromAccountId != sh.Id {
		t.Errorf("the other member sees %+v, want the shared leg and a masked private one", l.Transactions)
	}
	_ = tr
	f.reconcile(f.ws)
}

// include_in_overview adds only an aggregate; family-level numbers are the same for every member; a member who leaves
// takes the access to their private accounts with them.
func TestFamilyOverviewAndDeparture(t *testing.T) {
	f := newFamily(t)
	food := f.cat(f.ws, "Food")
	sh := f.account(f.oc, f.ws, "Family cash", cash, 1_000, shared)
	priv := f.account(f.mc, f.ws, "Wife bank", bank, 5_000, func(r *financev1.CreateAccountRequest) { r.IncludeInOverview = true })
	f.expense(f.mc, f.ws, priv.Id, 300, food)
	var first *financev1.GetDashboardResponse
	for name, ctx := range map[string]context.Context{"owner": f.oc, "admin": f.ac, "member": f.mc, "other": f.m2c} {
		d := f.dash(ctx, f.ws)
		if first == nil {
			first = d
		}
		if money(d.Assets, "VND") != 1_000+4_700 || money(d.Expense, "VND") != 300 {
			t.Errorf("%s: assets %d expense %d, want 5700 and 300 (the same for every member)", name, money(d.Assets, "VND"), money(d.Expense, "VND"))
		}
		if d.PrivateAccounts == nil || money(d.PrivateAccounts.Assets, "VND") != 4_700 {
			t.Errorf("%s: private aggregate %+v", name, d.PrivateAccounts)
		}
		for _, a := range d.Accounts {
			if a.Id == priv.Id && ctx != f.mc {
				t.Errorf("%s sees the name of a private account", name)
			}
		}
		if len(d.Recent) != 0 && ctx != f.mc {
			t.Errorf("%s: recent activities list the private account's transactions", name)
		}
	}
	// a member leaves: the private account is archived in effect and hidden from everybody
	f.leave(f.ws, f.member)
	for _, ctx := range []context.Context{f.oc, f.ac, f.m2c} {
		if f.canList(ctx, priv.Id) {
			t.Error("the private account of a member who left is still visible")
		}
	}
	d := f.dash(f.oc, f.ws)
	if money(d.Assets, "VND") != 1_000 {
		t.Errorf("assets %d after the departure, want only the shared account (1000)", money(d.Assets, "VND"))
	}
	_ = sh
	f.reconcile(f.ws)
}

// Spending by member follows who paid, never the account owner.
func TestExpenseByMemberFollowsThePayer(t *testing.T) {
	f := newFamily(t)
	food := f.cat(f.ws, "Food")
	sh := f.account(f.oc, f.ws, "Family cash", cash, 10_000, shared)
	// the member buys groceries with the shared Family Cash
	f.expense(f.mc, f.ws, sh.Id, 400, food)
	// the admin records one for another member
	f.txn(f.ac, f.ws, spend, sh.Id, 100, food, func(r *financev1.CreateTransactionRequest) { r.PaidBy = f.mem2 })
	d := f.dash(f.oc, f.ws)
	by := map[string]int64{}
	var sum int64
	for _, r := range d.ExpenseByMember {
		by[r.Id] = r.AmountMinor
		sum += r.AmountMinor
	}
	if by[f.member] != 400 || by[f.mem2] != 100 || by[f.owner] != 0 || sum != money(d.Expense, "VND") {
		t.Errorf("by member %v (sum %d, expense %d), want member 400 and member2 100", by, sum, money(d.Expense, "VND"))
	}
	if f.balance(f.oc, f.ws, sh.Id) != 9_500 {
		t.Errorf("Family Cash %d, want 9500", f.balance(f.oc, f.ws, sh.Id))
	}
	// the payer must be a member
	_, ctx := f.user("stranger")
	_ = ctx
	_, err := f.svc.CreateTransaction(f.mc, &financev1.CreateTransactionRequest{WorkspaceId: f.ws, IdempotencyKey: key(), Type: spend, AccountId: sh.Id, AmountMinor: 1,
		PaidBy: "00000000-0000-0000-0000-000000000000", Splits: []*financev1.Split{{CategoryId: food}}})
	f.want(err, codes.InvalidArgument, "payer outside the workspace")
	// a member edits only their own transaction; an admin may edit any on the accounts it can write
	list, _ := f.svc.ListTransactions(f.mc, &financev1.ListTransactionsRequest{WorkspaceId: f.ws, Month: f.month()})
	var admins *financev1.Transaction
	for _, x := range list.Transactions {
		if x.CreatedBy == f.admin {
			admins = x
		}
	}
	_, err = f.svc.DeleteTransaction(f.mc, &financev1.DeleteTransactionRequest{WorkspaceId: f.ws, TransactionId: admins.Id})
	f.want(err, codes.PermissionDenied, "a member removes another member's transaction")
	_, err = f.svc.DeleteTransaction(f.oc, &financev1.DeleteTransactionRequest{WorkspaceId: f.ws, TransactionId: admins.Id})
	f.ok(err)
	f.reconcile(f.ws)
}

// A transaction of the personal workspace never appears in a family and the reverse.
func TestWorkspacesNeverMix(t *testing.T) {
	f := newFamily(t)
	pws := f.personal(f.member)
	food := f.cat(pws, "Food")
	pa := f.account(f.mc, pws, "Mine", bank, 1_000)
	f.expense(f.mc, pws, pa.Id, 100, food)
	fa := f.account(f.mc, f.ws, "Family share", bank, 50, shared2)
	_ = fa
	d := f.dash(f.mc, f.ws)
	if money(d.Assets, "VND") != 0 || money(d.Expense, "VND") != 0 {
		t.Errorf("the family shows personal money: %+v", d)
	}
	l, _ := f.svc.ListTransactions(f.mc, &financev1.ListTransactionsRequest{WorkspaceId: f.ws, Month: f.month()})
	if len(l.Transactions) != 0 {
		t.Errorf("%d personal transactions listed in the family", len(l.Transactions))
	}
	// an account of the family cannot be used from the personal workspace and the reverse
	_, err := f.svc.CreateTransaction(f.mc, &financev1.CreateTransactionRequest{WorkspaceId: pws, IdempotencyKey: key(), Type: spend, AccountId: fa.Id, AmountMinor: 1, Splits: []*financev1.Split{{CategoryId: food}}})
	f.want(err, codes.NotFound, "a family account in the personal workspace")
	_, err = f.svc.CreateTransfer(f.mc, &financev1.CreateTransferRequest{WorkspaceId: pws, IdempotencyKey: key(), FromAccountId: pa.Id, ToAccountId: fa.Id, AmountMinor: 1})
	f.want(err, codes.NotFound, "a transfer across workspaces")
	// a stranger is not a member
	_, sctx := f.user("stranger")
	_, err = f.svc.ListAccounts(sctx, &financev1.ListAccountsRequest{WorkspaceId: f.ws})
	f.want(err, codes.NotFound, "a stranger")
	f.reconcile(pws)
	f.reconcile(f.ws)
}

func shared2(r *financev1.CreateAccountRequest) {
	r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE
}

// Quick-add suggestions are per user: one member's habits never reorder another's.
func TestQuickAddIsPerUser(t *testing.T) {
	f := newFamily(t)
	sh := f.account(f.oc, f.ws, "Family cash", cash, 1_000, shared)
	other := f.account(f.oc, f.ws, "Family bank", bank, 1_000, shared)
	fun, transport := f.cat(f.ws, "Fun"), f.cat(f.ws, "Transport")
	// the member uses Fun and Family bank all day
	for i := 0; i < 3; i++ {
		f.expense(f.mc, f.ws, other.Id, 1, fun)
	}
	qm, err := f.svc.GetQuickAdd(f.mc, &financev1.GetQuickAddRequest{WorkspaceId: f.ws})
	f.ok(err)
	if qm.ExpenseCategories[0].Id != fun || qm.Accounts[0].Account.Id != other.Id || !qm.Accounts[0].LastUsed {
		t.Errorf("the member's own habits: first category %s, first account %s", qm.ExpenseCategories[0].Name, qm.Accounts[0].Account.Name)
	}
	// member2 has no history: the default order, no last-used account, and nothing of the member's habits
	q2, err := f.svc.GetQuickAdd(f.m2c, &financev1.GetQuickAddRequest{WorkspaceId: f.ws})
	f.ok(err)
	if q2.ExpenseCategories[0].Id == fun {
		t.Errorf("member2's first category is %s: the member's habit leaked", q2.ExpenseCategories[0].Name)
	}
	for _, a := range q2.Accounts {
		if a.LastUsed {
			t.Error("member2 has a last-used account without using any")
		}
	}
	// member2 uses Transport and Family cash: the member's order does not change
	f.expense(f.m2c, f.ws, sh.Id, 1, transport)
	qm2, _ := f.svc.GetQuickAdd(f.mc, &financev1.GetQuickAddRequest{WorkspaceId: f.ws})
	if qm2.ExpenseCategories[0].Id != fun || qm2.Accounts[0].Account.Id != other.Id {
		t.Errorf("another member's use reordered the member's suggestions")
	}
	if qm.LastPayer != f.member {
		t.Errorf("last payer %s", qm.LastPayer)
	}
}

func TestArchiveAndDeleteRules(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	a := e.account(ctx, ws, "Bank", bank, 100)
	b := e.account(ctx, ws, "Unused", cash, 0)
	e.expense(ctx, ws, a.Id, 10, food)
	// an account with activity cannot be deleted, one with nothing but its opening balance can (see TestDeleteUnusedAccount)
	_, err := e.svc.DeleteAccount(ctx, &financev1.DeleteAccountRequest{WorkspaceId: ws, AccountId: a.Id})
	e.want(err, codes.FailedPrecondition, "delete a used account")
	_, err = e.svc.DeleteAccount(ctx, &financev1.DeleteAccountRequest{WorkspaceId: ws, AccountId: b.Id})
	e.ok(err)
	// archive needs a zero balance and keeps the history
	_, err = e.svc.ArchiveAccount(ctx, &financev1.ArchiveAccountRequest{WorkspaceId: ws, AccountId: a.Id})
	e.want(err, codes.FailedPrecondition, "archive with a balance")
	c := e.account(ctx, ws, "Cash", cash, 0)
	e.transfer(ctx, ws, a.Id, c.Id, 90, nil)
	r, err := e.svc.ArchiveAccount(ctx, &financev1.ArchiveAccountRequest{WorkspaceId: ws, AccountId: a.Id})
	e.ok(err)
	if !r.Account.Archived {
		t.Error("not archived")
	}
	r2, _ := e.svc.ArchiveAccount(ctx, &financev1.ArchiveAccountRequest{WorkspaceId: ws, AccountId: a.Id})
	if !r2.AlreadyApplied {
		t.Error("archive twice is not idempotent by state")
	}
	l, _ := e.svc.ListAccounts(ctx, &financev1.ListAccountsRequest{WorkspaceId: ws})
	for _, x := range l.Accounts {
		if x.Id == a.Id {
			t.Error("an archived account is listed")
		}
	}
	_, err = e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: spend, AccountId: a.Id, AmountMinor: 1, Splits: []*financev1.Split{{CategoryId: food}}})
	e.want(err, codes.FailedPrecondition, "use an archived account")
	_, err = e.svc.RestoreAccount(ctx, &financev1.RestoreAccountRequest{WorkspaceId: ws, AccountId: a.Id})
	e.ok(err)
	// categories: a used one is archived, never deleted; an unused one can be deleted
	_, err = e.svc.DeleteCategory(ctx, &financev1.DeleteCategoryRequest{WorkspaceId: ws, CategoryId: food})
	e.want(err, codes.FailedPrecondition, "delete a used category")
	before := e.dash(ctx, ws)
	_, err = e.svc.ArchiveCategory(ctx, &financev1.ArchiveCategoryRequest{WorkspaceId: ws, CategoryId: food})
	e.ok(err)
	after := e.dash(ctx, ws)
	if money(before.Expense, "VND") != money(after.Expense, "VND") || len(before.ExpenseByCategory) != len(after.ExpenseByCategory) {
		t.Error("archiving a category changed the past figures")
	}
	cl, _ := e.svc.ListCategories(ctx, &financev1.ListCategoriesRequest{WorkspaceId: ws})
	for _, x := range cl.Categories {
		if x.Id == food {
			t.Error("an archived category is listed")
		}
	}
	_, err = e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: spend, AccountId: a.Id, AmountMinor: 1, Splits: []*financev1.Split{{CategoryId: food}}})
	e.want(err, codes.FailedPrecondition, "new use of an archived category")
	nc, err := e.svc.CreateCategory(ctx, &financev1.CreateCategoryRequest{WorkspaceId: ws, Kind: financev1.CategoryKind_CATEGORY_KIND_EXPENSE, Name: "Pets"})
	e.ok(err)
	_, err = e.svc.CreateCategory(ctx, &financev1.CreateCategoryRequest{WorkspaceId: ws, Kind: financev1.CategoryKind_CATEGORY_KIND_EXPENSE, Name: "pets"})
	e.want(err, codes.AlreadyExists, "duplicate name")
	_, err = e.svc.DeleteCategory(ctx, &financev1.DeleteCategoryRequest{WorkspaceId: ws, CategoryId: nc.Category.Id})
	e.ok(err)
	// merging moves the history
	fun := e.cat(ws, "Fun")
	m, err := e.svc.ReassignCategory(ctx, &financev1.ReassignCategoryRequest{WorkspaceId: ws, CategoryId: food, IntoCategoryId: fun})
	e.ok(err)
	if m.SplitsMoved != 1 {
		t.Errorf("moved %d", m.SplitsMoved)
	}
	e.reconcile(ws)
}

func (e *tenv) ledgerCount(account string) int {
	return e.count(`SELECT count(*) FROM finance_ledger_entries WHERE account_id = $1::uuid`, account)
}

func TestDeleteUnusedAccount(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	del := func(id string) error {
		_, err := e.svc.DeleteAccount(ctx, &financev1.DeleteAccountRequest{WorkspaceId: ws, AccountId: id})
		return err
	}
	// nothing but the opening balance: deleted, entry gone, books still agree
	fresh := e.account(ctx, ws, "Fresh", bank, 500)
	if e.ledgerCount(fresh.Id) != 1 {
		t.Fatal("the opening balance is not posted")
	}
	e.ok(del(fresh.Id))
	if e.ledgerCount(fresh.Id) != 0 || e.count(`SELECT count(*) FROM finance_accounts WHERE id = $1::uuid`, fresh.Id) != 0 {
		t.Error("the account or its opening entry is still there")
	}
	e.reconcile(ws)

	// activity blocks it
	src := e.account(ctx, ws, "Src", bank, 1_000)
	dst := e.account(ctx, ws, "Dst", cash, 0)
	e.expense(ctx, ws, src.Id, 10, food)
	e.want(del(src.Id), codes.FailedPrecondition, "delete an account with an expense")
	e.transfer(ctx, ws, src.Id, dst.Id, 5, nil)
	e.want(del(dst.Id), codes.FailedPrecondition, "delete an account with a transfer")
	adj := e.account(ctx, ws, "Adj", cash, 100)
	_, err := e.svc.AdjustAccountBalance(ctx, &financev1.AdjustAccountBalanceRequest{WorkspaceId: ws, IdempotencyKey: key(), AccountId: adj.Id,
		RealBalanceMinor: 90, Reason: "count", OccurredOn: e.now.Format("2006-01-02")})
	e.ok(err)
	e.want(del(adj.Id), codes.FailedPrecondition, "delete an account with an adjustment")
	dbt := e.account(ctx, ws, "Debt", cash, 0)
	e.debt(ctx, ws, borrow, dbt.Id, 100)
	e.want(del(dbt.Id), codes.FailedPrecondition, "delete an account with a debt")
	sav := e.account(ctx, ws, "Sav", bank, 0)
	g := e.goal(ctx, ws, "Trip", 1_000)
	// a contribution needs money on the account; the opening balance is the only entry before it
	sav2 := e.account(ctx, ws, "Sav2", bank, 300)
	_, err = e.contribute(ctx, ws, g.Id, sav2.Id, 100)
	e.ok(err)
	e.want(del(sav2.Id), codes.FailedPrecondition, "delete an account with a savings contribution")
	_ = sav
	cc := e.account(ctx, ws, "Card", card, 30_000_000)
	e.imported(ctx, ws, cc.Id)
	e.want(del(cc.Id), codes.FailedPrecondition, "delete a card with an installment plan")
	e.reconcile(ws)

	// who cannot manage the account cannot delete it
	f := newFamily(t)
	sh := f.account(f.ac, f.ws, "Family", cash, 10, shared)
	_, err = f.svc.DeleteAccount(f.mc, &financev1.DeleteAccountRequest{WorkspaceId: f.ws, AccountId: sh.Id})
	f.want(err, codes.PermissionDenied, "a member deletes a shared account")
}

func TestChangeAccountType(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	upd := func(a *financev1.Account, typ financev1.AccountType, limit int64) (*financev1.Account, error) {
		r, err := e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: a.Id, ExpectedVersion: a.Version, Name: a.Name, Type: typ, CreditLimitMinor: limit})
		if err != nil {
			return nil, err
		}
		return r.Account, nil
	}
	// same class: a label, the ledger is untouched (even with activity)
	used := e.account(ctx, ws, "Used", bank, 100)
	e.expense(ctx, ws, used.Id, 10, food)
	before := e.ledgerCount(used.Id)
	got, err := upd(used, financev1.AccountType_ACCOUNT_TYPE_EWALLET, 0)
	e.ok(err)
	if got.Type != financev1.AccountType_ACCOUNT_TYPE_EWALLET || e.ledgerCount(used.Id) != before || got.BalanceMinor != 90 {
		t.Errorf("asset to asset: type %v entries %d balance %d", got.Type, e.ledgerCount(used.Id), got.BalanceMinor)
	}
	// unspecified keeps the type
	got, err = upd(got, financev1.AccountType_ACCOUNT_TYPE_UNSPECIFIED, 0)
	e.ok(err)
	if got.Type != financev1.AccountType_ACCOUNT_TYPE_EWALLET {
		t.Error("an unspecified type changed the type")
	}
	// a stale version is refused
	_, err = e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: used.Id, ExpectedVersion: used.Version, Name: "x"})
	e.want(err, codes.Aborted, "a stale version")

	// an unused bank account becomes a card: one entry, the amount is now owed
	b := e.account(ctx, ws, "Mistake", bank, 100)
	c, err := upd(b, card, 5_000)
	e.ok(err)
	if e.ledgerCount(b.Id) != 1 || c.BalanceMinor != 100 || c.CreditLimitMinor != 5_000 || c.Type != card {
		t.Errorf("bank to card: entries %d owed %d limit %d", e.ledgerCount(b.Id), c.BalanceMinor, c.CreditLimitMinor)
	}
	if e.count(`SELECT count(*) FROM finance_ledger_entries WHERE account_id = $1::uuid AND entry_type = 'opening_balance' AND direction = 'debit'`, b.Id) != 1 {
		t.Error("the opening balance of a card is not a debit")
	}
	// and back: the limit goes, the balance is 100 again
	back, err := upd(c, bank, 0)
	e.ok(err)
	if back.CreditLimitMinor != 0 || back.BalanceMinor != 100 || e.ledgerCount(b.Id) != 1 {
		t.Errorf("card to bank: limit %d balance %d", back.CreditLimitMinor, back.BalanceMinor)
	}
	if e.count(`SELECT count(*) FROM finance_accounts WHERE id = $1::uuid AND credit_limit_minor IS NULL AND class = 'asset'`, b.Id) != 1 {
		t.Error("the limit is not NULL on an asset")
	}
	e.reconcile(ws)

	// a used account keeps its class
	reason := func(err error) {
		t.Helper()
		e.want(err, codes.FailedPrecondition, "class change of a used account")
		if ae := apperror.From(err); ae.Reason != "type_class_change" {
			t.Errorf("the reason is %q, want type_class_change", ae.Reason)
		}
	}
	_, err = upd(got, card, 100)
	reason(err)
	dbt := e.account(ctx, ws, "D", cash, 0)
	e.debt(ctx, ws, borrow, dbt.Id, 10)
	dd, _ := e.svc.GetAccount(ctx, &financev1.GetAccountRequest{WorkspaceId: ws, AccountId: dbt.Id})
	_, err = upd(dd.Account, card, 100)
	reason(err)
	cc := e.account(ctx, ws, "C", card, 30_000_000)
	e.imported(ctx, ws, cc.Id)
	cg, _ := e.svc.GetAccount(ctx, &financev1.GetAccountRequest{WorkspaceId: ws, AccountId: cc.Id})
	_, err = upd(cg.Account, bank, 0)
	reason(err)
	e.reconcile(ws)
}

func TestUnusedAccountExceptionIsNarrow(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	a := e.account(ctx, ws, "A", bank, 100)
	e.expense(ctx, ws, a.Id, 10, food)
	exec := func(setFlag bool, q string, args ...any) error {
		tx, err := e.pool.Begin(context.Background())
		e.ok(err)
		defer tx.Rollback(context.Background())
		if setFlag {
			_, err = tx.Exec(context.Background(), `SELECT set_config('finance.account_unused', 'on', true)`)
			e.ok(err)
		}
		_, err = tx.Exec(context.Background(), q, args...)
		return err
	}
	// without the flag nothing is deleted, not even an opening balance
	if exec(false, `DELETE FROM finance_ledger_entries WHERE account_id = $1::uuid AND entry_type = 'opening_balance'`, a.Id) == nil {
		t.Error("an opening balance was deleted without the flag")
	}
	// with the flag, only an opening balance
	if exec(true, `DELETE FROM finance_ledger_entries WHERE account_id = $1::uuid AND entry_type <> 'opening_balance'`, a.Id) == nil {
		t.Error("a ledger entry other than the opening balance was deleted")
	}
	// the flag never allows an update
	if exec(true, `UPDATE finance_ledger_entries SET amount_minor = 1 WHERE account_id = $1::uuid`, a.Id) == nil {
		t.Error("a ledger entry was updated")
	}
	if e.ledgerCount(a.Id) != 2 {
		t.Error("the ledger changed")
	}
}

// Only a restricted account has grants: private is the owner alone, whatever the request carries.
func TestPrivateAccountHasNoGrants(t *testing.T) {
	f := newFamily(t)
	grantOf := func(level financev1.AccessLevel) []*financev1.AccessGrant {
		return []*financev1.AccessGrant{{UserId: f.mem2, Level: level}}
	}
	grants := func(id string) int {
		r, err := f.svc.ListAccountAccess(f.mc, &financev1.ListAccountAccessRequest{WorkspaceId: f.ws, AccountId: id})
		f.ok(err)
		return len(r.Grants)
	}
	// created private with a grant: the grant is dropped
	priv := f.account(f.mc, f.ws, "Mine", bank, 100, func(r *financev1.CreateAccountRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE
		r.Grants = grantOf(financev1.AccessLevel_ACCESS_LEVEL_WRITE)
	})
	if f.canList(f.m2c, priv.Id) || grants(priv.Id) != 0 {
		t.Error("a private account was created with a grant")
	}
	// restricted gives the access; private takes it away and does not keep it for later
	rest := f.account(f.mc, f.ws, "Joint", bank, 100, func(r *financev1.CreateAccountRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED
		r.Grants = grantOf(financev1.AccessLevel_ACCESS_LEVEL_WRITE)
	})
	if !f.canList(f.m2c, rest.Id) || grants(rest.Id) != 1 {
		t.Fatal("a restricted account does not reach its grantee")
	}
	set := func(version int64, vis financev1.AccountVisibility, g []*financev1.AccessGrant) int64 {
		r, err := f.svc.SetAccountAccess(f.mc, &financev1.SetAccountAccessRequest{WorkspaceId: f.ws, AccountId: rest.Id, ExpectedVersion: version, Visibility: vis, Grants: g})
		f.ok(err)
		return r.Account.Version
	}
	v := set(rest.Version, financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE, grantOf(financev1.AccessLevel_ACCESS_LEVEL_WRITE))
	if f.canList(f.m2c, rest.Id) || grants(rest.Id) != 0 {
		t.Error("a private account still reaches the former grantee")
	}
	set(v, financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED, nil)
	if f.canList(f.m2c, rest.Id) {
		t.Error("going back to restricted brought the old grant back")
	}
}
