package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// V71 and V72 move every workspace from its own copies of the system categories to the shared rows. This test builds a
// scratch database at the schema of V70, fills it with data the way the old code wrote it (copies, an archived copy, a
// copy that was renamed, one that got an icon, names per language, splits, a budget rule, a debt payment, quick-add habits),
// runs the two migrations and checks that nothing a user did is lost and no amount moved. It needs the admin rights to
// create a database: FINANCE_TEST_POSTGRES_URL, and the legacy migrations (db-migration/migrations/legacy) next to the repositories.

func migrationFiles(t *testing.T, upTo int) []string {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "db-migration", "migrations", "legacy")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Skipf("no migrations folder: %v", err)
	}
	re := regexp.MustCompile(`^V(\d+)__`)
	type f struct {
		n    int
		path string
	}
	var files []f
	for _, e := range entries {
		if m := re.FindStringSubmatch(e.Name()); m != nil {
			n, _ := strconv.Atoi(m[1])
			files = append(files, f{n, filepath.Join(dir, e.Name())})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].n < files[j].n })
	var out []string
	for _, x := range files {
		if x.n <= upTo {
			out = append(out, x.path)
		}
	}
	return out
}

func applyFiles(ctx context.Context, t *testing.T, conn *pgx.Conn, paths ...string) {
	t.Helper()
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		// the simple protocol runs a file of several statements in one go (and in one implicit transaction)
		if _, err := conn.Exec(ctx, string(b)); err != nil {
			t.Fatalf("%s: %v", filepath.Base(p), err)
		}
	}
}

func TestSystemCategoryMigrationKeepsEveryUsersData(t *testing.T) {
	url := os.Getenv("FINANCE_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("FINANCE_TEST_POSTGRES_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	db := fmt.Sprintf("fin_mig_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+db); err != nil {
		t.Skipf("cannot create a scratch database: %v", err)
	}
	// a connection of its own: `admin` is closed (deferred) before the cleanups run
	t.Cleanup(func() {
		c, err := pgx.Connect(ctx, url)
		if err != nil {
			return
		}
		defer c.Close(ctx)
		_, _ = c.Exec(ctx, "DROP DATABASE IF EXISTS "+db+" WITH (FORCE)")
	})
	cfg, _ := pgx.ParseConfig(url)
	cfg.Database = db
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	applyFiles(ctx, t, conn, migrationFiles(t, 70)...)
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	one := func(sql string, args ...any) string {
		t.Helper()
		var s string
		if err := conn.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
		return s
	}

	// ---- the data, written the way the old code did ----
	// This test replays the migrations up to V70 on an empty database, where the foreign keys to identity_users and
	// workspace_workspaces still exist (V93 drops them): the rows of those two tables are part of that old schema, not
	// something finance reads.
	user := one(`INSERT INTO identity_users (email, name) VALUES ('mig@example.test', 'Mig') RETURNING id::text`)
	keys := []struct{ key, kind, name string }{
		{"food", "expense", "Food"}, {"transport", "expense", "Transport"}, {"home", "expense", "Home"}, {"bills", "expense", "Bills"},
		{"fun", "expense", "Fun"}, {"transfer_fee", "expense", "Transfer fee"}, {"loan_interest", "expense", "Loan interest"},
		{"loan_fee", "expense", "Loan fee"}, {"other", "expense", "Other"}, {"salary", "income", "Salary"},
		{"interest_received", "income", "Interest received"}, {"fees_received", "income", "Fees received"},
		{"other_income", "income", "Other income"}, {"health", "expense", "Health"}, {"education", "expense", "Education"},
	}
	type ws struct{ id, account string }
	copies := map[string]map[string]string{} // workspace -> key -> copy id
	mkws := func(label string) ws {
		id := one(`INSERT INTO workspace_workspaces (kind, name, created_by) VALUES ('family', $1, $2) RETURNING id::text`, label, user)
		mustExec(`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`, id, user)
		mustExec(`INSERT INTO finance_settings (workspace_id) VALUES ($1)`, id)
		acc := one(`INSERT INTO finance_accounts (workspace_id, name, type, class, currency, visibility, owner_user_id, created_by) VALUES ($1, 'Bank', 'bank', 'asset', 'VND', 'shared', $2, $2) RETURNING id::text`, id, user)
		copies[id] = map[string]string{}
		for _, k := range keys {
			copies[id][k.key] = one(`INSERT INTO finance_categories (workspace_id, kind, name, system_key) VALUES ($1, $2, $3, $4) RETURNING id::text`, id, k.kind, k.name, k.key)
		}
		return ws{id, acc}
	}
	spend := func(w ws, amount int64, cats ...string) string {
		// the splits of a transaction must add up at commit: the rows go in one transaction
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_transactions (workspace_id, type, amount_minor, currency, occurred_on, paid_by, created_by, account_id) VALUES ($1, 'expense', $2, 'VND', '2026-11-01', $3, $3, $4) RETURNING id::text`, w.id, amount, user, w.account).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for i, c := range cats {
			part := amount / int64(len(cats))
			if i == len(cats)-1 {
				part = amount - part*int64(len(cats)-1)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO finance_transaction_splits (transaction_id, workspace_id, transaction_type, category_id, amount_minor) VALUES ($1, $2, 'expense', $3, $4)`, id, w.id, c, part); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return id
	}

	a, b := mkws("A"), mkws("B")
	// workspace A: plain copies used in splits (one split transaction), a budget, a debt payment with interest and fee, habits
	spend(a, 100, copies[a.id]["food"])
	spend(a, 300, copies[a.id]["food"], copies[a.id]["transport"])
	spend(a, 70, copies[a.id]["fun"])
	mustExec(`INSERT INTO finance_budget_rules (workspace_id, category_id, amount_minor, effective_from, created_by) VALUES ($1, $2, 5000, '2026-11-01', $3)`, a.id, copies[a.id]["food"], user)
	debt := one(`INSERT INTO finance_debts (workspace_id, kind, counterparty, currency, principal_minor, opened_on, account_id, created_by) VALUES ($1, 'borrow', 'Bob', 'VND', 1000, '2026-10-01', $2, $3) RETURNING id::text`, a.id, a.account, user)
	mustExec(`INSERT INTO finance_debt_payments (workspace_id, debt_id, paid_on, account_id, principal_minor, interest_minor, fee_minor, interest_category_id, fee_category_id, created_by)
		VALUES ($1, $2, '2026-11-02', $3, 100, 10, 5, $4, $5, $6)`, a.id, debt, a.account, copies[a.id]["loan_interest"], copies[a.id]["loan_fee"], user)
	mustExec(`INSERT INTO finance_user_usage (workspace_id, user_id, kind, subject_id, use_count) VALUES ($1, $2, 'category', $3, 7)`, a.id, user, copies[a.id]["food"])
	// the user's own category is untouched
	own := one(`INSERT INTO finance_categories (workspace_id, kind, name) VALUES ($1, 'expense', 'Pets') RETURNING id::text`, a.id)
	spend(a, 40, own)
	// workspace B: an archived copy, a renamed copy, a copy with an icon, names per language on a copy
	mustExec(`UPDATE finance_categories SET archived_at = now() WHERE id = $1`, copies[b.id]["fun"])
	mustExec(`UPDATE finance_categories SET name = 'Groceries' WHERE id = $1`, copies[b.id]["food"])
	mustExec(`UPDATE finance_categories SET icon = 'house' WHERE id = $1`, copies[b.id]["home"])
	mustExec(`INSERT INTO finance_category_names (category_id, locale, name) VALUES ($1, 'vi', 'Hóa đơn nhà')`, copies[b.id]["bills"])
	spend(b, 900, copies[b.id]["food"])
	spend(b, 500, copies[b.id]["home"])
	spend(b, 60, copies[b.id]["bills"])
	spend(b, 25, copies[b.id]["fun"])

	// ---- what the reports show before: the amount per workspace and per category as the user knows it ----
	perCategory := func() map[string]string {
		rows, err := conn.Query(ctx, `SELECT sp.workspace_id::text || '/' || c.name, sum(sp.amount_minor)::text FROM finance_transaction_splits sp JOIN finance_categories c ON c.id = sp.category_id GROUP BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				t.Fatal(err)
			}
			out[k] = v
		}
		return out
	}
	before := perCategory()

	applyFiles(ctx, t, conn, migrationFiles(t, 72)[len(migrationFiles(t, 70)):]...)

	after := perCategory()
	for k, v := range before {
		if after[k] != v {
			t.Errorf("%s: %s before, %q after", k, v, after[k])
		}
	}
	if len(after) != len(before) {
		t.Errorf("%d groups before, %d after", len(before), len(after))
	}
	if n := one(`SELECT count(*) FROM finance_categories WHERE workspace_id IS NOT NULL AND system_key IS NOT NULL`); n != "0" {
		t.Errorf("%s copies are left", n)
	}
	shared := func(key string) string {
		return one(`SELECT id::text FROM finance_categories WHERE workspace_id IS NULL AND system_key = $1`, key)
	}
	// A: every reference points at the shared row
	if got := one(`SELECT count(*) FROM finance_transaction_splits WHERE workspace_id = $1 AND category_id = $2`, a.id, shared("food")); got != "2" {
		t.Errorf("A food splits: %s", got)
	}
	if got := one(`SELECT category_id::text FROM finance_budget_rules WHERE workspace_id = $1`, a.id); got != shared("food") {
		t.Errorf("A budget rule points at %s", got)
	}
	if got := one(`SELECT interest_category_id::text || '/' || fee_category_id::text FROM finance_debt_payments WHERE workspace_id = $1`, a.id); got != shared("loan_interest")+"/"+shared("loan_fee") {
		t.Errorf("A debt payment points at %s", got)
	}
	if got := one(`SELECT subject_id::text FROM finance_user_usage WHERE workspace_id = $1 AND kind = 'category'`, a.id); got != shared("food") {
		t.Errorf("A quick-add habit points at %s", got)
	}
	if got := one(`SELECT count(*) FROM finance_categories WHERE id = $1`, own); got != "1" {
		t.Error("the own category of the user is gone")
	}
	// B: the archived copy is a hidden shared category, the names went to the workspace
	if got := one(`SELECT count(*) FROM finance_workspace_hidden_categories WHERE workspace_id = $1 AND category_id = $2`, b.id, shared("fun")); got != "1" {
		t.Errorf("B did not keep 'fun' hidden: %s", got)
	}
	if got := one(`SELECT name FROM finance_category_names WHERE workspace_id = $1 AND category_id = $2 AND locale = 'vi'`, b.id, shared("bills")); got != "Hóa đơn nhà" {
		t.Errorf("B names: %q", got)
	}
	// B: the renamed copy and the one with an icon stay as categories of the workspace, with their ids and history
	for key, name := range map[string]string{"food": "Groceries", "home": "Home"} {
		id := copies[b.id][key]
		if got := one(`SELECT name || '/' || coalesce(system_key, '-') || '/' || workspace_id::text FROM finance_categories WHERE id = $1`, id); got != name+"/-/"+b.id {
			t.Errorf("B %s copy: %s", key, got)
		}
		if got := one(`SELECT count(*) FROM finance_transaction_splits WHERE category_id = $1`, id); got != "1" {
			t.Errorf("B %s copy lost its splits: %s", key, got)
		}
		// and the shared category it came from is hidden in B, so the user does not see it twice
		if got := one(`SELECT count(*) FROM finance_workspace_hidden_categories WHERE workspace_id = $1 AND category_id = $2`, b.id, shared(key)); got != "1" {
			t.Errorf("B did not hide the shared %s: %s", key, got)
		}
	}
	// the protected ones are never hidden by the migration
	if got := one(`SELECT count(*) FROM finance_workspace_hidden_categories h JOIN finance_categories c ON c.id = h.category_id WHERE c.protected`); got != "0" {
		t.Errorf("a protected category was hidden: %s", got)
	}
	// the database keeps the rule: a split of A cannot point at a category of B
	if _, err := conn.Exec(ctx, `UPDATE finance_transaction_splits SET category_id = $1 WHERE workspace_id = $2`, copies[b.id]["home"], a.id); err == nil {
		t.Error("a split of one workspace took a category of another")
	}
	// the migration is the only writer of the move: the guard of the budget rules is back on
	if _, err := conn.Exec(ctx, `UPDATE finance_budget_rules SET category_id = $1`, shared("bills")); err == nil || !strings.Contains(err.Error(), "budget rule") {
		t.Errorf("the budget rule guard is off: %v", err)
	}
}
