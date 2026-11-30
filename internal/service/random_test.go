package service

import (
	"math/rand"
	"testing"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

// After any random sequence of operations the data reconcile: entries match the transactions, transfers have both legs,
// reversals mirror, refunds stay within the purchase, debts net out, and the money is conserved by transfers.
func TestRandomSequencesReconcile(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	accts := []*financev1.Account{
		e.account(ctx, ws, "Cash", cash, 1_000_000),
		e.account(ctx, ws, "Bank", bank, 5_000_000),
		e.account(ctx, ws, "Visa", card, 200_000),
		e.account(ctx, ws, "Wallet", financev1.AccountType_ACCOUNT_TYPE_EWALLET, 0),
	}
	assetIDs := []string{accts[0].Id, accts[1].Id, accts[3].Id}
	food, fun, salary := e.cat(ws, "Food"), e.cat(ws, "Fun"), e.cat(ws, "Salary")
	rng := rand.New(rand.NewSource(42))
	pick := func(ids ...string) string { return ids[rng.Intn(len(ids))] }
	allIDs := []string{accts[0].Id, accts[1].Id, accts[2].Id, accts[3].Id}
	var txs, purchases []*financev1.Transaction
	var debts []*financev1.Debt
	var pays []string
	okCode := map[codes.Code]bool{codes.OK: true, codes.FailedPrecondition: true, codes.InvalidArgument: true, codes.NotFound: true, codes.Aborted: true}
	check := func(err error, what string) {
		t.Helper()
		if !okCode[code(err)] {
			t.Fatalf("%s: unexpected %v", what, err)
		}
	}
	for i := 0; i < 400; i++ {
		amount := int64(rng.Intn(50_000) + 1)
		switch rng.Intn(11) {
		case 0, 1:
			r, err := e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: spend, AccountId: pick(allIDs...), AmountMinor: amount,
				Splits: []*financev1.Split{{CategoryId: food, AmountMinor: amount / 2}, {CategoryId: fun, AmountMinor: amount - amount/2}}})
			check(err, "expense")
			if err == nil {
				txs = append(txs, r.Transaction)
				purchases = append(purchases, r.Transaction)
			}
		case 2:
			r, err := e.svc.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: income, AccountId: pick(allIDs...), AmountMinor: amount, Splits: []*financev1.Split{{CategoryId: salary}}})
			check(err, "income")
			if err == nil {
				txs = append(txs, r.Transaction)
			}
		case 3, 4:
			from, to := pick(allIDs...), pick(allIDs...)
			fee := &financev1.TransferFee{AmountMinor: int64(rng.Intn(3)) * 100}
			r, err := e.svc.CreateTransfer(ctx, &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: key(), FromAccountId: from, ToAccountId: to, AmountMinor: amount, Fee: fee})
			check(err, "transfer")
			if err == nil {
				txs = append(txs, r.Transaction)
			}
		case 5:
			if len(txs) > 0 {
				x := txs[rng.Intn(len(txs))]
				var err error
				if x.Type == financev1.TransactionType_TRANSACTION_TYPE_TRANSFER {
					_, err = e.svc.DeleteTransfer(ctx, &financev1.DeleteTransferRequest{WorkspaceId: ws, TransactionId: x.Id})
				} else {
					_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: x.Id})
				}
				check(err, "void")
			}
		case 6:
			if len(txs) > 0 {
				x := txs[rng.Intn(len(txs))]
				var err error
				if x.Type == financev1.TransactionType_TRANSACTION_TYPE_TRANSFER {
					_, err = e.svc.UndoDeleteTransfer(ctx, &financev1.UndoDeleteTransferRequest{WorkspaceId: ws, TransactionId: x.Id})
				} else {
					_, err = e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: ws, TransactionId: x.Id})
				}
				check(err, "undo")
			}
		case 7:
			if len(purchases) > 0 {
				p := purchases[rng.Intn(len(purchases))]
				a := int64(rng.Intn(int(p.AmountMinor))) + 1
				_, err := e.svc.CreateRefund(ctx, &financev1.CreateRefundRequest{WorkspaceId: ws, IdempotencyKey: key(), RefundOfTransactionId: p.Id, AmountMinor: a, Splits: []*financev1.Split{{CategoryId: food, AmountMinor: a}}})
				check(err, "refund")
			}
		case 8:
			if len(txs) > 0 {
				x := txs[rng.Intn(len(txs))]
				if x.Type == financev1.TransactionType_TRANSACTION_TYPE_EXPENSE || x.Type == financev1.TransactionType_TRANSACTION_TYPE_INCOME {
					cat := food
					if x.Type == financev1.TransactionType_TRANSACTION_TYPE_INCOME {
						cat = salary
					}
					cur, _ := e.svc.GetTransaction(ctx, &financev1.GetTransactionRequest{WorkspaceId: ws, TransactionId: x.Id})
					_, err := e.svc.UpdateTransaction(ctx, &financev1.UpdateTransactionRequest{WorkspaceId: ws, TransactionId: x.Id, ExpectedVersion: cur.Transaction.Version,
						AccountId: x.AccountId, AmountMinor: amount, OccurredOn: x.OccurredOn, Splits: []*financev1.Split{{CategoryId: cat}}})
					check(err, "update")
				}
			}
		case 9:
			r, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: lendOrBorrow(rng), Counterparty: "X", PrincipalMinor: amount, AccountId: pick(assetIDs...)})
			check(err, "debt")
			if err == nil {
				debts = append(debts, r.Debt)
			}
		case 10:
			if len(debts) > 0 {
				d := debts[rng.Intn(len(debts))]
				switch rng.Intn(4) {
				case 0, 1:
					r, err := e.pay(ctx, ws, d.Id, pick(assetIDs...), int64(rng.Intn(int(d.PrincipalMinor)))+1, int64(rng.Intn(3))*10, int64(rng.Intn(2))*5)
					check(err, "pay")
					if err == nil {
						pays = append(pays, r.Payment.Id)
					}
				case 2:
					if len(pays) > 0 {
						id := pays[rng.Intn(len(pays))]
						var err error
						if rng.Intn(2) == 0 {
							_, err = e.svc.VoidDebtPayment(ctx, &financev1.VoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: id})
						} else {
							_, err = e.svc.UndoVoidDebtPayment(ctx, &financev1.UndoVoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: id})
						}
						check(err, "void payment")
					}
				case 3:
					_, err := e.svc.AdjustDebt(ctx, &financev1.AdjustDebtRequest{WorkspaceId: ws, DebtId: d.Id, IdempotencyKey: key(), DeltaMinor: int64(rng.Intn(200) - 100), Reason: "r"})
					if code(err) != codes.InvalidArgument { // zero delta
						check(err, "adjust debt")
					}
				}
			}
		}
		if i%50 == 49 {
			e.reconcile(ws)
		}
	}
	e.reconcile(ws)
	// a transfer only moves money: the net worth effect of all transfers is zero (their fees are expenses)
	var out, in int64
	_ = e.pool.QueryRow(ctxBG, `SELECT
		COALESCE(sum(CASE WHEN entry_type = 'transfer_out' THEN CASE WHEN direction = 'debit' THEN amount_minor ELSE -amount_minor END END), 0),
		COALESCE(sum(CASE WHEN entry_type = 'transfer_in' THEN CASE WHEN direction = 'credit' THEN amount_minor ELSE -amount_minor END END), 0)
		FROM finance_ledger_entries WHERE workspace_id::text = $1`, ws).Scan(&out, &in)
	if out != in {
		t.Errorf("transfers out %d, in %d", out, in)
	}
}

func lendOrBorrow(rng *rand.Rand) financev1.DebtKind {
	if rng.Intn(2) == 0 {
		return financev1.DebtKind_DEBT_KIND_LEND
	}
	return financev1.DebtKind_DEBT_KIND_BORROW
}
