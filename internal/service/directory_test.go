package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/huponx/gocommon/identityclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

// The members of a workspace are not in this database: the access rules take them as a uuid[] from the workspace
// directory. A member sees what the rules give them, a stranger nothing, a member who left takes their private
// accounts and their grants with them, and a directory that fails fails the call instead of opening anything.
func TestAccessFollowsTheDirectoryMembers(t *testing.T) {
	f := newFamily(t)
	rest := f.account(f.mc, f.ws, "Joint", bank, 500, func(r *financev1.CreateAccountRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED
		r.Grants = []*financev1.AccessGrant{{UserId: f.mem2, Level: financev1.AccessLevel_ACCESS_LEVEL_VIEW}}
	})
	access := func() []string {
		r, err := f.svc.ListAccountAccess(f.mc, &financev1.ListAccountAccessRequest{WorkspaceId: f.ws, AccountId: rest.Id})
		f.ok(err)
		var ids []string
		for _, g := range r.Grants {
			ids = append(ids, g.UserId)
		}
		return ids
	}
	if got := access(); len(got) != 1 || got[0] != f.mem2 {
		t.Fatalf("grants %v, want the one of the member", got)
	}
	// a stranger (not in the directory) is refused before any SQL
	stranger, sctx := f.user("stranger")
	_, err := f.svc.ListAccounts(sctx, &financev1.ListAccountsRequest{WorkspaceId: f.ws})
	f.want(err, codes.NotFound, "a stranger")
	// the grantee leaves: the grant is not listed any more, the account is not visible to them
	f.leave(f.ws, f.mem2)
	if got := access(); len(got) != 0 {
		t.Errorf("grants %v after the grantee left, want none", got)
	}
	_, err = f.svc.ListAccounts(f.m2c, &financev1.ListAccountsRequest{WorkspaceId: f.ws})
	f.want(err, codes.NotFound, "a member who left")
	// the owner leaves: the restricted account is hidden from the workspace
	f.leave(f.ws, f.member)
	if f.canList(f.oc, rest.Id) || f.canList(f.ac, rest.Id) {
		t.Error("the account of a member who left is still visible")
	}
	_ = stranger
	// the directory is down: the call fails, it does not guess
	f.dir.Err = errors.New("workspace service down")
	_, err = f.svc.ListAccounts(f.oc, &financev1.ListAccountsRequest{WorkspaceId: f.ws})
	if err == nil {
		t.Error("a list without the members succeeded")
	}
	f.dir.Err = nil
	f.ok(func() error {
		_, err := f.svc.ListAccounts(f.oc, &financev1.ListAccountsRequest{WorkspaceId: f.ws})
		return err
	}())
}

// financeWorkspaceTables lists the finance tables that have a workspace_id column, from the schema.
func (e *tenv) workspaceTables() []string {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT table_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND column_name = 'workspace_id' AND table_name LIKE 'finance\_%' ORDER BY 1`)
	e.ok(err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		e.ok(rows.Scan(&n))
		out = append(out, n)
	}
	e.ok(rows.Err())
	if len(out) < 20 {
		e.t.Fatalf("only %d finance tables with a workspace_id: %v", len(out), out)
	}
	return out
}

// ResetWorkspaceData with remove: nothing is left in any table with a workspace_id (the settings included, nothing is
// recreated), another workspace is not touched, the system categories stay, and a second call succeeds.
func TestRemoveWorkspaceLeavesNothing(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	u2, ctx2 := e.user("b")
	other := e.personal(u2)
	e.seed(ctx, ws)
	e.seed(ctx2, other)
	tables := e.workspaceTables()
	kept := map[string]int{}
	for _, tb := range tables {
		kept[tb] = e.rows(tb, other)
	}
	var system int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_categories WHERE workspace_id IS NULL`).Scan(&system))

	for i := 0; i < 2; i++ {
		if _, err := e.svc.ResetWorkspaceData(context.Background(), &financev1.ResetWorkspaceDataRequest{WorkspaceId: ws, Remove: true}); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	for _, tb := range tables {
		if n := e.rows(tb, ws); n != 0 {
			t.Errorf("%s: %d rows left", tb, n)
		}
		if n := e.rows(tb, other); n != kept[tb] {
			t.Errorf("%s of another workspace: %d rows, want %d", tb, n, kept[tb])
		}
	}
	var after int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_categories WHERE workspace_id IS NULL`).Scan(&after))
	if after != system {
		t.Errorf("system categories: %d, want %d", after, system)
	}
	// the account access of the removed workspace goes with its accounts
	var orphans int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM finance_account_access g WHERE NOT EXISTS (SELECT 1 FROM finance_accounts a WHERE a.id = g.account_id))
		+ (SELECT count(*) FROM finance_savings_goal_access g WHERE NOT EXISTS (SELECT 1 FROM finance_savings_goals a WHERE a.id = g.goal_id))`).Scan(&orphans))
	if orphans != 0 {
		t.Errorf("%d grants left without their account or goal", orphans)
	}
	e.reconcile(other)
}

// A page that is still open after its workspace was deleted keeps passing the (cached) membership check for a few
// seconds. It must not bring back the settings that the removal deleted: the workspace service no longer knows the id.
func TestStaleMemberOfADeletedWorkspaceDoesNotRecreateSettings(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	e.seed(ctx, ws)
	if _, err := e.svc.ResetWorkspaceData(context.Background(), &financev1.ResetWorkspaceDataRequest{WorkspaceId: ws, Remove: true}); err != nil {
		t.Fatal(err)
	}
	e.dir.DeleteWorkspace(ws) // the workspace service deletes the row after the fan-out
	// the caller still looks like a member to the cache of memberships
	if _, err := e.svc.GetSettings(ctx, &financev1.GetSettingsRequest{WorkspaceId: ws}); err == nil {
		t.Fatal("a deleted workspace must not be served")
	}
	if n := e.rows("finance_settings", ws); n != 0 {
		t.Errorf("%d settings rows were brought back", n)
	}
}

// The clean-up of a deleted account: what is owned or granted to the user is detached or removed, the history stays,
// the user is marked purged, and users that are not deleted are not touched.
func TestPurgeDeletedUser(t *testing.T) {
	f := newFamily(t)
	food := f.cat(f.ws, "Food")
	rest := f.account(f.mc, f.ws, "Joint", bank, 500, func(r *financev1.CreateAccountRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED
		r.Grants = []*financev1.AccessGrant{{UserId: f.mem2, Level: financev1.AccessLevel_ACCESS_LEVEL_WRITE}}
	})
	mine := f.account(f.m2c, f.ws, "Mine", cash, 100)
	f.expense(f.m2c, f.ws, mine.Id, 10, food)
	f.expense(f.m2c, f.ws, rest.Id, 5, food) // a use of the account by the grantee: quick-add habits and a payer
	p := fakePurger()
	p.Delete(f.mem2, time.Now())
	n, err := f.st.PurgeDeletedUsers(context.Background(), p, 10)
	f.ok(err)
	if n != 1 || !p.Marked("finance", f.mem2) || p.Marked("finance", f.member) {
		t.Fatalf("purged %d, marked mem2 %v member %v", n, p.Marked("finance", f.mem2), p.Marked("finance", f.member))
	}
	count := func(q string, args ...any) int {
		var c int
		f.ok(f.pool.QueryRow(context.Background(), q, args...).Scan(&c))
		return c
	}
	if c := count(`SELECT count(*) FROM finance_accounts WHERE id = $1::uuid AND owner_user_id IS NULL AND archived_at IS NOT NULL`, mine.Id); c != 1 {
		t.Error("the private account of the deleted user keeps its owner or is not archived")
	}
	if c := count(`SELECT count(*) FROM finance_account_access WHERE user_id = $1`, f.mem2); c != 0 {
		t.Errorf("%d grants of the deleted user left", c)
	}
	if c := count(`SELECT count(*) FROM finance_user_usage WHERE user_id = $1 OR subject_id = $1`, f.mem2); c != 0 {
		t.Errorf("%d usage rows of the deleted user left", c)
	}
	if c := count(`SELECT count(*) FROM finance_ledger_entries WHERE posted_by = $1`, f.mem2); c == 0 {
		t.Error("the history (posted_by) was deleted")
	}
	if c := count(`SELECT count(*) FROM finance_accounts WHERE id = $1::uuid AND owner_user_id = $2`, rest.Id, f.member); c != 1 {
		t.Error("the account of another user was touched")
	}
	// a second run has nothing to do
	if n, err := f.st.PurgeDeletedUsers(context.Background(), p, 10); err != nil || n != 0 {
		t.Errorf("second run: %d %v", n, err)
	}
}

func fakePurger() *identityclient.FakePurger { return identityclient.NewFakePurger() }
