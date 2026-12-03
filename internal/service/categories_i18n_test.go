package service

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/huponx/finance/internal/store"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

func (e *tenv) catKey(ws, key string) (id, name string) {
	e.t.Helper()
	_ = ws
	e.ok(e.st.EnsureWorkspace(context.Background(), ws))
	e.ok(e.pool.QueryRow(context.Background(), `SELECT id::text, name FROM finance_categories WHERE workspace_id IS NULL AND system_key = $1`, key).Scan(&id, &name))
	return id, name
}

func (e *tenv) newCat(ctx context.Context, ws, name string, names map[string]string) (*financev1.Category, error) {
	r, err := e.svc.CreateCategory(ctx, &financev1.CreateCategoryRequest{WorkspaceId: ws, Kind: financev1.CategoryKind_CATEGORY_KIND_EXPENSE, Name: name, Names: names})
	if err != nil {
		return nil, err
	}
	return r.Category, nil
}

func TestSystemKeys(t *testing.T) {
	e := newEnv(t)
	u, _ := e.user("a")
	ws := e.personal(u)
	e.ok(e.st.EnsureWorkspace(context.Background(), ws))
	// the system categories are shared: the workspace has no row of its own, and sees every one of them
	var own int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_categories WHERE workspace_id = $1`, ws).Scan(&own))
	if own != 0 {
		t.Fatalf("the workspace has %d categories of its own, want none", own)
	}
	var shared, keyed int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*), count(system_key) FROM finance_categories WHERE workspace_id IS NULL AND archived_at IS NULL`).Scan(&shared, &keyed))
	if shared < len(store.SystemKeys()) || keyed != shared {
		t.Fatalf("shared %d keyed %d, want at least %d keyed", shared, keyed, len(store.SystemKeys()))
	}
	if _, name := e.catKey(ws, "other_income"); name != "Other income" {
		t.Errorf("other_income is %q", name)
	}
}

func TestEnsureWorkspaceCreatesNoCategories(t *testing.T) {
	e := newEnv(t)
	u, _ := e.user("a")
	ws := e.personal(u)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = e.st.EnsureWorkspace(context.Background(), ws) }()
	}
	wg.Wait()
	var n int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_categories WHERE workspace_id = $1`, ws).Scan(&n))
	if n != 0 {
		t.Errorf("%d categories were copied into the workspace, want none", n)
	}
}

// The fee category is found by key: it is the shared one, the same row for every workspace, and nothing is created.
func TestFeeCategoryByKey(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	a := e.account(ctx, ws, "Bank", bank, 10_000_000)
	b := e.account(ctx, ws, "Cash", bank, 0)
	id, _ := e.catKey(ws, "transfer_fee")
	e.transfer(ctx, ws, a.Id, b.Id, 1_000_000, &financev1.TransferFee{AmountMinor: 1_000})
	var used int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_transaction_splits WHERE category_id::text = $1 AND workspace_id = $2`, id, ws).Scan(&used))
	if used != 1 {
		t.Fatalf("the shared fee category got %d splits", used)
	}
	var own int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_categories WHERE workspace_id = $1`, ws).Scan(&own))
	if own != 0 {
		t.Errorf("a category was created in the workspace: %d", own)
	}
}

func TestCategoryNames(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	e.ok(e.st.EnsureWorkspace(context.Background(), ws))

	c, err := e.newCat(ctx, ws, "Pets", map[string]string{"vi": "Thú cưng", "en": " Pets! "})
	e.ok(err)
	if c.Names["vi"] != "Thú cưng" || c.Names["en"] != "Pets!" || c.SystemKey != "" || c.Version != 1 {
		t.Fatalf("created %+v", c)
	}
	// replace: vi changed, en removed by an empty value
	r, err := e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: c.Id, ExpectedVersion: 1, Name: "Pets", Names: map[string]string{"vi": "Vật nuôi", "en": ""}})
	e.ok(err)
	if len(r.Category.Names) != 1 || r.Category.Names["vi"] != "Vật nuôi" || r.Category.Version != 2 {
		t.Fatalf("replaced %+v", r.Category)
	}
	// only names changed: the version still goes up; a stale one is refused
	r, err = e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: c.Id, ExpectedVersion: 2, Name: "Pets", Names: map[string]string{"vi": "Thú nuôi"}})
	e.ok(err)
	if r.Category.Version != 3 {
		t.Errorf("version %d", r.Category.Version)
	}
	_, err = e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: c.Id, ExpectedVersion: 2, Name: "Pets", Names: map[string]string{"vi": "x"}})
	e.want(err, codes.Aborted, "stale version")
	// clear all
	r, err = e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: c.Id, ExpectedVersion: 3, Name: "Pets"})
	e.ok(err)
	if len(r.Category.Names) != 0 {
		t.Errorf("names left: %v", r.Category.Names)
	}

	_, err = e.newCat(ctx, ws, "Cars", map[string]string{"fr": "Voitures"})
	e.want(err, codes.InvalidArgument, "unsupported locale")
	_, err = e.newCat(ctx, ws, "Cars", map[string]string{"vi": strings.Repeat("a", 101)})
	e.want(err, codes.InvalidArgument, "101 characters")
	_, err = e.newCat(ctx, ws, "Cars", map[string]string{"vi": "   "})
	e.ok(err) // an empty value is "no name"

	// a system category is shared: the workspace names it per language, and the names of the administrator stay as they are
	id, _ := e.catKey(ws, "food")
	cur := e.categoryOf(ctx, ws, id)
	r, err = e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: id, ExpectedVersion: cur.Version, Name: cur.Name, Names: map[string]string{"vi": "Món ăn nhà"}})
	e.ok(err)
	if r.Category.SystemKey != "food" || r.Category.Names["vi"] != "Món ăn nhà" || r.Category.SystemNames["vi"] != "Ăn uống" {
		t.Errorf("system rename %+v", r.Category)
	}
	if got := e.categoryOf(ctx, ws, id); got.Names["vi"] != "Món ăn nhà" || got.Version != cur.Version {
		t.Errorf("the list lacks the names, or the shared row changed: %+v", got)
	}
	// another workspace does not see them
	u2, ctx2 := e.user("b")
	ws2 := e.personal(u2)
	if got := e.categoryOf(ctx2, ws2, id); len(got.Names) != 0 || got.SystemNames["vi"] != "Ăn uống" {
		t.Errorf("the names of one workspace leaked to another: %+v", got)
	}

	// delete cascades the names
	pets, err := e.newCat(ctx, ws, "Toys", map[string]string{"vi": "Đồ chơi"})
	e.ok(err)
	_, err = e.svc.DeleteCategory(ctx, &financev1.DeleteCategoryRequest{WorkspaceId: ws, CategoryId: pets.Id})
	e.ok(err)
	var n int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_category_names WHERE category_id::text = $1`, pets.Id).Scan(&n))
	if n != 0 {
		t.Errorf("%d names left", n)
	}
}

func (e *tenv) categoryOf(ctx context.Context, ws, id string) *financev1.Category {
	e.t.Helper()
	list, err := e.svc.ListCategories(ctx, &financev1.ListCategoriesRequest{WorkspaceId: ws, IncludeArchived: 1})
	e.ok(err)
	for _, x := range list.Categories {
		if x.Id == id {
			return x
		}
	}
	e.t.Fatalf("category %s is not in the list of %s", id, ws)
	return nil
}
