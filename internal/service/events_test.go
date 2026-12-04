package service

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/huponx/gocommon/realtime"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// A write RPC publishes through withWorkspaceWrite (or by hand, for the move between two workspaces). The read RPCs
// do not. This fails when a write RPC is added with plain withWorkspace.
func TestEveryWriteRPCPublishes(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "service.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	rpcs := map[string]bool{}
	for _, m := range financev1.FinanceService_ServiceDesc.Methods {
		rpcs[m.MethodName] = true
	}
	for _, s := range financev1.FinanceService_ServiceDesc.Streams {
		rpcs[s.StreamName] = true
	}
	seen := 0
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || !rpcs[fn.Name.Name] {
			continue
		}
		seen++
		name := fn.Name.Name
		var plain, write, publish bool
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				switch id := c.Fun.(type) {
				case *ast.Ident:
					plain = plain || id.Name == "withWorkspace"
					write = write || id.Name == "withWorkspaceWrite"
				case *ast.SelectorExpr:
					publish = publish || id.Sel.Name == "publish"
				}
			}
			return true
		})
		// the system categories belong to no workspace: an administrator keeps them (finance:system:write), nothing to publish to
		if strings.Contains(name, "SystemCategor") {
			continue
		}
		isRead := strings.HasPrefix(name, "List") || strings.HasPrefix(name, "Get") || name == "PreviewAccountMove" || name == "PreviewDebtSchedule" || name == "PreviewInstallmentSettlement" || name == "StreamEvents"
		switch {
		case isRead && (write || publish):
			t.Errorf("%s is a read RPC and must not publish", name)
		case !isRead && !write && !publish:
			t.Errorf("%s is a write RPC and does not publish (use withWorkspaceWrite)", name)
		case !isRead && plain:
			t.Errorf("%s is a write RPC and uses withWorkspace", name)
		}
	}
	if seen != len(rpcs) {
		t.Errorf("service.go implements %d of the %d RPCs", seen, len(rpcs))
	}
}

func testBus(t *testing.T) *realtime.Bus {
	t.Helper()
	url := os.Getenv("FINANCE_TEST_REDIS_URL")
	if url == "" {
		t.Skip("FINANCE_TEST_REDIS_URL is not set")
	}
	b, err := realtime.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func (e *tenv) listen(ctx context.Context, bus *realtime.Bus, ws string) <-chan event {
	e.t.Helper()
	ch, err := realtime.Subscribe[event](ctx, bus, topic(ws))
	e.ok(err)
	return ch
}

func expectEntity(t *testing.T, ch <-chan event, want string) {
	t.Helper()
	select {
	case ev := <-ch:
		if ev.Entity != want {
			t.Fatalf("entity %q, want %q", ev.Entity, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no %q event", want)
	}
}

func expectNone(t *testing.T, ch <-chan event) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("unexpected event %+v", ev)
	case <-time.After(250 * time.Millisecond):
	}
}

func TestWritesReachTheWorkspaceOnly(t *testing.T) {
	bus := testBus(t)
	e := newEnv(t)
	e.svc = New(e.st, e.fake, WithBus(bus))
	u, ctx := e.user("a")
	ws := e.personal(u)
	other := e.family(u)
	e.ok(e.st.EnsureWorkspace(context.Background(), ws))
	e.ok(e.st.EnsureWorkspace(context.Background(), other))
	lctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mine := e.listen(lctx, bus, ws)
	theirs := e.listen(lctx, bus, other)

	acc := e.account(ctx, ws, "Bank", bank, 1_000)
	expectEntity(t, mine, EntityAccounts)
	cat := e.cat(ws, "Food")
	e.expense(ctx, ws, acc.Id, 100, cat)
	expectEntity(t, mine, EntityLedger)
	e.moveCat(ctx, ws, "Pets", "paw", expenseKind, nil)
	expectEntity(t, mine, EntityCategories)
	_, err := e.svc.SetWorkspaceBudget(ctx, &financev1.SetWorkspaceBudgetRequest{WorkspaceId: ws, AmountMinor: 5_000, EffectiveFrom: e.now.Format("2006-01")})
	e.ok(err)
	expectEntity(t, mine, EntityBudgets)
	_, err = e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: financev1.DebtKind_DEBT_KIND_BORROW,
		Counterparty: "Bob", PrincipalMinor: 100, AccountId: acc.Id, OpenedOn: e.now.Format("2006-01-02")})
	e.ok(err)
	expectEntity(t, mine, EntityDebts)
	_, err = e.svc.UpdateSettings(ctx, &financev1.UpdateSettingsRequest{WorkspaceId: ws, Currency: "VND"})
	e.ok(err)
	expectEntity(t, mine, EntitySettings)

	// reads publish nothing; a failed write publishes nothing
	_, err = e.svc.ListAccounts(ctx, &financev1.ListAccountsRequest{WorkspaceId: ws})
	e.ok(err)
	_, err = e.svc.GetDashboard(ctx, &financev1.GetDashboardRequest{WorkspaceId: ws, Month: e.now.Format("2006-01")})
	e.ok(err)
	_, err = e.svc.DeleteAccount(ctx, &financev1.DeleteAccountRequest{WorkspaceId: ws, AccountId: "00000000-0000-0000-0000-000000000000"})
	if err == nil {
		t.Fatal("deleting a missing account should fail")
	}
	expectNone(t, mine)
	expectNone(t, theirs)
}

func TestMoveAccountsReachesBothWorkspaces(t *testing.T) {
	bus := testBus(t)
	e := newEnv(t)
	e.svc = New(e.st, e.fake, WithBus(bus))
	u, ctx := e.user("a")
	pw := e.personal(u)
	fw := e.family(u)
	e.ok(e.st.EnsureWorkspace(context.Background(), pw))
	e.ok(e.st.EnsureWorkspace(context.Background(), fw))
	a := e.account(ctx, pw, "Bank", bank, 1_000)
	lctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := e.listen(lctx, bus, pw)
	tgt := e.listen(lctx, bus, fw)
	_, err := e.move(ctx, pw, fw, financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED, a.Id)
	e.ok(err)
	expectEntity(t, src, EntityAccounts)
	expectEntity(t, tgt, EntityAccounts)
}

type fakeStream struct {
	grpc.ServerStream
	ctx  context.Context
	sent chan *financev1.StreamEventsResponse
}

func (f *fakeStream) Context() context.Context { return f.ctx }
func (f *fakeStream) Send(m *financev1.StreamEventsResponse) error {
	f.sent <- m
	return nil
}

func TestStreamEvents(t *testing.T) {
	bus := testBus(t)
	e := newEnv(t)
	e.svc = New(e.st, e.fake, WithBus(bus))
	u, ctx := e.user("a")
	ws := e.personal(u)
	stranger, sctx := e.user("b")
	_ = stranger

	// a non-member gets NOT_FOUND
	st := &fakeStream{ctx: sctx, sent: make(chan *financev1.StreamEventsResponse, 8)}
	e.want(e.svc.StreamEvents(&financev1.StreamEventsRequest{WorkspaceId: ws}, st), codes.NotFound, "non-member")

	cctx, cancel := context.WithCancel(ctx)
	st = &fakeStream{ctx: cctx, sent: make(chan *financev1.StreamEventsResponse, 8)}
	done := make(chan error, 1)
	go func() { done <- e.svc.StreamEvents(&financev1.StreamEventsRequest{WorkspaceId: ws}, st) }()
	select {
	case m := <-st.sent:
		if !m.Ready {
			t.Fatalf("first message %+v, want ready", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no ready message")
	}
	e.account(ctx, ws, "Bank", bank, 10)
	select {
	case m := <-st.sent:
		if m.Entity != EntityAccounts {
			t.Fatalf("message %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no event")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not end")
	}
}

func TestStreamEventsWithoutBus(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	st := &fakeStream{ctx: ctx, sent: make(chan *financev1.StreamEventsResponse, 1)}
	err := e.svc.StreamEvents(&financev1.StreamEventsRequest{WorkspaceId: ws}, st)
	e.want(err, codes.Unavailable, "no bus")
	if !strings.Contains(err.Error(), "unavailable") {
		t.Errorf("error %v", err)
	}
}
