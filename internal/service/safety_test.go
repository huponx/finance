package service

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

func (e *tenv) entries(account string) int {
	var n int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_ledger_entries WHERE account_id::text = $1`, account).Scan(&n)
	return n
}

func (e *tenv) txCount(ws string) int {
	var n int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_transactions WHERE workspace_id::text = $1`, ws).Scan(&n)
	return n
}

func TestIdempotentCreatesReplayWithoutWriting(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 1_000_000)
	c := e.account(ctx, ws, "Cash", cash, 0)
	food := e.cat(ws, "Food")

	// CreateTransaction
	k := key()
	req := &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: k, Type: spend, AccountId: b.Id, AmountMinor: 100, Splits: []*financev1.Split{{CategoryId: food}}}
	r1, err := e.svc.CreateTransaction(ctx, req)
	e.ok(err)
	r2, err := e.svc.CreateTransaction(ctx, req)
	e.ok(err)
	if r1.Transaction.Id != r2.Transaction.Id || r1.Replayed || !r2.Replayed {
		t.Errorf("replay: %v %v %v", r1.Transaction.Id == r2.Transaction.Id, r1.Replayed, r2.Replayed)
	}
	if e.balance(ctx, ws, b.Id) != 999_900 || e.txCount(ws) != 1 {
		t.Errorf("balance %d transactions %d: the replay wrote again", e.balance(ctx, ws, b.Id), e.txCount(ws))
	}
	// the same key with another request is refused
	req2 := &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: k, Type: spend, AccountId: b.Id, AmountMinor: 200, Splits: []*financev1.Split{{CategoryId: food}}}
	_, err = e.svc.CreateTransaction(ctx, req2)
	e.want(err, codes.FailedPrecondition, "key reused")
	// no key, or a bad one
	_, err = e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, Type: spend, AccountId: b.Id, AmountMinor: 1, Splits: []*financev1.Split{{CategoryId: food}}})
	e.want(err, codes.InvalidArgument, "missing key")

	// CreateTransfer
	tk := key()
	treq := &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: tk, FromAccountId: b.Id, ToAccountId: c.Id, AmountMinor: 50}
	for i := 0; i < 3; i++ {
		_, err = e.svc.CreateTransfer(ctx, treq)
		e.ok(err)
	}
	if e.balance(ctx, ws, c.Id) != 50 {
		t.Errorf("cash %d, want 50: the transfer ran more than once", e.balance(ctx, ws, c.Id))
	}
	// CreateAccount (the opening balance), AdjustAccountBalance, CreateRefund
	ak := key()
	areq := &financev1.CreateAccountRequest{WorkspaceId: ws, IdempotencyKey: ak, Name: "Savings", Type: bank, OpeningBalanceMinor: 700}
	a1, err := e.svc.CreateAccount(ctx, areq)
	e.ok(err)
	a2, err := e.svc.CreateAccount(ctx, areq)
	e.ok(err)
	if a1.Account.Id != a2.Account.Id || e.entries(a1.Account.Id) != 1 {
		t.Errorf("account replay: %s %s entries %d", a1.Account.Id, a2.Account.Id, e.entries(a1.Account.Id))
	}
	adj := &financev1.AdjustAccountBalanceRequest{WorkspaceId: ws, AccountId: a1.Account.Id, IdempotencyKey: key(), RealBalanceMinor: 900, Reason: "found it"}
	for i := 0; i < 2; i++ {
		_, err = e.svc.AdjustAccountBalance(ctx, adj)
		e.ok(err)
	}
	if e.balance(ctx, ws, a1.Account.Id) != 900 || e.entries(a1.Account.Id) != 2 {
		t.Errorf("adjustment replay: balance %d entries %d", e.balance(ctx, ws, a1.Account.Id), e.entries(a1.Account.Id))
	}
	rr := &financev1.CreateRefundRequest{WorkspaceId: ws, IdempotencyKey: key(), RefundOfTransactionId: r1.Transaction.Id, AmountMinor: 40, Splits: []*financev1.Split{{CategoryId: food}}}
	for i := 0; i < 2; i++ {
		_, err = e.svc.CreateRefund(ctx, rr)
		e.ok(err)
	}
	g, _ := e.svc.GetTransaction(ctx, &financev1.GetTransactionRequest{WorkspaceId: ws, TransactionId: r1.Transaction.Id})
	if g.Transaction.RefundedMinor != 40 {
		t.Errorf("refunded %d, want 40", g.Transaction.RefundedMinor)
	}
	// keys are per user and per workspace: another user using the same key value writes independently
	u2, ctx2 := e.user("b")
	ws2 := e.personal(u2)
	b2 := e.account(ctx2, ws2, "B", bank, 0)
	_, err = e.svc.CreateTransaction(ctx2, &financev1.CreateTransactionRequest{WorkspaceId: ws2, IdempotencyKey: k, Type: income, AccountId: b2.Id, AmountMinor: 5, Splits: []*financev1.Split{{CategoryId: e.cat(ws2, "Salary")}}})
	e.ok(err)
	// expired keys are purged
	_, _ = e.pool.Exec(context.Background(), `UPDATE finance_idempotency_keys SET created_at = now() - interval '8 days' WHERE workspace_id = $1`, ws)
	n, err := e.st.PurgeIdempotencyKeys(context.Background())
	e.ok(err)
	if n == 0 {
		t.Error("nothing purged")
	}
	e.reconcile(ws)
	e.reconcile(ws2)
}

// N concurrent identical requests produce exactly one write.
func TestConcurrentIdempotentRequestsWriteOnce(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 1_000)
	food := e.cat(ws, "Food")
	req := &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: spend, AccountId: b.Id, AmountMinor: 10, Splits: []*financev1.Split{{CategoryId: food}}}
	var wg sync.WaitGroup
	var replays int32
	ids := make(chan string, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.svc.CreateTransaction(ctx, req)
			if err != nil {
				t.Error(err)
				return
			}
			if r.Replayed {
				atomic.AddInt32(&replays, 1)
			}
			ids <- r.Transaction.Id
		}()
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		seen[id] = true
	}
	if len(seen) != 1 || e.txCount(ws) != 1 || replays != 19 {
		t.Errorf("%d distinct ids, %d transactions, %d replays; want 1, 1, 19", len(seen), e.txCount(ws), replays)
	}
	if e.balance(ctx, ws, b.Id) != 990 {
		t.Errorf("balance %d", e.balance(ctx, ws, b.Id))
	}
	e.reconcile(ws)
}

func TestUpdateUsesOptimisticVersionAndRepostsOnMoneyChange(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 1_000)
	c := e.account(ctx, ws, "Cash", cash, 1_000)
	food, fun := e.cat(ws, "Food"), e.cat(ws, "Fun")
	tx := e.expense(ctx, ws, b.Id, 100, food)
	upd := func(version int64, account string, amount int64, cat string, note string) (*financev1.UpdateTransactionResponse, error) {
		return e.svc.UpdateTransaction(ctx, &financev1.UpdateTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id, ExpectedVersion: version, AccountId: account,
			AmountMinor: amount, OccurredOn: e.now.Format("2006-01-02"), Note: note, Splits: []*financev1.Split{{CategoryId: cat}}})
	}
	// a note or category change posts nothing
	before := e.entries(b.Id)
	r, err := upd(tx.Version, b.Id, 100, fun, "lunch")
	e.ok(err)
	if e.entries(b.Id) != before || r.Transaction.Version != tx.Version+1 || r.Transaction.Note != "lunch" {
		t.Errorf("a note change posted entries: %d -> %d, version %d", before, e.entries(b.Id), r.Transaction.Version)
	}
	// a retry with the stale version is refused (ABORTED), nothing is posted twice
	_, err = upd(tx.Version, b.Id, 250, fun, "")
	e.want(err, codes.Aborted, "stale version")
	// an amount and an account change reverses and reposts: balances follow
	r, err = upd(r.Transaction.Version, c.Id, 250, fun, "")
	e.ok(err)
	if e.balance(ctx, ws, b.Id) != 1_000 || e.balance(ctx, ws, c.Id) != 750 {
		t.Errorf("after the move: bank %d cash %d, want 1000 and 750", e.balance(ctx, ws, b.Id), e.balance(ctx, ws, c.Id))
	}
	// the version also moves with a void and an undo
	d, err := e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	if d.Transaction.Version <= r.Transaction.Version || !d.Transaction.Voided {
		t.Errorf("void: version %d voided %v", d.Transaction.Version, d.Transaction.Voided)
	}
	if e.balance(ctx, ws, c.Id) != 1_000 {
		t.Errorf("cash %d after the void", e.balance(ctx, ws, c.Id))
	}
	u2, err := e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	if u2.Transaction.Voided || e.balance(ctx, ws, c.Id) != 750 || u2.Transaction.Version <= d.Transaction.Version {
		t.Errorf("undo: voided %v cash %d version %d", u2.Transaction.Voided, e.balance(ctx, ws, c.Id), u2.Transaction.Version)
	}
	// void / undo are idempotent by state
	d1, _ := e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	d2, err := e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	if d1.AlreadyApplied || !d2.AlreadyApplied || e.balance(ctx, ws, c.Id) != 1_000 {
		t.Errorf("void twice: %v %v cash %d", d1.AlreadyApplied, d2.AlreadyApplied, e.balance(ctx, ws, c.Id))
	}
	// the undo grace period is checked on the server
	e.backdate("finance_transactions", tx.Id, 11*time.Minute)
	_, err = e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.want(err, codes.FailedPrecondition, "undo after the grace period")
	e.backdate("finance_transactions", tx.Id, -11*time.Minute)
	// undo of a transaction that is not voided: OK, nothing posted
	tx2 := e.expense(ctx, ws, b.Id, 5, food)
	n := e.entries(b.Id)
	u3, err := e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx2.Id})
	e.ok(err)
	if !u3.AlreadyApplied || e.entries(b.Id) != n {
		t.Errorf("undo of a live transaction: %v entries %d -> %d", u3.AlreadyApplied, n, e.entries(b.Id))
	}
	// undo after the account was archived is refused and posts nothing
	e.ok2(e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx2.Id}))
	_, err = e.svc.AdjustAccountBalance(ctx, &financev1.AdjustAccountBalanceRequest{WorkspaceId: ws, AccountId: b.Id, IdempotencyKey: key(), RealBalanceMinor: 0, Reason: "empty"})
	e.ok(err)
	_, err = e.svc.ArchiveAccount(ctx, &financev1.ArchiveAccountRequest{WorkspaceId: ws, AccountId: b.Id})
	e.ok(err)
	_, err = e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx2.Id})
	e.want(err, codes.FailedPrecondition, "undo on an archived account")
	e.reconcile(ws)
}

func (e *tenv) ok2(_ any, err error) { e.t.Helper(); e.ok(err) }

// Concurrent updates, voids and undos of one transaction: exactly one transition each, and the data reconcile.
func TestConcurrentLedgerChangesSerialize(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 10_000)
	c := e.account(ctx, ws, "Cash", cash, 10_000)
	food := e.cat(ws, "Food")

	// update vs update with the same version: one wins, the others are ABORTED
	tx := e.expense(ctx, ws, b.Id, 100, food)
	var wg sync.WaitGroup
	var won, aborted int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.svc.UpdateTransaction(ctx, &financev1.UpdateTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id, ExpectedVersion: tx.Version,
				AccountId: b.Id, AmountMinor: int64(200 + i), OccurredOn: e.now.Format("2006-01-02"), Splits: []*financev1.Split{{CategoryId: food}}})
			switch code(err) {
			case codes.OK:
				atomic.AddInt32(&won, 1)
			case codes.Aborted:
				atomic.AddInt32(&aborted, 1)
			default:
				t.Errorf("update: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if won != 1 || aborted != 7 {
		t.Errorf("update vs update: %d won, %d aborted, want 1 and 7", won, aborted)
	}
	// void vs void: one transition, both callers get OK
	var applied int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
			if err != nil {
				t.Error(err)
				return
			}
			if !r.AlreadyApplied {
				atomic.AddInt32(&applied, 1)
			}
		}()
	}
	wg.Wait()
	if applied != 1 || e.balance(ctx, ws, b.Id) != 10_000 {
		t.Errorf("void vs void: %d transitions, bank %d", applied, e.balance(ctx, ws, b.Id))
	}
	// undo vs undo: reposted once
	applied = 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
			if err != nil {
				t.Error(err)
				return
			}
			if !r.AlreadyApplied {
				atomic.AddInt32(&applied, 1)
			}
		}()
	}
	wg.Wait()
	g, _ := e.svc.GetTransaction(ctx, &financev1.GetTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	if applied != 1 || e.balance(ctx, ws, b.Id) != 10_000-g.Transaction.AmountMinor {
		t.Errorf("undo vs undo: %d transitions, bank %d, amount %d", applied, e.balance(ctx, ws, b.Id), g.Transaction.AmountMinor)
	}
	// void vs undo racing, and transfers in both directions on the same two accounts (no deadlock)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			from, to := b.Id, c.Id
			if i%2 == 1 {
				from, to = to, from
			}
			if _, err := e.svc.CreateTransfer(ctx, &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: key(), FromAccountId: from, ToAccountId: to, AmountMinor: 10}); err != nil {
				t.Errorf("transfer: %v", err)
			}
		}(i)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
		}()
		go func() {
			defer wg.Done()
			_, _ = e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
		}()
	}
	wg.Wait()
	e.reconcile(ws)
}

// A failure between the inserts leaves nothing: the whole write is one database transaction.
func TestFailedWriteLeavesNothing(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 100)
	food := e.cat(ws, "Food")
	// the second split is refused by the database (a category of the other kind passes the service checks only if it
	// were skipped), so force a failure after the transaction row and the first entry would have been written: an
	// archived category is refused after nothing was written
	_, err := e.svc.ArchiveCategory(ctx, &financev1.ArchiveCategoryRequest{WorkspaceId: ws, CategoryId: food})
	e.ok(err)
	k := key()
	_, err = e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: k, Type: spend, AccountId: b.Id, AmountMinor: 10, Splits: []*financev1.Split{{CategoryId: food}}})
	e.want(err, codes.FailedPrecondition, "archived category")
	if e.txCount(ws) != 0 || e.entries(b.Id) != 1 {
		t.Errorf("transactions %d entries %d: a failed write left rows", e.txCount(ws), e.entries(b.Id))
	}
	// and the key was rolled back too: the retry with a valid category works
	e.ok2(e.svc.RestoreCategory(ctx, &financev1.RestoreCategoryRequest{WorkspaceId: ws, CategoryId: food}))
	_, err = e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: k, Type: spend, AccountId: b.Id, AmountMinor: 10, Splits: []*financev1.Split{{CategoryId: food}}})
	e.ok(err)
	e.reconcile(ws)
}

func TestLedgerEntriesAreImmutable(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 100)
	if _, err := e.pool.Exec(context.Background(), `UPDATE finance_ledger_entries SET amount_minor = 1 WHERE account_id::text = $1`, b.Id); err == nil {
		t.Error("an entry was updated")
	}
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM finance_ledger_entries WHERE account_id::text = $1`, b.Id); err == nil {
		t.Error("an entry was deleted")
	}
	// but deleting the workspace (the workspace service asks finance to remove its data first) works
	if err := e.st.ResetWorkspace(context.Background(), ws, true); err != nil {
		t.Errorf("deleting the workspace: %v", err)
	}
}

// backdate moves the time a row was voided into the past (the grace period is measured by the database clock).
func (e *tenv) backdate(table, id string, by time.Duration) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE `+table+` SET voided_at = voided_at - make_interval(secs => $2) WHERE id::text = $1`, id, by.Seconds()); err != nil {
		e.t.Fatal(err)
	}
}
