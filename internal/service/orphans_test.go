package service

import (
	"context"
	"errors"
	"sort"
	"testing"
)

func contains(list []string, id string) bool {
	for _, x := range list {
		if x == id {
			return true
		}
	}
	return false
}

// The sweep removes what finance holds for a workspace the workspace service no longer knows, from every table, and
// leaves the workspaces it knows alone.
func TestSweepOrphansRemovesTheDataOfUnknownWorkspaces(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	gone := e.personal(u)
	u2, ctx2 := e.user("b")
	kept := e.personal(u2)
	e.seed(ctx, gone)
	e.seed(ctx2, kept)
	tables := e.workspaceTables()
	before := map[string]int{}
	for _, tb := range tables {
		before[tb] = e.rows(tb, kept)
	}
	// the settings row is gone too: the workspace is only found through the other tables
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM finance_settings WHERE workspace_id = $1`, gone); err != nil {
		t.Fatal(err)
	}
	e.dir.DeleteWorkspace(gone)

	checked, removed, err := e.svc.SweepOrphans(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(removed, gone) || contains(removed, kept) || checked < 2 {
		t.Fatalf("checked %d, removed %v (gone %s, kept %s)", checked, removed, gone, kept)
	}
	for _, tb := range tables {
		if n := e.rows(tb, gone); n != 0 {
			t.Errorf("%s: %d rows of the deleted workspace left", tb, n)
		}
		if n := e.rows(tb, kept); n != before[tb] {
			t.Errorf("%s of a workspace that exists: %d rows, want %d", tb, n, before[tb])
		}
	}
	// the next run has nothing to remove
	if _, removed, err = e.svc.SweepOrphans(context.Background(), 0); err != nil || contains(removed, gone) || contains(removed, kept) {
		t.Fatalf("second run: %v %v", removed, err)
	}
	e.reconcile(kept)
}

// When the workspace service cannot be asked, nothing is removed.
func TestSweepOrphansRemovesNothingWhenTheDirectoryFails(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	e.seed(ctx, ws)
	e.dir.DeleteWorkspace(ws) // it looks gone, but the answer is an error
	e.dir.Err = errors.New("workspace service down")
	defer func() { e.dir.Err = nil }()
	if _, removed, err := e.svc.SweepOrphans(context.Background(), 0); err == nil || len(removed) != 0 {
		t.Fatalf("removed %v, err %v", removed, err)
	}
	e.dir.Err = nil
	if n := e.rows("finance_accounts", ws); n == 0 {
		t.Fatal("the data was removed")
	}
}

// WorkspaceIDs finds a workspace through any table (here only an account, no settings), in ascending order, with paging.
func TestWorkspaceIDsCoversEveryTableAndPages(t *testing.T) {
	e := newEnv(t)
	var ids []string
	for _, n := range []string{"a", "b", "c"} {
		u, ctx := e.user(n)
		ws := e.personal(u)
		e.account(ctx, ws, "Cash", cash, 1000)
		if _, err := e.pool.Exec(context.Background(), `DELETE FROM finance_settings WHERE workspace_id = $1`, ws); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ws)
	}
	sort.Strings(ids)
	all, err := e.st.WorkspaceIDs(context.Background(), "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !sort.StringsAreSorted(all) {
		t.Fatalf("not ascending: %v", all)
	}
	for _, id := range ids {
		if !contains(all, id) {
			t.Fatalf("%s (rows only in finance_accounts) is not listed", id)
		}
	}
	// paging: two at a time, following the last id, finds the same ids without repeating one
	seen := map[string]bool{}
	after := ""
	for {
		page, err := e.st.WorkspaceIDs(context.Background(), after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, id := range page {
			if seen[id] {
				t.Fatalf("%s listed twice", id)
			}
			seen[id] = true
		}
		after = page[len(page)-1]
	}
	if len(seen) != len(all) {
		t.Fatalf("paged %d ids, whole list has %d", len(seen), len(all))
	}
}
