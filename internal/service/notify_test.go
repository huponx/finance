package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/huponx/finance/internal/notify"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/workspaceclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

// fakeSender records what finance asks courier to send. Like courier, it sends nothing for an idempotency key it saw.
type fakeSender struct {
	mu   sync.Mutex
	got  []notifyclient.Request
	seen map[string]bool
	err  error
}

func (f *fakeSender) Notify(_ context.Context, r notifyclient.Request) (notifyclient.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return notifyclient.Result{}, f.err
	}
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	if r.IdempotencyKey != "" {
		if f.seen[r.IdempotencyKey] {
			return notifyclient.Result{}, nil
		}
		f.seen[r.IdempotencyKey] = true
	}
	f.got = append(f.got, r)
	return notifyclient.Result{Queued: len(r.UserIDs)}, nil
}

func (f *fakeSender) take(typ string) []notifyclient.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out, rest []notifyclient.Request
	for _, r := range f.got {
		if typ == "" || r.EventType == typ {
			out = append(out, r)
		} else {
			rest = append(rest, r)
		}
	}
	f.got = rest
	return out
}

// notified makes the service of the environment send through a fake sender.
func (e *tenv) notified() (*fakeSender, *notify.Notifier) {
	e.t.Helper()
	fs := &fakeSender{}
	n := notify.New(e.st, fs, nil, notify.WithOrigin("https://money.test"), notify.WithClock(func() time.Time { return e.now }))
	e.svc = New(e.st, e.fake, WithNotifier(n))
	return fs, n
}

func (e *tenv) switches(ctx context.Context, ws string, n *financev1.NotificationSettings) {
	e.t.Helper()
	_, err := e.svc.UpdateSettings(ctx, &financev1.UpdateSettingsRequest{WorkspaceId: ws, Notifications: n})
	e.ok(err)
}

var allOn = &financev1.NotificationSettings{Budget: true, DebtDue: true, AccountAccess: true, MemberActivity: true}

func TestSettingsStoreAndRefuse(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	member, mctx := e.user("member")
	e.join(ws, member, workspaceclient.Member)

	got, err := e.svc.GetSettings(octx, &financev1.GetSettingsRequest{WorkspaceId: ws})
	e.ok(err)
	n := got.Settings.Notifications
	if !n.Budget || !n.DebtDue || !n.AccountAccess || n.MemberActivity {
		t.Fatalf("defaults %+v", n)
	}
	e.switches(octx, ws, allOn)
	up, err := e.svc.UpdateSettings(octx, &financev1.UpdateSettingsRequest{WorkspaceId: ws, Notifications: &financev1.NotificationSettings{Budget: true}})
	e.ok(err)
	if n := up.Settings.Notifications; !n.Budget || n.DebtDue || n.AccountAccess || n.MemberActivity {
		t.Errorf("stored %+v", n)
	}
	// the currency is untouched when absent, the switches when absent
	if up.Settings.Currency != "VND" {
		t.Errorf("currency %q", up.Settings.Currency)
	}
	up, err = e.svc.UpdateSettings(octx, &financev1.UpdateSettingsRequest{WorkspaceId: ws, Currency: "USD"})
	e.ok(err)
	if !up.Settings.Notifications.Budget || up.Settings.Currency != "USD" {
		t.Errorf("after currency %+v", up.Settings)
	}
	_, err = e.svc.UpdateSettings(mctx, &financev1.UpdateSettingsRequest{WorkspaceId: ws, Notifications: allOn})
	e.want(err, codes.PermissionDenied, "a plain member changes the switches")
	// a member reads them
	g, err := e.svc.GetSettings(mctx, &financev1.GetSettingsRequest{WorkspaceId: ws})
	e.ok(err)
	if !g.Settings.Notifications.Budget {
		t.Error("a member does not read the switches")
	}
}

func TestBudgetAlerts(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	fs, n := e.notified()
	food := e.cat(ws, "Food")
	acc := e.account(ctx, ws, "Cash", cash, 100_000_000)
	_, err := e.svc.SetWorkspaceBudget(ctx, &financev1.SetWorkspaceBudgetRequest{WorkspaceId: ws, AmountMinor: 10_000_000, EffectiveFrom: "2026-11"})
	e.ok(err)
	_, err = e.svc.SetCategoryBudget(ctx, &financev1.SetCategoryBudgetRequest{WorkspaceId: ws, CategoryId: food, AmountMinor: 4_000_000, EffectiveFrom: "2026-11"})
	e.ok(err)
	spend := func(amount int64) { e.expense(ctx, ws, acc.Id, amount, food); n.Wait() }
	count := func(typ string) int { return len(fs.take(typ)) }

	spend(1_000_000) // 10 % of the workspace, 25 % of food
	if c := count(""); c != 0 {
		t.Fatalf("below 80 %%: %d sent", c)
	}
	spend(2_300_000) // 33 % of the workspace, 82.5 % of food: the food warning only
	got := fs.take("")
	if len(got) != 1 || got[0].EventType != notify.TypeBudgetWarning || got[0].Data["scope"] != "Food" || got[0].Data["percent"] != "82" ||
		len(got[0].UserIDs) != 1 || got[0].UserIDs[0] != u || got[0].Data["link"] != "https://money.test/w/"+ws+"/budgets" {
		t.Fatalf("food warning: %+v", got)
	}
	spend(100_000) // still between 80 and 100 %: nothing again
	if c := count(""); c != 0 {
		t.Fatalf("again: %d sent", c)
	}
	spend(1_000_000) // food 4.4m of 4m: exceeded; the workspace is at 44 %
	got = fs.take("")
	if len(got) != 1 || got[0].EventType != notify.TypeBudgetExceeded || got[0].Data["scope"] != "Food" {
		t.Fatalf("food exceeded: %+v", got)
	}
	spend(10_000)
	if c := count(""); c != 0 {
		t.Fatalf("after exceeded: %d sent", c)
	}
	// the workspace total: 4.41m -> 8.5m is 85 %; the workspace warning has no scope
	spend(4_100_000)
	got = fs.take(notify.TypeBudgetWarning)
	if len(got) != 1 || got[0].Data["scope"] != "" || got[0].Data["percent"] != "85" {
		t.Fatalf("workspace warning: %+v", got)
	}
	fs.take("")
	// a new amount of the budget can alert again
	_, err = e.svc.SetCategoryBudget(ctx, &financev1.SetCategoryBudgetRequest{WorkspaceId: ws, CategoryId: food, AmountMinor: 5_000_000, EffectiveFrom: "2026-11"})
	e.ok(err)
	spend(10_000) // food 8.52m of 5m: exceeded for the new amount
	got = fs.take(notify.TypeBudgetExceeded)
	if len(got) < 1 || got[0].Data["budget"] != "5,000,000 VND" {
		t.Fatalf("changed amount: %+v", got)
	}
}

func TestBudgetSwitchOffPastMonthAndNoNotifier(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	fs, n := e.notified()
	food := e.cat(ws, "Food")
	acc := e.account(ctx, ws, "Cash", cash, 100_000_000)
	_, err := e.svc.SetCategoryBudget(ctx, &financev1.SetCategoryBudgetRequest{WorkspaceId: ws, CategoryId: food, AmountMinor: 1_000_000, EffectiveFrom: "2026-11"})
	e.ok(err)

	e.switches(ctx, ws, &financev1.NotificationSettings{DebtDue: true, AccountAccess: true})
	e.expense(ctx, ws, acc.Id, 2_000_000, food)
	n.Wait()
	if got := fs.take(""); len(got) != 0 {
		t.Fatalf("switch off: %+v", got)
	}
	// an expense of a past month when the current one is under the threshold sends nothing
	e.switches(ctx, ws, allOn)
	other := e.cat(ws, "Transport")
	e.txn(ctx, ws, spend, acc.Id, 50_000, other, func(r *financev1.CreateTransactionRequest) { r.OccurredOn = "2026-09-10" })
	n.Wait()
	// food is above 100 % from before and now on: the next write after turning the switch on alerts, once
	got := fs.take("")
	if len(got) != 1 || got[0].EventType != notify.TypeBudgetExceeded {
		t.Fatalf("after turning on: %+v", got)
	}
	e.txn(ctx, ws, spend, acc.Id, 50_000, other, func(r *financev1.CreateTransactionRequest) { r.OccurredOn = "2026-09-11" })
	n.Wait()
	if got := fs.take(""); len(got) != 0 {
		t.Fatalf("past month: %+v", got)
	}

	// no notifier: the writes are as before
	e.svc = New(e.st, e.fake)
	e.expense(ctx, ws, acc.Id, 10_000, food)
}

func TestBudgetFailedSendDoesNotFailTheWrite(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	fs, n := e.notified()
	fs.err = errors.New("courier is down")
	food := e.cat(ws, "Food")
	acc := e.account(ctx, ws, "Cash", cash, 10_000_000)
	_, err := e.svc.SetCategoryBudget(ctx, &financev1.SetCategoryBudgetRequest{WorkspaceId: ws, CategoryId: food, AmountMinor: 1_000_000, EffectiveFrom: "2026-11"})
	e.ok(err)
	e.expense(ctx, ws, acc.Id, 2_000_000, food) // e.ok inside: the write succeeds
	n.Wait()
}

func TestDebtDueStates(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	other, _ := e.user("other")
	e.join(ws, other, workspaceclient.Member)
	fs, n := e.notified()
	pub := e.account(octx, ws, "Shared", bank, 50_000_000, shared)
	priv := e.account(octx, ws, "Mine", bank, 50_000_000)
	mk := func(acc, due string) *financev1.Debt {
		r, err := e.svc.CreateDebt(octx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: lend, Counterparty: "Nam", PrincipalMinor: 1_000_000,
			AccountId: acc, OpenedOn: "2026-11-01", DueOn: due})
		e.ok(err)
		return r.Debt
	}
	soon := mk(pub.Id, "2026-11-17") // in 2 days
	mk(pub.Id, "2026-12-30")         // far
	mine := mk(priv.Id, "2026-11-16")
	fs.take("")
	run := func() []notifyclient.Request {
		e.ok(n.DebtDue(context.Background()))
		return fs.take(notify.TypeDebtDue)
	}
	got := run()
	if len(got) != 2 {
		t.Fatalf("first run: %+v", got)
	}
	for _, r := range got {
		switch r.Data["link"] {
		case "https://money.test/w/" + ws + "/debts/" + soon.Id:
			if r.Data["state"] != "soon" || len(r.UserIDs) != 2 || r.Data["amount"] != "1,000,000 VND" || r.Data["due_on"] != "2026-11-17" || r.Data["kind"] != "lend" {
				t.Errorf("soon: %+v", r)
			}
		case "https://money.test/w/" + ws + "/debts/" + mine.Id:
			if len(r.UserIDs) != 1 || r.UserIDs[0] != owner {
				t.Errorf("a debt of a private account goes to its owner only: %+v", r.UserIDs)
			}
		default:
			t.Errorf("unexpected %+v", r)
		}
	}
	if got := run(); len(got) != 0 {
		t.Fatalf("second run: %+v", got)
	}
	// the day comes: today, once
	e.now = time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	got = run()
	states := map[string]string{}
	for _, r := range got {
		states[r.Data["link"]] = r.Data["state"]
	}
	if len(got) != 2 || states["https://money.test/w/"+ws+"/debts/"+soon.Id] != "today" || states["https://money.test/w/"+ws+"/debts/"+mine.Id] != "overdue" {
		t.Fatalf("17th: %+v", states)
	}
	// two runs at once send once
	e.now = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = n.DebtDue(context.Background()) }()
	}
	wg.Wait()
	got = fs.take(notify.TypeDebtDue)
	if len(got) != 1 || got[0].Data["state"] != "overdue" {
		t.Fatalf("18th with two runs: %+v", got)
	}
	// a paid debt and a voided one send nothing
	e.now = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	_, err := e.pay(octx, ws, soon.Id, pub.Id, 1_000_000, 0, 0)
	e.ok(err)
	_, err = e.svc.VoidDebt(octx, &financev1.VoidDebtRequest{WorkspaceId: ws, DebtId: mine.Id})
	e.ok(err)
	if got := run(); len(got) != 0 {
		t.Fatalf("paid and voided: %+v", got)
	}
	// the switch off: nothing, even for a new overdue debt
	mk(pub.Id, "2026-11-20")
	e.switches(octx, ws, &financev1.NotificationSettings{Budget: true, AccountAccess: true})
	if got := run(); len(got) != 0 {
		t.Fatalf("switch off: %+v", got)
	}
}

func TestAccountAccessNotifiesTheChangedUsers(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	a, _ := e.user("a")
	b, _ := e.user("b")
	c, _ := e.user("c")
	for _, u := range []string{a, b, c} {
		e.join(ws, u, workspaceclient.Member)
	}
	fs, n := e.notified()
	acc := e.account(octx, ws, "Private", bank, 1_000_000)
	set := func(version int64, grants ...*financev1.AccessGrant) *financev1.Account {
		r, err := e.svc.SetAccountAccess(octx, &financev1.SetAccountAccessRequest{WorkspaceId: ws, AccountId: acc.Id, ExpectedVersion: version,
			Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED, Grants: grants})
		e.ok(err)
		n.Wait()
		return r.Account
	}
	view := func(u string) *financev1.AccessGrant {
		return &financev1.AccessGrant{UserId: u, Level: financev1.AccessLevel_ACCESS_LEVEL_VIEW}
	}
	write := func(u string) *financev1.AccessGrant {
		return &financev1.AccessGrant{UserId: u, Level: financev1.AccessLevel_ACCESS_LEVEL_WRITE}
	}
	levels := func() map[string]string {
		out := map[string]string{}
		for _, r := range fs.take(notify.TypeAccountAccess) {
			if len(r.UserIDs) != 1 {
				t.Fatalf("one user each: %+v", r)
			}
			out[r.UserIDs[0]] = r.Data["level"]
			if r.Data["account"] != "Private" || r.Data["by"] != "owner" {
				t.Errorf("data %+v", r.Data)
			}
		}
		return out
	}
	acc = set(acc.Version, view(a), write(b))
	if got := levels(); len(got) != 2 || got[a] != "view" || got[b] != "write" {
		t.Fatalf("added: %+v", got)
	}
	// a unchanged, b changed to view, c added; nobody is told about a
	acc = set(acc.Version, view(a), view(b), view(c))
	if got := levels(); len(got) != 2 || got[b] != "view" || got[c] != "view" {
		t.Fatalf("changed: %+v", got)
	}
	// c removed
	acc = set(acc.Version, view(a), view(b))
	if got := levels(); len(got) != 1 || got[c] != "none" {
		t.Fatalf("removed: %+v", got)
	}
	// the account becomes shared: the grants vanish but everybody has access: no "none"
	r, err := e.svc.SetAccountAccess(octx, &financev1.SetAccountAccessRequest{WorkspaceId: ws, AccountId: acc.Id, ExpectedVersion: acc.Version,
		Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED})
	e.ok(err)
	n.Wait()
	_ = r
	if got := levels(); len(got) != 0 {
		t.Fatalf("shared: %+v", got)
	}
	// the switch off
	e.switches(octx, ws, &financev1.NotificationSettings{Budget: true, DebtDue: true})
	priv := e.account(octx, ws, "Two", bank, 1)
	_, err = e.svc.SetAccountAccess(octx, &financev1.SetAccountAccessRequest{WorkspaceId: ws, AccountId: priv.Id, ExpectedVersion: priv.Version,
		Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED, Grants: []*financev1.AccessGrant{view(a)}})
	e.ok(err)
	n.Wait()
	if got := levels(); len(got) != 0 {
		t.Fatalf("switch off: %+v", got)
	}
}

func TestMemberActivity(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	other, _ := e.user("other")
	e.join(ws, other, workspaceclient.Member)
	third, _ := e.user("third")
	e.join(ws, third, workspaceclient.Member)
	fs, n := e.notified()
	pub := e.account(octx, ws, "Shared", cash, 10_000_000, shared)
	priv := e.account(octx, ws, "Mine", cash, 10_000_000)
	pub2 := e.account(octx, ws, "Shared 2", cash, 0, shared)
	food := e.cat(ws, "Food")
	act := func() []notifyclient.Request { n.Wait(); return fs.take(notify.TypeMemberActivity) }

	// default off
	e.expense(octx, ws, pub.Id, 50_000, food)
	if got := act(); len(got) != 0 {
		t.Fatalf("default off: %+v", got)
	}
	e.switches(octx, ws, allOn)
	e.expense(octx, ws, pub.Id, 50_000, food)
	got := act()
	if len(got) != 1 || len(got[0].UserIDs) != 3 || got[0].Data["actor"] != "owner" || got[0].Data["kind"] != "expense" || got[0].Data["amount"] != "50,000 VND" || got[0].Data["account"] != "Shared" || got[0].Data["line"] != "" {
		t.Fatalf("shared expense: %+v", got)
	}
	hasActor := false
	for _, u := range got[0].UserIDs {
		hasActor = hasActor || u == owner
	}
	if !hasActor {
		t.Error("the actor is not told about their own transaction")
	}
	// a private account never leaks
	e.expense(octx, ws, priv.Id, 50_000, food)
	if got := act(); len(got) != 0 {
		t.Fatalf("private: %+v", got)
	}
	// a transfer between two shared accounts yes, one that touches a private one no
	e.transfer(octx, ws, pub.Id, pub2.Id, 1_000, nil)
	got = act()
	if len(got) != 1 || got[0].Data["kind"] != "transfer" || got[0].Data["amount"] != "1,000 VND" || got[0].Data["account"] != "Shared" || got[0].Data["to_account"] != "Shared 2" {
		t.Fatalf("shared transfer: %+v", got)
	}
	e.transfer(octx, ws, pub.Id, priv.Id, 1_000, nil)
	if got := act(); len(got) != 0 {
		t.Fatalf("transfer to a private account: %+v", got)
	}
	// a personal workspace has nobody to tell
	p, pctx := e.user("p")
	pws := e.personal(p)
	e.notified()
	fs2, _ := e.notified()
	pacc := e.account(pctx, pws, "Cash", cash, 1_000)
	e.expense(pctx, pws, pacc.Id, 10, e.cat(pws, "Food"))
	if len(fs2.take("")) != 0 {
		t.Error("personal workspace notified")
	}
}
