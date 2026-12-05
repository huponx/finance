package service

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/finance/internal/store"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/authn"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/workspaceclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
)

// These tests need a database migrated to V94 or later: FINANCE_TEST_POSTGRES_URL. Users and workspaces are not in this
// database (identity and workspace own them): the tests make them in fakes (identityclient.Fake, workspaceclient.Fake
// for the caller and workspaceclient.FakeDirectory for the member lists) and delete the finance rows of every workspace
// they made when they end.

type tenv struct {
	t    *testing.T
	pool *pgxpool.Pool
	st   *store.Store
	svc  *Service
	fake *workspaceclient.Fake
	dir  *workspaceclient.FakeDirectory
	ids  *identityclient.Fake
	// workspaces are the ones the test made, cleaned up at the end
	workspaces []string
	pfx        string
	now        time.Time
}

func newEnv(t *testing.T) *tenv {
	t.Helper()
	url := os.Getenv("FINANCE_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("FINANCE_TEST_POSTGRES_URL is not set")
	}
	// the tests run on the date of e.now: the guard of the budget rules in the database follows it (V73)
	pcfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	pcfg.ConnConfig.RuntimeParams["finance.today"] = "2026-11-15"
	pool, err := pgxpool.NewWithConfig(context.Background(), pcfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	e := &tenv{t: t, pool: pool, fake: workspaceclient.NewFake(), dir: workspaceclient.NewFakeDirectory(), ids: identityclient.NewFake(), pfx: fmt.Sprintf("fin%d", time.Now().UnixNano()), now: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)}
	e.st = store.NewFromPool(pool)
	e.st.SetClock(func() time.Time { return e.now })
	e.st.SetDirectory(e.dir)
	e.st.SetUsers(e.ids)
	e.svc = New(e.st, e.fake)
	t.Cleanup(func() {
		for _, ws := range e.workspaces {
			if err := e.st.ResetWorkspace(context.Background(), ws, true); err != nil {
				t.Errorf("clean up %s: %v", ws, err)
			}
		}
	})
	return e
}

func (e *tenv) user(name string) (string, context.Context) {
	e.t.Helper()
	id := uuid.NewString()
	e.ids.Set(identityclient.User{ID: id, Email: e.pfx + "-" + name + "@example.test", Name: name})
	return id, authn.WithPrincipal(context.Background(), &authn.Principal{Subject: id, ClientID: "gatekeeper"})
}

// workspace makes a workspace with its owner in the fakes.
func (e *tenv) workspace(owner string, kind workspaceclient.Kind, name string) string {
	e.t.Helper()
	id := uuid.NewString()
	e.workspaces = append(e.workspaces, id)
	e.dir.AddWorkspace(id, kind, name)
	e.dir.SetMember(id, owner, workspaceclient.Owner)
	e.fake.Set(owner, id, workspaceclient.Membership{Role: workspaceclient.Owner, Kind: kind})
	return id
}

// personal creates the personal workspace of the user.
func (e *tenv) personal(user string) string {
	e.t.Helper()
	return e.workspace(user, workspaceclient.Personal, "")
}

func (e *tenv) family(owner string) string {
	e.t.Helper()
	return e.workspace(owner, workspaceclient.Family, "Home")
}

func (e *tenv) join(ws, user string, role workspaceclient.Role) {
	e.t.Helper()
	e.dir.SetMember(ws, user, role)
	e.fake.Set(user, ws, workspaceclient.Membership{Role: role, Kind: workspaceclient.Family})
}

func (e *tenv) leave(ws, user string) {
	e.t.Helper()
	e.dir.RemoveMember(ws, user)
	e.fake.Remove(user, ws)
}

func key() string { return uuid.NewString() }

func code(err error) codes.Code {
	if err == nil {
		return codes.OK
	}
	return apperror.From(err).Code
}

func (e *tenv) want(err error, c codes.Code, what string) {
	e.t.Helper()
	if got := code(err); got != c {
		e.t.Errorf("%s: code %v (%v), want %v", what, got, err, c)
	}
}

func (e *tenv) ok(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// cat returns the id of a default category by name.
func (e *tenv) cat(ws, name string) string {
	e.t.Helper()
	// the settings are created on the first call of the workspace; make sure they exist
	e.ok(e.st.EnsureWorkspace(context.Background(), ws))
	var id string
	// the system categories are shared (no workspace): a category of the workspace wins over a system one of the same name
	if err := e.pool.QueryRow(context.Background(), `SELECT id::text FROM finance_categories WHERE (workspace_id = $1 OR workspace_id IS NULL) AND lower(name) = lower($2)
		ORDER BY workspace_id IS NULL LIMIT 1`, ws, name).Scan(&id); err != nil {
		e.t.Fatalf("category %s: %v", name, err)
	}
	return id
}

func (e *tenv) account(ctx context.Context, ws, name string, typ financev1.AccountType, opening int64, opts ...func(*financev1.CreateAccountRequest)) *financev1.Account {
	e.t.Helper()
	req := &financev1.CreateAccountRequest{WorkspaceId: ws, IdempotencyKey: key(), Name: name, Type: typ, OpeningBalanceMinor: opening}
	for _, o := range opts {
		o(req)
	}
	r, err := e.svc.CreateAccount(ctx, req)
	e.ok(err)
	return r.Account
}

func shared(r *financev1.CreateAccountRequest) {
	r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED
}

func (e *tenv) balance(ctx context.Context, ws, account string) int64 {
	e.t.Helper()
	r, err := e.svc.GetAccount(ctx, &financev1.GetAccountRequest{WorkspaceId: ws, AccountId: account})
	e.ok(err)
	return r.Account.BalanceMinor
}

func (e *tenv) txn(ctx context.Context, ws string, typ financev1.TransactionType, account string, amount int64, cat string, mod ...func(*financev1.CreateTransactionRequest)) *financev1.Transaction {
	e.t.Helper()
	req := &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: typ, AccountId: account, AmountMinor: amount,
		OccurredOn: e.now.Format("2006-01-02"), Splits: []*financev1.Split{{CategoryId: cat}}}
	for _, m := range mod {
		m(req)
	}
	r, err := e.svc.CreateTransaction(ctx, req)
	e.ok(err)
	return r.Transaction
}

func (e *tenv) expense(ctx context.Context, ws, account string, amount int64, cat string) *financev1.Transaction {
	return e.txn(ctx, ws, financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, account, amount, cat)
}

func (e *tenv) income(ctx context.Context, ws, account string, amount int64, cat string) *financev1.Transaction {
	return e.txn(ctx, ws, financev1.TransactionType_TRANSACTION_TYPE_INCOME, account, amount, cat)
}

func (e *tenv) transfer(ctx context.Context, ws, from, to string, amount int64, fee *financev1.TransferFee) *financev1.Transaction {
	e.t.Helper()
	r, err := e.svc.CreateTransfer(ctx, &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: key(), FromAccountId: from, ToAccountId: to,
		AmountMinor: amount, OccurredOn: e.now.Format("2006-01-02"), Fee: fee})
	e.ok(err)
	return r.Transaction
}

// reconcile fails the test when the data do not agree.
func (e *tenv) reconcile(ws string) {
	e.t.Helper()
	p, err := e.st.Reconcile(context.Background(), ws)
	e.ok(err)
	for _, s := range p {
		e.t.Errorf("reconcile: %s", s)
	}
}

func money(list []*financev1.Money, cur string) int64 {
	for _, m := range list {
		if m.Currency == cur {
			return m.AmountMinor
		}
	}
	return 0
}

const (
	cash   = financev1.AccountType_ACCOUNT_TYPE_CASH
	bank   = financev1.AccountType_ACCOUNT_TYPE_BANK
	card   = financev1.AccountType_ACCOUNT_TYPE_CREDIT_CARD
	income = financev1.TransactionType_TRANSACTION_TYPE_INCOME
	spend  = financev1.TransactionType_TRANSACTION_TYPE_EXPENSE
)
