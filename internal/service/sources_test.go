package service

import (
	"context"
	"testing"

	"github.com/google/uuid"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

// the source of a transaction: the link, its events and what it locks
func TestTransactionSources(t *testing.T) {
	e := newEnv(t)
	owner, ctx := e.user("src")
	ws := e.personal(owner)
	acc := e.account(ctx, ws, "Cash", financev1.AccountType_ACCOUNT_TYPE_CASH, 1_000_000)
	cat := e.cat(ws, "Food")

	withSource := func(id string) func(*financev1.CreateTransactionRequest) {
		return func(r *financev1.CreateTransactionRequest) {
			r.Source = &financev1.TransactionSource{Type: "BILL_PAYMENT", Id: id}
		}
	}
	srcID := uuid.NewString()
	before, err := e.svc.ListTransactionEvents(ctx, &financev1.ListTransactionEventsRequest{})
	e.ok(err)
	tx := e.txn(ctx, ws, financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, acc.Id, 100_000, cat, withSource(srcID))
	if tx.GetSource().GetId() != srcID || tx.GetSource().GetType() != "BILL_PAYMENT" {
		t.Fatalf("source not returned: %v", tx.GetSource())
	}
	got, err := e.svc.GetTransaction(ctx, &financev1.GetTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	if got.Transaction.GetSource().GetId() != srcID {
		t.Fatal("source lost on read")
	}

	// a second active transaction for the same source is refused
	_, err = e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: financev1.TransactionType_TRANSACTION_TYPE_EXPENSE,
		AccountId: acc.Id, AmountMinor: 100_000, OccurredOn: e.now.Format("2006-01-02"), Splits: []*financev1.Split{{CategoryId: cat}},
		Source: &financev1.TransactionSource{Type: "BILL_PAYMENT", Id: srcID}})
	e.want(err, codes.FailedPrecondition, "duplicate active source")

	// a transaction without a source writes no event
	e.expense(ctx, ws, acc.Id, 5_000, cat)

	// the money cannot change; the note can; no refund
	_, err = e.svc.UpdateTransaction(ctx, &financev1.UpdateTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id, ExpectedVersion: tx.Version,
		AccountId: acc.Id, AmountMinor: 90_000, OccurredOn: tx.OccurredOn, Splits: []*financev1.Split{{CategoryId: cat}}})
	e.want(err, codes.FailedPrecondition, "amount of a sourced transaction")
	up, err := e.svc.UpdateTransaction(ctx, &financev1.UpdateTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id, ExpectedVersion: tx.Version,
		AccountId: acc.Id, AmountMinor: tx.AmountMinor, OccurredOn: tx.OccurredOn, Note: "memo", Splits: []*financev1.Split{{CategoryId: cat}}})
	e.ok(err)
	_, err = e.svc.CreateRefund(ctx, &financev1.CreateRefundRequest{WorkspaceId: ws, IdempotencyKey: key(), RefundOfTransactionId: tx.Id, AmountMinor: 1_000,
		OccurredOn: e.now.Format("2006-01-02")})
	e.want(err, codes.FailedPrecondition, "refund of a sourced transaction")

	// void and undo flip `active` and write the events, once each
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	// the source is free again while it is voided
	other := e.txn(ctx, ws, financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, acc.Id, 100_000, cat, withSource(srcID))
	_, err = e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.want(err, codes.FailedPrecondition, "undo while another transaction is active for the source")
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: other.Id})
	e.ok(err)
	_, err = e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	_ = up

	ev, err := e.svc.ListTransactionEvents(ctx, &financev1.ListTransactionEventsRequest{AfterId: before.MaxAvailableId})
	e.ok(err)
	var kinds []financev1.TransactionEventKind
	for _, x := range ev.Events {
		if x.GetSource().GetId() == srcID {
			kinds = append(kinds, x.Kind)
		}
	}
	want := []financev1.TransactionEventKind{
		financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_CREATED, financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_VOIDED,
		financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_CREATED, financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_VOIDED,
		financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_RESTORED}
	if len(kinds) != len(want) {
		t.Fatalf("events = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("events = %v, want %v", kinds, want)
		}
	}
	last := ev.Events[len(ev.Events)-1]
	// every event says who did it: the caller of the create, the void and the undo
	for _, x := range ev.Events {
		if x.GetSource().GetId() == srcID && x.Snapshot.ActorId != owner {
			t.Fatalf("event %d actor = %q, want %q", x.Id, x.Snapshot.ActorId, owner)
		}
	}
	if !last.Snapshot.Active || last.Snapshot.AmountMinor != 100_000 || last.Snapshot.AccountId != acc.Id || last.Snapshot.Currency == "" {
		t.Fatalf("snapshot = %v", last.Snapshot)
	}
	if ev.MinAvailableId > ev.MaxAvailableId || ev.MaxAvailableId < last.Id {
		t.Fatalf("available ids %d..%d", ev.MinAvailableId, ev.MaxAvailableId)
	}

	// the current state by source
	by, err := e.svc.ListTransactionsBySource(ctx, &financev1.ListTransactionsBySourceRequest{SourceType: "BILL_PAYMENT", SourceIds: []string{srcID, uuid.NewString()}})
	e.ok(err)
	if len(by.Transactions) != 1 || by.Transactions[0].Snapshot.TransactionId != tx.Id || !by.Transactions[0].Snapshot.Active {
		t.Fatalf("by source = %v", by.Transactions)
	}

	// purge keeps the ids from going back
	_, err = e.pool.Exec(context.Background(), `UPDATE finance_transaction_events SET created_at = now() - interval '40 days'`)
	e.ok(err)
	n, err := e.st.PurgeTransactionEvents(context.Background())
	e.ok(err)
	if n == 0 {
		t.Fatal("nothing purged")
	}
	after, err := e.svc.ListTransactionEvents(ctx, &financev1.ListTransactionEventsRequest{})
	e.ok(err)
	if len(after.Events) != 0 || after.MinAvailableId < last.Id || after.MaxAvailableId < last.Id {
		t.Fatalf("after purge: %d events, ids %d..%d (last %d)", len(after.Events), after.MinAvailableId, after.MaxAvailableId, last.Id)
	}
	e.reconcile(ws)
}
