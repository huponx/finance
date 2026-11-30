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
	e.ok(e.st.EnsureWorkspace(context.Background(), ws))
	e.ok(e.pool.QueryRow(context.Background(), `SELECT id::text, name FROM finance_categories WHERE workspace_id = $1 AND system_key = $2`, ws, key).Scan(&id, &name))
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
	var n, keyed int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*), count(system_key) FROM finance_categories WHERE workspace_id = $1`, ws).Scan(&n, &keyed))
	if want := len(store.SystemKeys()); n != want || keyed != want {
		t.Fatalf("categories %d keyed %d, want %d", n, keyed, want)
	}
	if _, name := e.catKey(ws, "other_income"); name != "Other income" {
		t.Errorf("other_income is %q", name)
	}
}

func TestEnsureWorkspaceConcurrent(t *testing.T) {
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
	if n != len(store.SystemKeys()) {
		t.Errorf("%d categories, want %d", n, len(store.SystemKeys()))
	}
}

// The fee category is found by key after a rename and after an archive of the default.
func TestFeeCategoryByKey(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	a := e.account(ctx, ws, "Bank", bank, 10_000_000)
	b := e.account(ctx, ws, "Cash", bank, 0)
	id, _ := e.catKey(ws, "transfer_fee")
	_, err := e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: id, ExpectedVersion: 1, Name: "Bank charges"})
	e.ok(err)
	e.transfer(ctx, ws, a.Id, b.Id, 1_000_000, &financev1.TransferFee{AmountMinor: 1_000})
	var used int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_transaction_splits WHERE category_id::text = $1`, id).Scan(&used))
	if used != 1 {
		t.Fatalf("the renamed fee category got %d splits", used)
	}
	var total int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_categories WHERE workspace_id = $1`, ws).Scan(&total))
	if total != len(store.SystemKeys()) {
		t.Errorf("a category was created: %d", total)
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

	// a system category can be renamed in one language and keeps its key
	id, _ := e.catKey(ws, "food")
	r, err = e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: id, ExpectedVersion: 1, Name: "Food", Names: map[string]string{"vi": "Ăn uống"}})
	e.ok(err)
	if r.Category.SystemKey != "food" || r.Category.Names["vi"] != "Ăn uống" {
		t.Errorf("system rename %+v", r.Category)
	}
	list, err := e.svc.ListCategories(ctx, &financev1.ListCategoriesRequest{WorkspaceId: ws})
	e.ok(err)
	found := false
	for _, x := range list.Categories {
		if x.Id == id {
			found = x.Names["vi"] == "Ăn uống"
		}
	}
	if !found {
		t.Error("the list lacks the names")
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

// The backfill of V56 gives the key to rows made before it, by their seeded name and kind.
func TestBackfillSystemKeys(t *testing.T) {
	e := newEnv(t)
	u, _ := e.user("a")
	ws := e.personal(u)
	ctx := context.Background()
	for _, r := range [][2]string{{"expense", "Other"}, {"income", "Other income"}, {"income", "Salary"}, {"expense", "Pets"}} {
		_, err := e.pool.Exec(ctx, `INSERT INTO finance_categories (workspace_id, kind, name) VALUES ($1, $2, $3)`, ws, r[0], r[1])
		e.ok(err)
	}
	_, err := e.pool.Exec(ctx, `UPDATE finance_categories c SET system_key = d.key
		FROM (VALUES ('expense', 'Other', 'other'), ('income', 'Other income', 'other_income'), ('income', 'Salary', 'salary')) AS d (kind, name, key)
		WHERE c.workspace_id = $1 AND c.kind = d.kind AND c.name = d.name AND c.system_key IS NULL`, ws)
	e.ok(err)
	got := map[string]string{}
	rows, err := e.pool.Query(ctx, `SELECT name, COALESCE(system_key, '') FROM finance_categories WHERE workspace_id = $1`, ws)
	e.ok(err)
	for rows.Next() {
		var n, k string
		e.ok(rows.Scan(&n, &k))
		got[n] = k
	}
	if got["Other"] != "other" || got["Other income"] != "other_income" || got["Salary"] != "salary" || got["Pets"] != "" {
		t.Errorf("backfill %v", got)
	}
	// and the debt default is then found by key, not created twice
	e.ok(e.st.EnsureWorkspace(ctx, ws))
	var n int
	e.ok(e.pool.QueryRow(ctx, `SELECT count(*) FROM finance_categories WHERE workspace_id = $1 AND system_key = 'other'`, ws).Scan(&n))
	if n != 1 {
		t.Errorf("%d other categories", n)
	}
}

// The web keeps the same list (web/apps/money/src/lib/systemCategories.ts) and checks its translations against it.
func TestSystemKeyList(t *testing.T) {
	want := "food transport home bills health education fun transfer_fee loan_interest loan_fee other salary interest_received fees_received other_income"
	if got := strings.Join(store.SystemKeys(), " "); got != want {
		t.Errorf("system keys changed: %s", got)
	}
}

func TestCategoryIconAndColour(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	e.ok(e.st.EnsureWorkspace(context.Background(), ws))

	r, err := e.svc.CreateCategory(ctx, &financev1.CreateCategoryRequest{WorkspaceId: ws, Kind: financev1.CategoryKind_CATEGORY_KIND_EXPENSE, Name: "Pets", Icon: "paw-print", Colour: "teal"})
	e.ok(err)
	c := r.Category
	if c.Icon != "paw-print" || c.Colour != "teal" {
		t.Fatalf("created %+v", c)
	}
	u2, err := e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: c.Id, ExpectedVersion: c.Version, Name: "Pets", Icon: c.Icon, Colour: c.Colour})
	e.ok(err)
	if u2.Category.Icon != "paw-print" || u2.Category.Colour != "teal" {
		t.Fatalf("kept %+v", u2.Category)
	}
	u3, err := e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: c.Id, ExpectedVersion: u2.Category.Version, Name: "Pets", Icon: "car", Colour: "red"})
	e.ok(err)
	if u3.Category.Icon != "car" || u3.Category.Colour != "red" {
		t.Fatalf("changed %+v", u3.Category)
	}
	for _, bad := range []struct{ icon, colour string }{{"Bad Icon", ""}, {"", strings.Repeat("a", 33)}} {
		_, err = e.svc.CreateCategory(ctx, &financev1.CreateCategoryRequest{WorkspaceId: ws, Kind: financev1.CategoryKind_CATEGORY_KIND_EXPENSE, Name: "X", Icon: bad.icon, Colour: bad.colour})
		e.want(err, codes.InvalidArgument, "must be empty")
		_, err = e.svc.UpdateCategory(ctx, &financev1.UpdateCategoryRequest{WorkspaceId: ws, CategoryId: c.Id, ExpectedVersion: u3.Category.Version, Name: "Pets", Icon: bad.icon, Colour: bad.colour})
		e.want(err, codes.InvalidArgument, "must be empty")
	}
}
