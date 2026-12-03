package service

import (
	"context"
	"strings"
	"testing"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

// The system categories are rows without a workspace: every workspace uses the same ones.

func (e *tenv) adminCtx() context.Context {
	_, ctx := e.user("sysadmin")
	return ctx
}

func (e *tenv) hidden(ws string) map[string]bool {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT category_id::text FROM finance_workspace_hidden_categories WHERE workspace_id = $1`, ws)
	e.ok(err)
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		e.ok(rows.Scan(&id))
		out[id] = true
	}
	return out
}

func (e *tenv) listIDs(ctx context.Context, ws string, includeArchived bool) map[string]*financev1.Category {
	e.t.Helper()
	req := &financev1.ListCategoriesRequest{WorkspaceId: ws}
	if includeArchived {
		req.IncludeArchived = 1
	}
	r, err := e.svc.ListCategories(ctx, req)
	e.ok(err)
	out := map[string]*financev1.Category{}
	for _, c := range r.Categories {
		out[c.Id] = c
	}
	return out
}

func TestEveryWorkspaceSeesTheSameSystemCategories(t *testing.T) {
	e := newEnv(t)
	u1, ctx1 := e.user("a")
	u2, ctx2 := e.user("b")
	w1, w2 := e.personal(u1), e.personal(u2)
	id1, _ := e.catKey(w1, "food")
	id2, _ := e.catKey(w2, "food")
	if id1 != id2 {
		t.Fatalf("two workspaces have two food categories: %s %s", id1, id2)
	}
	l1, l2 := e.listIDs(ctx1, w1, false), e.listIDs(ctx2, w2, false)
	if l1[id1] == nil || l2[id2] == nil || l1[id1].SystemKey != "food" || l1[id1].Archived {
		t.Fatalf("the system category is not listed or not usable: %+v", l1[id1])
	}
	// and the two can use it in a transaction without any copy
	a1 := e.account(ctx1, w1, "Bank", bank, 1_000_000)
	a2 := e.account(ctx2, w2, "Bank", bank, 1_000_000)
	e.expense(ctx1, w1, a1.Id, 100, id1)
	e.expense(ctx2, w2, a2.Id, 200, id2)
}

func TestHidingASystemCategoryAffectsOneWorkspace(t *testing.T) {
	e := newEnv(t)
	u1, ctx1 := e.user("a")
	u2, ctx2 := e.user("b")
	w1, w2 := e.personal(u1), e.personal(u2)
	fun, _ := e.catKey(w1, "fun")
	a1 := e.account(ctx1, w1, "Bank", bank, 1_000_000)
	e.expense(ctx1, w1, a1.Id, 100, fun) // history that stays after hiding

	r, err := e.svc.ArchiveCategory(ctx1, &financev1.ArchiveCategoryRequest{WorkspaceId: w1, CategoryId: fun})
	e.ok(err)
	if !r.Category.Archived || r.AlreadyApplied {
		t.Fatalf("hide: %+v", r)
	}
	if !e.hidden(w1)[fun] || e.hidden(w2)[fun] {
		t.Fatal("the hidden row is not exactly the one of the first workspace")
	}
	if _, ok := e.listIDs(ctx1, w1, false)[fun]; ok {
		t.Error("a hidden category is in the default list")
	}
	if c := e.listIDs(ctx1, w1, true)[fun]; c == nil || !c.Archived {
		t.Errorf("a hidden category shows archived with include_archived: %+v", c)
	}
	if c := e.listIDs(ctx2, w2, false)[fun]; c == nil || c.Archived {
		t.Errorf("the other workspace still has it: %+v", c)
	}
	// a new transaction cannot pick it here, history is kept, the other workspace can
	_, err = e.svc.CreateTransaction(ctx1, &financev1.CreateTransactionRequest{WorkspaceId: w1, IdempotencyKey: key(), Type: spend, AccountId: a1.Id, AmountMinor: 5,
		Splits: []*financev1.Split{{CategoryId: fun, AmountMinor: 5}}})
	e.want(err, codes.FailedPrecondition, "a hidden category on a new transaction")
	a2 := e.account(ctx2, w2, "Bank", bank, 1_000_000)
	e.expense(ctx2, w2, a2.Id, 5, fun)
	// idempotent, and it comes back
	r, err = e.svc.ArchiveCategory(ctx1, &financev1.ArchiveCategoryRequest{WorkspaceId: w1, CategoryId: fun})
	e.ok(err)
	if !r.AlreadyApplied {
		t.Error("hiding twice is not idempotent")
	}
	rr, err := e.svc.RestoreCategory(ctx1, &financev1.RestoreCategoryRequest{WorkspaceId: w1, CategoryId: fun})
	e.ok(err)
	if rr.Category.Archived || e.hidden(w1)[fun] {
		t.Fatalf("restore: %+v", rr)
	}
}

func TestAWorkspaceCannotChangeOrDeleteASystemCategory(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	id, _ := e.catKey(ws, "food")
	cur := e.categoryOf(ctx, ws, id)
	upd := func(name, icon, colour string) error {
		_, err := e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: id, ExpectedVersion: cur.Version, Name: name, Icon: icon, Colour: colour})
		return err
	}
	e.want(upd("Groceries", cur.Icon, cur.Colour), codes.FailedPrecondition, "rename")
	e.want(upd(cur.Name, "star", cur.Colour), codes.FailedPrecondition, "icon")
	e.want(upd(cur.Name, cur.Icon, "red"), codes.FailedPrecondition, "colour")
	e.ok(upd(cur.Name, cur.Icon, cur.Colour)) // naming per language is the only change a workspace may make
	_, err := e.svc.DeleteCategory(ctx, &financev1.DeleteCategoryRequest{WorkspaceId: ws, CategoryId: id})
	e.want(err, codes.FailedPrecondition, "delete")
	var n int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_categories WHERE id::text = $1`, id).Scan(&n))
	if n != 1 {
		t.Fatal("the shared category is gone")
	}
}

func TestProtectedSystemCategoriesCannotBeHiddenOrMerged(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	fee, _ := e.catKey(ws, "transfer_fee")
	other, _ := e.catKey(ws, "other")
	_, err := e.svc.ArchiveCategory(ctx, &financev1.ArchiveCategoryRequest{WorkspaceId: ws, CategoryId: fee})
	e.want(err, codes.FailedPrecondition, "hide a protected category")
	_, err = e.svc.ReassignCategory(ctx, &financev1.ReassignCategoryRequest{WorkspaceId: ws, CategoryId: fee, IntoCategoryId: other})
	e.want(err, codes.FailedPrecondition, "merge a protected category")
}

func TestMergingASystemCategoryMovesOnlyThisWorkspaceAndHidesIt(t *testing.T) {
	e := newEnv(t)
	u1, ctx1 := e.user("a")
	u2, ctx2 := e.user("b")
	w1, w2 := e.personal(u1), e.personal(u2)
	food, _ := e.catKey(w1, "food")
	other, _ := e.catKey(w1, "other")
	a1 := e.account(ctx1, w1, "Bank", bank, 1_000_000)
	a2 := e.account(ctx2, w2, "Bank", bank, 1_000_000)
	e.expense(ctx1, w1, a1.Id, 100, food)
	e.expense(ctx1, w1, a1.Id, 50, other)
	e.expense(ctx2, w2, a2.Id, 700, food)
	r, err := e.svc.ReassignCategory(ctx1, &financev1.ReassignCategoryRequest{WorkspaceId: w1, CategoryId: food, IntoCategoryId: other})
	e.ok(err)
	if r.SplitsMoved != 1 {
		t.Fatalf("moved %d", r.SplitsMoved)
	}
	var inFood2 int64
	e.ok(e.pool.QueryRow(context.Background(), `SELECT COALESCE(sum(amount_minor), 0) FROM finance_transaction_splits WHERE category_id::text = $1 AND workspace_id = $2`, food, w2).Scan(&inFood2))
	if inFood2 != 700 {
		t.Fatalf("the other workspace lost its food spending: %d", inFood2)
	}
	if !e.hidden(w1)[food] || e.hidden(w2)[food] {
		t.Fatal("food is hidden in the wrong workspaces")
	}
}

func TestNamesOfASystemCategoryBelongToTheWorkspaceThatGaveThem(t *testing.T) {
	e := newEnv(t)
	u1, ctx1 := e.user("a")
	u2, ctx2 := e.user("b")
	w1, w2 := e.personal(u1), e.personal(u2)
	id, _ := e.catKey(w1, "home")
	cur := e.categoryOf(ctx1, w1, id)
	_, err := e.svc.UpdateCategory(ctx1, &financev1.UpdateCategoryRequest{WorkspaceId: w1, CategoryId: id, ExpectedVersion: cur.Version, Name: cur.Name, Names: map[string]string{"vi": "Tổ ấm"}})
	e.ok(err)
	if got := e.categoryOf(ctx1, w1, id); got.Names["vi"] != "Tổ ấm" || got.SystemNames["vi"] == "" {
		t.Errorf("w1: %+v", got)
	}
	if got := e.categoryOf(ctx2, w2, id); len(got.Names) != 0 {
		t.Errorf("w2 sees the names of w1: %+v", got)
	}
	// removing them goes back to the names of the administrator
	_, err = e.svc.UpdateCategory(ctx1, &financev1.UpdateCategoryRequest{WorkspaceId: w1, CategoryId: id, ExpectedVersion: cur.Version, Name: cur.Name})
	e.ok(err)
	if got := e.categoryOf(ctx1, w1, id); len(got.Names) != 0 {
		t.Errorf("names left: %+v", got)
	}
}

func TestACategoryOfAWorkspaceCannotTakeTheNameOfASystemOne(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	_, err := e.newCat(ctx, ws, "food", nil)
	e.want(err, codes.AlreadyExists, "a name of a system category of the same kind")
	// the other kind is free
	r, err := e.svc.CreateCategory(ctx, &financev1.CreateCategoryRequest{WorkspaceId: ws, Kind: financev1.CategoryKind_CATEGORY_KIND_INCOME, Name: "Food"})
	e.ok(err)
	if r.Category.SystemKey != "" {
		t.Fatalf("%+v", r.Category)
	}
}

func TestTheDatabaseKeepsASplitToItsWorkspaceOrToSharedCategories(t *testing.T) {
	e := newEnv(t)
	u1, ctx1 := e.user("a")
	u2, ctx2 := e.user("b")
	w1, w2 := e.personal(u1), e.personal(u2)
	mine, err := e.newCat(ctx1, w1, "Only mine", nil)
	e.ok(err)
	a2 := e.account(ctx2, w2, "Bank", bank, 1_000_000)
	food, _ := e.catKey(w2, "food")
	tx := e.expense(ctx2, w2, a2.Id, 100, food)
	// a split of workspace 2 that points at a category of workspace 1 is refused by the trigger, whatever the code does
	_, err = e.pool.Exec(context.Background(), `UPDATE finance_transaction_splits SET category_id = $1::uuid WHERE transaction_id::text = $2`, mine.Id, tx.Id)
	if err == nil {
		t.Fatal("a split took a category of another workspace")
	}
	// and one of the wrong kind
	salary, _ := e.catKey(w2, "salary")
	_, err = e.pool.Exec(context.Background(), `UPDATE finance_transaction_splits SET category_id = $1::uuid WHERE transaction_id::text = $2`, salary, tx.Id)
	if err == nil {
		t.Fatal("an expense took an income category")
	}
}

func TestAdminKeepsTheSystemCategories(t *testing.T) {
	e := newEnv(t)
	admin := e.adminCtx()
	u, ctx := e.user("a")
	ws := e.personal(u)

	skey := "zz_" + strings.ToLower(strings.ReplaceAll(e.pfx, "fin", ""))[:8]
	t.Cleanup(func() {
		// the workspace of the test (and with it what used the category) goes first: this cleanup runs before the one of newEnv
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM workspace_workspaces WHERE created_by IN (SELECT id FROM identity_users WHERE email LIKE $1)`, e.pfx+"%")
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM finance_categories WHERE workspace_id IS NULL AND system_key = $1`, skey)
	})
	// create: needs a kind, the key is valid and new
	_, err := e.svc.PutSystemCategory(admin, &financev1.PutSystemCategoryRequest{Key: "Bad Key", Kind: financev1.CategoryKind_CATEGORY_KIND_EXPENSE, Name: "x"})
	e.want(err, codes.InvalidArgument, "a bad key")
	_, err = e.svc.PutSystemCategory(admin, &financev1.PutSystemCategoryRequest{Key: skey, Name: "Pets"})
	e.want(err, codes.InvalidArgument, "no kind")
	r, err := e.svc.PutSystemCategory(admin, &financev1.PutSystemCategoryRequest{Key: skey, Kind: financev1.CategoryKind_CATEGORY_KIND_EXPENSE, Name: "Pets " + skey, Icon: "paw-print", Names: map[string]string{"vi": "Thú cưng"}, Position: 120})
	e.ok(err)
	if r.Category.Version != 1 || r.Category.Names["vi"] != "Thú cưng" || r.Category.Protected {
		t.Fatalf("created %+v", r.Category)
	}
	_, err = e.svc.PutSystemCategory(admin, &financev1.PutSystemCategoryRequest{Key: skey, Kind: financev1.CategoryKind_CATEGORY_KIND_EXPENSE, Name: "Again"})
	e.want(err, codes.AlreadyExists, "the same key twice")

	// every workspace sees it at once, with the names of the administrator, without any copy
	var id string
	e.ok(e.pool.QueryRow(context.Background(), `SELECT id::text FROM finance_categories WHERE workspace_id IS NULL AND system_key = $1`, skey).Scan(&id))
	got := e.listIDs(ctx, ws, false)[id]
	if got == nil || got.SystemNames["vi"] != "Thú cưng" || got.Icon != "paw-print" {
		t.Fatalf("a workspace does not see the new category: %+v", got)
	}
	var own int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_categories WHERE workspace_id = $1`, ws).Scan(&own))
	if own != 0 {
		t.Fatalf("a copy was made: %d", own)
	}

	// change: needs the version; the kind does not change
	_, err = e.svc.PutSystemCategory(admin, &financev1.PutSystemCategoryRequest{Key: skey, Name: "Pets 2", ExpectedVersion: 99})
	e.want(err, codes.Aborted, "a stale version")
	r, err = e.svc.PutSystemCategory(admin, &financev1.PutSystemCategoryRequest{Key: skey, Kind: financev1.CategoryKind_CATEGORY_KIND_INCOME, Name: "Pets " + skey + "!", ExpectedVersion: 1, Names: map[string]string{"vi": "Vật nuôi"}})
	e.ok(err)
	if r.Category.Version != 2 || r.Category.Kind != financev1.CategoryKind_CATEGORY_KIND_EXPENSE || r.Category.Names["vi"] != "Vật nuôi" {
		t.Fatalf("changed %+v", r.Category)
	}

	// retire: no workspace can pick it for a new transaction, history stays; restore brings it back
	a := e.account(ctx, ws, "Bank", bank, 1_000_000)
	e.expense(ctx, ws, a.Id, 10, id)
	ar, err := e.svc.ArchiveSystemCategory(admin, &financev1.ArchiveSystemCategoryRequest{Key: skey})
	e.ok(err)
	if !ar.Category.Archived || ar.AlreadyApplied {
		t.Fatalf("%+v", ar)
	}
	if c := e.listIDs(ctx, ws, true)[id]; c == nil || !c.Archived {
		t.Errorf("a retired category must show as archived: %+v", c)
	}
	_, err = e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: spend, AccountId: a.Id, AmountMinor: 5,
		Splits: []*financev1.Split{{CategoryId: id, AmountMinor: 5}}})
	e.want(err, codes.FailedPrecondition, "a retired category on a new transaction")
	// a workspace cannot bring back what the administrator retired
	_, err = e.svc.RestoreCategory(ctx, &financev1.RestoreCategoryRequest{WorkspaceId: ws, CategoryId: id})
	e.want(err, codes.FailedPrecondition, "a workspace restoring a retired category")
	rr, err := e.svc.RestoreSystemCategory(admin, &financev1.RestoreSystemCategoryRequest{Key: skey})
	e.ok(err)
	if rr.Category.Archived {
		t.Fatalf("%+v", rr)
	}
	// a protected one cannot be retired
	_, err = e.svc.ArchiveSystemCategory(admin, &financev1.ArchiveSystemCategoryRequest{Key: "transfer_fee"})
	e.want(err, codes.FailedPrecondition, "retiring a protected category")
	_, err = e.svc.ArchiveSystemCategory(admin, &financev1.ArchiveSystemCategoryRequest{Key: "nope_nope"})
	e.want(err, codes.NotFound, "an unknown key")

	list, err := e.svc.ListSystemCategories(admin, &financev1.ListSystemCategoriesRequest{})
	e.ok(err)
	if len(list.Categories) < 16 {
		t.Fatalf("the list has %d system categories", len(list.Categories))
	}
}
