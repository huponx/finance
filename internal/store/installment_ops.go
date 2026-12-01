package store

import (
	"context"
	"strings"
	"time"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// The operations on the periods of a plan: a charge, a payment (an allocation of a transfer), a waiver and the early
// settlement. Every one runs in one database transaction with the plan locked first, and ends with recomputePeriod.

// requireActive checks the plan can still change.
func (p planRow) requireActive() error {
	if p.Status != "active" {
		return precondition(ReasonPlanNotActive, "the plan is "+p.Status)
	}
	return nil
}

// requireOpen checks a period can still be charged, paid or waived.
func (p periodRow) requireOpen() error {
	if p.Historical || !p.open() {
		return precondition(ReasonPeriodNotOpen, "the period is "+p.Status)
	}
	return nil
}

// pastDate reads a date that cannot be in the future (a real charge or payment has happened); empty is today.
func (s *Store) pastDate(ctx context.Context, tx querier, ws, v string) (time.Time, error) {
	date, today, err := s.txDate(ctx, tx, ws, v)
	if err != nil {
		return time.Time{}, err
	}
	if date.After(today) {
		return time.Time{}, invalid("this has already happened: the date cannot be in the future")
	}
	return date, nil
}

func (s *Store) planResult(ctx context.Context, tx pgx.Tx, a Actor, id string) (*financev1.InstallmentPlan, error) {
	return s.planViewAs(ctx, tx, a, id)
}

// MarkInstallmentCharged records that the bank or the merchant charged a period (bank conversion, full upfront). It posts
// nothing, except the interest and the fee of the period when they are included in the installment: they are expensed
// once, now (the principal part never is). Idempotent by state.
func (s *Store) MarkInstallmentCharged(ctx context.Context, a Actor, req *financev1.MarkInstallmentChargedRequest) (*financev1.MarkInstallmentChargedResponse, error) {
	var out *financev1.MarkInstallmentChargedResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		plan, per, err := loadPeriod(ctx, tx, a, req.GetPeriodId())
		if err != nil {
			return err
		}
		if per.ChargedOn != nil {
			v, err := s.planResult(ctx, tx, a, plan.ID)
			out = &financev1.MarkInstallmentChargedResponse{Plan: v, AlreadyApplied: true}
			return err
		}
		if err := plan.requireActive(); err != nil {
			return err
		}
		if plan.monthly() {
			return invalidReason("charge_via_record", "a plan of monthly charges is charged by recording the charge")
		}
		if err := per.requireOpen(); err != nil {
			return err
		}
		date, err := s.pastDate(ctx, tx, a.WorkspaceID, req.GetChargedOn())
		if err != nil {
			return err
		}
		accts, err := lockWritable(ctx, tx, a, plan.AccountID)
		if err != nil {
			return err
		}
		var accrual any
		if extra := per.Interest + per.Fee; plan.FeeTreatment == feeIncluded && extra > 0 {
			ic, err := paymentCategory(ctx, tx, a.WorkspaceID, "expense", CatLoanInterest, req.GetCategoryId())
			if err != nil {
				return err
			}
			fc, err := paymentCategory(ctx, tx, a.WorkspaceID, "expense", CatLoanFee, req.GetCategoryId())
			if err != nil {
				return err
			}
			id, err := postExpense(ctx, tx, a, accts[plan.AccountID], extra, date, "", expenseSplits(per.Interest, per.Fee, ic, fc))
			if err != nil {
				return err
			}
			accrual = id
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_periods SET charged_on = $2, accrual_transaction_id = $3::uuid WHERE id = $1::uuid`, per.ID, date, accrual); err != nil {
			return err
		}
		if err := recomputePeriod(ctx, tx, per.ID); err != nil {
			return err
		}
		v, err := s.planResult(ctx, tx, a, plan.ID)
		out = &financev1.MarkInstallmentChargedResponse{Plan: v}
		return err
	})
	return out, err
}

// RecordInstallmentCharge records a real charge of a merchant monthly_charges period: ONE expense on the account the
// merchant debits (the plan's charge account, or the one given). On the card the period becomes charged (the user repays
// later, optionally allocating a transfer); on a bank, wallet or cash account the balance drops and the period is paid at
// once (the debit is the settlement: no allocation row).
func (s *Store) RecordInstallmentCharge(ctx context.Context, a Actor, req *financev1.RecordInstallmentChargeRequest) (*financev1.RecordInstallmentChargeResponse, error) {
	date, err := s.pastDate(ctx, s.pool, a.WorkspaceID, req.GetChargedOn())
	if err != nil {
		return nil, err
	}
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	if req.GetAmountMinor() < 0 {
		return nil, invalidReason("amount_positive", "the amount must be above zero")
	}
	hash := hashReq(req, func(r *financev1.RecordInstallmentChargeRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "RecordInstallmentCharge", hash, func(tx pgx.Tx) (Result, error) {
		plan, per, err := loadPeriod(ctx, tx, a, req.GetPeriodId())
		if err != nil {
			return nil, err
		}
		if err := plan.requireActive(); err != nil {
			return nil, err
		}
		if !plan.monthly() {
			return nil, invalidReason("charge_monthly_only", "only a plan of monthly charges records charges")
		}
		if err := per.requireOpen(); err != nil {
			return nil, err
		}
		if per.ChargeTx != "" || per.ChargedOn != nil {
			return nil, precondition(ReasonPeriodNotOpen, "the period has a charge already: undo it first")
		}
		if req.GetAmountMinor() != 0 && req.GetAmountMinor() != per.AmountDue {
			return nil, invalidReason("charge_amount_is_due", "a charge is the amount due of the period: "+itoa64(per.AmountDue), "amount", itoa64(per.AmountDue))
		}
		target := req.GetAccountId()
		if target == "" {
			target = plan.ChargeAccountID
		}
		accts, err := lockWritable(ctx, tx, a, plan.AccountID, target)
		if err != nil {
			return nil, err
		}
		acc := accts[target]
		if acc.Currency != plan.Currency {
			return nil, precondition(ReasonCurrencyMismatch, "charge an account in "+plan.Currency)
		}
		if acc.ID != plan.AccountID && acc.Class != "asset" {
			return nil, invalidReason("charge_account_kind", "the merchant charges this card, or a bank, wallet or cash account")
		}
		splits, err := resolveSplits(ctx, tx, a.WorkspaceID, []*financev1.Split{{CategoryId: req.GetCategoryId()}}, per.AmountDue, "expense", true)
		if err != nil {
			return nil, err
		}
		id, err := postExpense(ctx, tx, a, acc, per.AmountDue, date, note, splits)
		if err != nil {
			return nil, err
		}
		var direct int64
		if acc.ID != plan.AccountID {
			direct = per.AmountDue
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_periods SET charged_on = $2, charge_transaction_id = $3::uuid, direct_paid_minor = $4 WHERE id = $1::uuid`,
			per.ID, date, id, direct); err != nil {
			return nil, err
		}
		if err := recomputePeriod(ctx, tx, per.ID); err != nil {
			return nil, err
		}
		for _, s := range splits {
			if err := useSubject(ctx, tx, a, "category", s.CategoryID); err != nil {
				return nil, err
			}
		}
		return Result{"plan": plan.ID, "tx": id}, useSubject(ctx, tx, a, "account", acc.ID)
	})
	if err != nil {
		return nil, err
	}
	var out *financev1.RecordInstallmentChargeResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		v, err := s.planResult(ctx, tx, a, res["plan"])
		out = &financev1.RecordInstallmentChargeResponse{Plan: v, TransactionId: res["tx"], Replayed: replayed}
		return err
	})
	return out, err
}

// UndoInstallmentCharge voids the expense of a charge (or of the interest and fee of a period marked charged) through the
// plan and returns the period to planned. A period with payments keeps its charge until they are undone.
func (s *Store) UndoInstallmentCharge(ctx context.Context, a Actor, req *financev1.UndoInstallmentChargeRequest) (*financev1.UndoInstallmentChargeResponse, error) {
	var out *financev1.UndoInstallmentChargeResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		plan, per, err := loadPeriod(ctx, tx, a, req.GetPeriodId())
		if err != nil {
			return err
		}
		if per.ChargedOn == nil {
			v, err := s.planResult(ctx, tx, a, plan.ID)
			out = &financev1.UndoInstallmentChargeResponse{Plan: v, AlreadyApplied: true}
			return err
		}
		if err := plan.requireActive(); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM finance_installment_payments WHERE period_id = $1::uuid AND voided_at IS NULL`, per.ID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return precondition(ReasonHasPayments, "the period has payments: undo them first")
		}
		ids := []string{plan.AccountID}
		if plan.ChargeAccountID != "" {
			ids = append(ids, plan.ChargeAccountID)
		}
		if _, err := lockWritable(ctx, tx, a, ids...); err != nil {
			return err
		}
		for _, id := range []string{per.ChargeTx, per.AccrualTx} {
			if id == "" {
				continue
			}
			if err := voidInternal(ctx, tx, a, id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_periods SET charged_on = NULL, charge_transaction_id = NULL, accrual_transaction_id = NULL,
			direct_paid_minor = 0 WHERE id = $1::uuid`, per.ID); err != nil {
			return err
		}
		if err := recomputePeriod(ctx, tx, per.ID); err != nil {
			return err
		}
		v, err := s.planResult(ctx, tx, a, plan.ID)
		out = &financev1.UndoInstallmentChargeResponse{Plan: v}
		return err
	})
	return out, err
}

// eligibleTransfer loads (and locks) a transfer to link to the plan: posted, not voided, into the card of the plan, in
// its currency. It returns what of it is not yet applied to installments.
func (s *Store) eligibleTransfer(ctx context.Context, tx pgx.Tx, a Actor, plan planRow, id string) (txRow, int64, error) {
	r, err := loadTxRow(ctx, tx, a.WorkspaceID, id, true)
	if err != nil {
		return txRow{}, 0, err
	}
	if _, err := s.getTx(ctx, tx, a, r.ID); err != nil {
		return txRow{}, 0, err
	}
	if r.Type != "transfer" || r.Status != statusPosted || r.VoidedAt != nil || r.ToID != plan.AccountID || r.Currency != plan.Currency {
		return txRow{}, 0, precondition(ReasonTransferNotEligible, "choose a posted transfer into the card of the plan, in "+plan.Currency)
	}
	n, err := allocatedOn(ctx, tx, r.ID)
	if err != nil {
		return txRow{}, 0, err
	}
	return r, r.Amount - n, nil
}

// RecordInstallmentPayment applies (part of) a transfer bank -> card to periods. The transfer is created here in the same
// database transaction (through the ordinary transfer path) or an existing one is linked (nothing is posted). The
// allocations only say which period the money pays; what of the transfer is allocated to no period is an ordinary
// repayment of the card. The sum of the allocations of a transfer never exceeds it, checked under the lock of the transfer.
func (s *Store) RecordInstallmentPayment(ctx context.Context, a Actor, req *financev1.RecordInstallmentPaymentRequest) (*financev1.RecordInstallmentPaymentResponse, error) {
	if len(req.GetAllocations()) == 0 {
		return nil, invalidReason("allocate_one_period", "allocate the payment to at least one period")
	}
	var total int64
	seen := map[string]bool{}
	for _, al := range req.GetAllocations() {
		if al.GetAmountMinor() <= 0 {
			return nil, invalidReason("allocation_positive", "an allocation must be above zero")
		}
		if seen[al.GetPeriodId()] {
			return nil, precondition(ReasonDuplicateAllocation, "a period is allocated twice in the request")
		}
		seen[al.GetPeriodId()] = true
		total += al.GetAmountMinor()
	}
	create := req.GetCreate()
	if (create == nil) == (req.GetExistingTransactionId() == "") {
		return nil, invalidReason("payment_source_one", "create a transfer or link an existing one")
	}
	var paidOn time.Time
	var note string
	var err error
	if create != nil {
		if create.GetFromAccountId() == "" {
			return nil, invalidReason("payment_source_account", "choose the account the money comes from")
		}
		if create.GetTransferAmountMinor() != 0 && create.GetTransferAmountMinor() < total {
			return nil, precondition(ReasonOverAllocated, "the allocations are more than the transfer")
		}
		if paidOn, err = s.pastDate(ctx, s.pool, a.WorkspaceID, create.GetPaidOn()); err != nil {
			return nil, err
		}
		if note, err = cleanNote(create.GetNote()); err != nil {
			return nil, err
		}
	}
	hash := hashReq(req, func(r *financev1.RecordInstallmentPaymentRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "RecordInstallmentPayment", hash, func(tx pgx.Tx) (Result, error) {
		plan, err := loadPlan(ctx, tx, a, req.GetPlanId(), true)
		if err != nil {
			return nil, err
		}
		if err := plan.requireActive(); err != nil {
			return nil, err
		}
		var transferID string
		var transferAmount, free int64
		if create != nil {
			accts, err := lockWritable(ctx, tx, a, create.GetFromAccountId(), plan.AccountID)
			if err != nil {
				return nil, err
			}
			transferAmount = create.GetTransferAmountMinor()
			if transferAmount == 0 {
				transferAmount = total
			}
			if transferID, err = postTransfer(ctx, tx, a, accts[create.GetFromAccountId()], accts[plan.AccountID], transferAmount, paidOn, note); err != nil {
				return nil, err
			}
			if _, err := loadTxRow(ctx, tx, a.WorkspaceID, transferID, true); err != nil {
				return nil, err
			}
			free = transferAmount
		} else {
			if _, err := lockWritable(ctx, tx, a, plan.AccountID); err != nil {
				return nil, err
			}
			r, f, err := s.eligibleTransfer(ctx, tx, a, plan, req.GetExistingTransactionId())
			if err != nil {
				return nil, err
			}
			transferID, transferAmount, free = r.ID, r.Amount, f
		}
		if total > free {
			return nil, precondition(ReasonOverAllocated, "the allocations are more than what is left of the transfer ("+itoa64(free)+")").
				WithReason(ReasonOverAllocated, "left", itoa64(free))
		}
		var ids []string
		for _, al := range req.GetAllocations() {
			per, err := scanPeriod(tx.QueryRow(ctx, `SELECT `+periodCols+` FROM finance_installment_periods p WHERE p.id::text = $1 AND p.plan_id = $2::uuid FOR UPDATE`,
				al.GetPeriodId(), plan.ID))
			if err != nil {
				return nil, notFoundOr(err, "installment period")
			}
			if err := per.requireOpen(); err != nil {
				return nil, err
			}
			if plan.monthly() && per.ChargedOn == nil {
				return nil, precondition(ReasonPeriodNotOpen, "the period is not charged yet")
			}
			if al.GetAmountMinor() > per.remaining() {
				return nil, precondition(ReasonOverAllocated, "the allocation is more than what is left of the period ("+itoa64(per.remaining())+")").
					WithReason(ReasonOverAllocated, "left", itoa64(per.remaining()))
			}
			var dup bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM finance_installment_payments WHERE transaction_id = $1::uuid AND period_id = $2::uuid AND voided_at IS NULL)`,
				transferID, per.ID).Scan(&dup); err != nil {
				return nil, err
			}
			if dup {
				return nil, precondition(ReasonDuplicateAllocation, "the transfer is allocated to this period already: undo it to change the amount")
			}
			var id string
			if err := tx.QueryRow(ctx, `INSERT INTO finance_installment_payments (workspace_id, plan_id, period_id, transaction_id, amount_minor, created_by)
				VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5, $6::uuid) RETURNING id::text`, a.WorkspaceID, plan.ID, per.ID, transferID, al.GetAmountMinor(), a.UserID).Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
			if err := recomputePeriod(ctx, tx, per.ID); err != nil {
				return nil, err
			}
		}
		return Result{"plan": plan.ID, "tx": transferID, "amount": itoa64(transferAmount), "payments": strings.Join(ids, ",")}, nil
	})
	if err != nil {
		return nil, err
	}
	var out *financev1.RecordInstallmentPaymentResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		v, err := s.planResult(ctx, tx, a, res["plan"])
		if err != nil {
			return err
		}
		out = &financev1.RecordInstallmentPaymentResponse{Plan: v, TransactionId: res["tx"], Replayed: replayed}
		out.TransferAmountMinor = atoi64(res["amount"])
		for _, id := range strings.Split(res["payments"], ",") {
			for _, per := range v.Periods {
				for _, al := range per.Allocations {
					if al.Id == id {
						out.Allocations = append(out.Allocations, al)
						out.AllocatedTotalMinor += al.AmountMinor
					}
				}
			}
		}
		out.UnallocatedMinor = out.TransferAmountMinor - out.AllocatedTotalMinor
		return nil
	})
	return out, err
}

func atoi64(v string) int64 {
	var n int64
	neg := false
	for i, c := range v {
		if i == 0 && c == '-' {
			neg = true
			continue
		}
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int64(c-'0')
	}
	if neg {
		return -n
	}
	return n
}

// UndoInstallmentPayment voids one allocation. The transfer is never voided: it stays as an ordinary repayment of the
// card. The period goes back to the state its remaining allocations give. Idempotent by state.
func (s *Store) UndoInstallmentPayment(ctx context.Context, a Actor, req *financev1.UndoInstallmentPaymentRequest) (*financev1.UndoInstallmentPaymentResponse, error) {
	var out *financev1.UndoInstallmentPaymentResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var planID, periodID string
		var voided *time.Time
		if err := tx.QueryRow(ctx, `SELECT plan_id::text, period_id::text, voided_at FROM finance_installment_payments WHERE workspace_id = $1 AND id::text = $2`,
			a.WorkspaceID, req.GetPaymentId()).Scan(&planID, &periodID, &voided); err != nil {
			return notFoundOr(err, "installment payment")
		}
		plan, err := loadPlan(ctx, tx, a, planID, true)
		if err != nil {
			return err
		}
		if voided != nil {
			v, err := s.planResult(ctx, tx, a, plan.ID)
			out = &financev1.UndoInstallmentPaymentResponse{Plan: v, AlreadyApplied: true}
			return err
		}
		if _, err := lockWritable(ctx, tx, a, plan.AccountID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_payments SET voided_at = now() WHERE id = $1::uuid`, req.GetPaymentId()); err != nil {
			return err
		}
		if err := recomputePeriod(ctx, tx, periodID); err != nil {
			return err
		}
		v, err := s.planResult(ctx, tx, a, plan.ID)
		out = &financev1.UndoInstallmentPaymentResponse{Plan: v}
		return err
	})
	return out, err
}

// WaiveInstallment forgives the remaining part of a period; what was paid is kept.
func (s *Store) WaiveInstallment(ctx context.Context, a Actor, req *financev1.WaiveInstallmentRequest) (*financev1.WaiveInstallmentResponse, error) {
	var out *financev1.WaiveInstallmentResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		plan, per, err := loadPeriod(ctx, tx, a, req.GetPeriodId())
		if err != nil {
			return err
		}
		if err := plan.requireActive(); err != nil {
			return err
		}
		if err := per.requireOpen(); err != nil {
			return err
		}
		if _, err := lockWritable(ctx, tx, a, plan.AccountID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_periods SET waived_minor = waived_minor + $2 WHERE id = $1::uuid`, per.ID, per.remaining()); err != nil {
			return err
		}
		if err := recomputePeriod(ctx, tx, per.ID); err != nil {
			return err
		}
		v, err := s.planResult(ctx, tx, a, plan.ID)
		out = &financev1.WaiveInstallmentResponse{Plan: v}
		return err
	})
	return out, err
}

// ListLinkableTransfers lists the posted transfers into the card of a plan with what of each is already applied.
func (s *Store) ListLinkableTransfers(ctx context.Context, a Actor, req *financev1.ListLinkableTransfersRequest) (*financev1.ListLinkableTransfersResponse, error) {
	var out *financev1.ListLinkableTransfersResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		plan, err := loadPlan(ctx, tx, a, req.GetPlanId(), false)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT t.id::text, t.occurred_on, COALESCE(t.from_account_id::text, ''), t.amount_minor, t.note,
			COALESCE((SELECT sum(x.amount_minor) FROM finance_installment_payments x WHERE x.transaction_id = t.id AND x.voided_at IS NULL), 0)::bigint
			+ COALESCE((SELECT sum(x.transfer_allocated_minor) FROM finance_installment_settlements x WHERE x.transfer_transaction_id = t.id AND x.voided_at IS NULL), 0)::bigint,
			COALESCE(fa.id IS NOT NULL AND `+canViewSQL("fa")+`, false)
			FROM finance_transactions t LEFT JOIN finance_accounts fa ON fa.id = t.from_account_id
			WHERE t.workspace_id = $1 AND t.type = 'transfer' AND t.status = 'posted' AND t.voided_at IS NULL AND t.to_account_id = $3::uuid AND t.currency = $4
			ORDER BY t.occurred_on DESC, t.created_at DESC, t.id DESC LIMIT 100`, a.WorkspaceID, a.UserID, plan.AccountID, plan.Currency)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = &financev1.ListLinkableTransfersResponse{}
		for rows.Next() {
			var t financev1.LinkableTransfer
			var date time.Time
			var can bool
			if err := rows.Scan(&t.TransactionId, &date, &t.FromAccountId, &t.AmountMinor, &t.Note, &t.AllocatedMinor, &can); err != nil {
				return err
			}
			if !can {
				t.FromAccountId = "" // an account the caller cannot see is not named
			}
			t.OccurredOn = formatDate(date)
			t.UnallocatedMinor = t.AmountMinor - t.AllocatedMinor
			out.Transfers = append(out.Transfers, &t)
		}
		return rows.Err()
	})
	return out, err
}

// ---- early settlement ----

// settlementFigures are the sums an early settlement is checked against.
func settlementFigures(periods []periodRow) (principal, futureInterest, charged int64, open int) {
	for _, p := range periods {
		if !p.open() {
			continue
		}
		open++
		principal += p.Principal
		if p.Status == "planned" {
			futureInterest += p.Interest
		} else {
			charged += p.remaining()
		}
	}
	return
}

// PreviewInstallmentSettlement reads what an early settlement would close. It suggests no actual amount: the bank's number
// is the user's to type.
func (s *Store) PreviewInstallmentSettlement(ctx context.Context, a Actor, req *financev1.PreviewInstallmentSettlementRequest) (*financev1.PreviewInstallmentSettlementResponse, error) {
	var out *financev1.PreviewInstallmentSettlementResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		plan, err := loadPlan(ctx, tx, a, req.GetPlanId(), false)
		if err != nil {
			return err
		}
		periods, err := loadPeriods(ctx, tx, plan.ID)
		if err != nil {
			return err
		}
		pr, fi, ch, n := settlementFigures(periods)
		out = &financev1.PreviewInstallmentSettlementResponse{RemainingPrincipalMinor: pr, RemainingFutureInterestMinor: fi, OpenPeriodCount: int32(n), ChargedUnpaidMinor: ch}
		return nil
	})
	return out, err
}

// SettleInstallmentPlan settles a plan early. Every amount is a named input and nothing is assumed equal to anything else:
// actual_settlement (what the bank demands) is checked against principal_settled + interest_billed + settlement_fee.
// The principal is NOT an expense again (it already was, or it is already in the balance): only the interest the bank
// still bills and the settlement fee are expenses. The cash moved bank -> card is actual - (the fee when it is paid from
// the bank, where it is its own expense). The open periods become cancelled; the plan, settled.
func (s *Store) SettleInstallmentPlan(ctx context.Context, a Actor, req *financev1.SettleInstallmentPlanRequest) (*financev1.SettleInstallmentPlanResponse, error) {
	if req.GetPrincipalSettledMinor() < 0 || req.GetInterestBilledMinor() < 0 || req.GetInterestWaivedMinor() < 0 || req.GetSettlementFeeMinor() < 0 || req.GetActualSettlementMinor() < 0 {
		return nil, invalidReason("amounts_negative", "the amounts cannot be negative")
	}
	feeTreat := treatmentName(req.GetSettlementFeeTreatment())
	if req.GetSettlementFeeMinor() > 0 && feeTreat != feeCard && feeTreat != feeBank {
		return nil, invalidReason("settle_fee_treatment", "the settlement fee is charged to the card or paid from the bank")
	}
	create, existing := req.GetCreate(), req.GetExistingTransactionId()
	if create != nil && existing != "" {
		return nil, invalidReason("settle_source_both", "create a transfer or link an existing one, not both")
	}
	date, err := s.pastDate(ctx, s.pool, a.WorkspaceID, req.GetSettledOn())
	if err != nil {
		return nil, err
	}
	var paidOn time.Time
	var note string
	if create != nil {
		if paidOn, err = s.pastDate(ctx, s.pool, a.WorkspaceID, create.GetPaidOn()); err != nil {
			return nil, err
		}
		if note, err = cleanNote(create.GetNote()); err != nil {
			return nil, err
		}
	}
	hash := hashReq(req, func(r *financev1.SettleInstallmentPlanRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "SettleInstallmentPlan", hash, func(tx pgx.Tx) (Result, error) {
		plan, err := loadPlan(ctx, tx, a, req.GetPlanId(), true)
		if err != nil {
			return nil, err
		}
		if err := plan.requireActive(); err != nil {
			return nil, err
		}
		periods, err := loadPeriods(ctx, tx, plan.ID)
		if err != nil {
			return nil, err
		}
		remaining, futureInterest, _, open := settlementFigures(periods)
		if open == 0 {
			return nil, precondition(ReasonPeriodNotOpen, "the plan has no open period to settle")
		}
		principal := req.GetPrincipalSettledMinor()
		if principal == 0 {
			principal = remaining
		}
		if principal > remaining {
			return nil, invalidReason("principal_over_remaining", "the principal settled is more than the remaining principal ("+itoa64(remaining)+")", "remaining", itoa64(remaining))
		}
		if req.GetInterestWaivedMinor() > futureInterest {
			return nil, invalidReason("interest_waived_over", "the interest waived is more than the remaining future interest ("+itoa64(futureInterest)+")", "remaining", itoa64(futureInterest))
		}
		if want := principal + req.GetInterestBilledMinor() + req.GetSettlementFeeMinor(); req.GetActualSettlementMinor() != want {
			return nil, precondition(ReasonSettlementMismatch, "the actual settlement is not principal + interest + fee ("+itoa64(want)+")").
				WithReason(ReasonSettlementMismatch, "expected", itoa64(want))
		}
		fee := req.GetSettlementFeeMinor()
		transferAmount := req.GetActualSettlementMinor()
		if feeTreat == feeBank {
			transferAmount -= fee
		}
		needSource := transferAmount > 0 || (fee > 0 && feeTreat == feeBank)
		if needSource && create == nil && existing == "" {
			return nil, invalidReason("settle_source_needed", "choose how the settlement is paid: create a transfer or link one")
		}
		ids := []string{plan.AccountID}
		if create != nil {
			ids = append(ids, create.GetFundingAccountId())
		}
		accts, err := lockWritable(ctx, tx, a, ids...)
		if err != nil {
			return nil, err
		}
		card := accts[plan.AccountID]
		var transferID any
		var allocated int64
		created := false
		var funding acct
		switch {
		case create != nil:
			funding = accts[create.GetFundingAccountId()]
			if funding.ID == "" || funding.Class != "asset" {
				return nil, invalidReason("pay_from_asset", "pay from a bank, wallet or cash account")
			}
			if transferAmount > 0 {
				id, err := postTransfer(ctx, tx, a, funding, card, transferAmount, paidOn, note)
				if err != nil {
					return nil, err
				}
				transferID, allocated, created = id, transferAmount, true
			}
		case existing != "":
			r, free, err := s.eligibleTransfer(ctx, tx, a, plan, existing)
			if err != nil {
				return nil, err
			}
			if transferAmount > free {
				return nil, precondition(ReasonOverAllocated, "the transfer has only "+itoa64(free)+" left to allocate").WithReason(ReasonOverAllocated, "left", itoa64(free))
			}
			if feeTreat == feeBank && fee > 0 {
				f, err := lockWritable(ctx, tx, a, r.FromID)
				if err != nil {
					return nil, err
				}
				funding = f[r.FromID]
			}
			if transferAmount > 0 {
				transferID, allocated = r.ID, transferAmount
			}
		}
		var interestTx, feeTx any
		if b := req.GetInterestBilledMinor(); b > 0 {
			ic, err := paymentCategory(ctx, tx, a.WorkspaceID, "expense", CatLoanInterest, "")
			if err != nil {
				return nil, err
			}
			id, err := postExpense(ctx, tx, a, card, b, date, "", []splitRow{{CategoryID: ic, Amount: b}})
			if err != nil {
				return nil, err
			}
			interestTx = id
		}
		if fee > 0 {
			fc, err := paymentCategory(ctx, tx, a.WorkspaceID, "expense", CatLoanFee, req.GetCategoryId())
			if err != nil {
				return nil, err
			}
			acc := card
			if feeTreat == feeBank {
				if funding.ID == "" || funding.Class != "asset" {
					return nil, invalidReason("fee_from_asset", "the fee is paid from a bank, wallet or cash account")
				}
				acc = funding
			}
			id, err := postExpense(ctx, tx, a, acc, fee, date, "", []splitRow{{CategoryID: fc, Amount: fee}})
			if err != nil {
				return nil, err
			}
			feeTx = id
		}
		var feeT any
		if fee > 0 {
			feeT = feeTreat
		}
		var sid string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_installment_settlements (workspace_id, plan_id, settled_on, principal_settled_minor, principal_waived_minor,
			interest_billed_minor, interest_waived_minor, fee_minor, fee_treatment, actual_settlement_minor, transfer_transaction_id, transfer_created,
			transfer_allocated_minor, interest_expense_tx_id, fee_expense_tx_id, created_by)
			VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11::uuid, $12, $13, $14::uuid, $15::uuid, $16::uuid) RETURNING id::text`,
			a.WorkspaceID, plan.ID, date, principal, remaining-principal, req.GetInterestBilledMinor(), req.GetInterestWaivedMinor(), fee, feeT,
			req.GetActualSettlementMinor(), transferID, created, allocated, interestTx, feeTx, a.UserID).Scan(&sid); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_plans SET status = 'settled', settled_at = now(), version = version + 1 WHERE id = $1::uuid`, plan.ID); err != nil {
			return nil, err
		}
		if err := recomputePlan(ctx, tx, plan.ID); err != nil {
			return nil, err
		}
		return Result{"plan": plan.ID, "settlement": sid}, useSubject(ctx, tx, a, "account", card.ID)
	})
	if err != nil {
		return nil, err
	}
	var out *financev1.SettleInstallmentPlanResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		v, err := s.planResult(ctx, tx, a, res["plan"])
		out = &financev1.SettleInstallmentPlanResponse{Plan: v, Settlement: v.GetSettlement(), Replayed: replayed}
		return err
	})
	return out, err
}

// UndoInstallmentSettlement reverses a settlement within the undo grace period: it voids the expenses and the transfer
// only when the settlement created them (a linked transfer is left as it was), and reopens the plan and its periods.
func (s *Store) UndoInstallmentSettlement(ctx context.Context, a Actor, req *financev1.UndoInstallmentSettlementRequest) (*financev1.UndoInstallmentSettlementResponse, error) {
	var out *financev1.UndoInstallmentSettlementResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		plan, err := loadPlan(ctx, tx, a, req.GetPlanId(), true)
		if err != nil {
			return err
		}
		st, err := loadSettlement(ctx, tx, plan.ID)
		if err != nil {
			return err
		}
		if st == nil {
			v, err := s.planResult(ctx, tx, a, plan.ID)
			out = &financev1.UndoInstallmentSettlementResponse{Plan: v, AlreadyApplied: true}
			return err
		}
		if !st.CanUndo {
			return precondition(ReasonUndoExpired, "it is too late to undo: the settlement stays")
		}
		var ids []string
		var voidTx []string
		for _, id := range []string{st.InterestTx, st.FeeTx} {
			if id != "" {
				voidTx = append(voidTx, id)
			}
		}
		if st.TransferCreated && st.TransferTx != "" {
			voidTx = append(voidTx, st.TransferTx)
		}
		for _, id := range voidTx {
			r, err := loadTxRow(ctx, tx, a.WorkspaceID, id, true)
			if err != nil {
				return err
			}
			ids = append(ids, accountIDsOf(r)...)
		}
		ids = append(ids, plan.AccountID)
		if _, err := lockWritable(ctx, tx, a, ids...); err != nil {
			return err
		}
		for _, id := range voidTx {
			if err := voidInternal(ctx, tx, a, id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_settlements SET voided_at = now() WHERE id = $1::uuid`, st.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_plans SET status = 'active', settled_at = NULL, version = version + 1 WHERE id = $1::uuid`, plan.ID); err != nil {
			return err
		}
		if err := recomputePlan(ctx, tx, plan.ID); err != nil {
			return err
		}
		v, err := s.planResult(ctx, tx, a, plan.ID)
		out = &financev1.UndoInstallmentSettlementResponse{Plan: v}
		return err
	})
	return out, err
}
