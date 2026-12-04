package store

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/huponx/gocommon/pagination"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// Installment plans. A plan is metadata + a schedule: nothing in this file posts a ledger entry by itself. Only the real
// transactions it creates or links (an expense, a transfer bank -> card) move balances. See V64 for the invariants.

// Reasons of the installments.
const (
	ReasonHasInstallment      = "has_installment"
	ReasonInstallmentPayment  = "installment_payment"
	ReasonOverAllocated       = "over_allocated"
	ReasonDuplicateAllocation = "duplicate_allocation"
	ReasonTransferNotEligible = "transfer_not_eligible"
	ReasonSettlementMismatch  = "settlement_mismatch"
	ReasonPlanNotActive       = "plan_not_active"
	ReasonPeriodNotOpen       = "period_not_open"
	feeIncluded               = "included_in_installment"
	feeCard                   = "charged_to_card"
	feeBank                   = "paid_from_bank"
	planBank                  = "bank_conversion"
	planMerchant              = "merchant"
	collUpfront               = "full_upfront"
	collMonthly               = "monthly_charges"
	maxInstallments           = 120
)

type planRow struct {
	ID, AccountID, ChargeAccountID, PlanType, Collection, Name, Currency, FeeKind, FeeTreatment string
	OriginalTx, FeeTx, Status, Note, CreatedBy                                                  string
	Principal, InterestTotal, Fee, Version, OpeningRemaining                                    int64
	InterestBps, Count, PaidCountImport                                                         int
	FirstDue, CreatedAt                                                                         time.Time
	Imported, NextBusinessDay                                                                   bool
}

const planCols = `pl.id::text, pl.account_id::text, COALESCE(pl.charge_account_id::text, ''), pl.plan_type, COALESCE(pl.collection_method, ''), pl.name,
	pl.currency, pl.fee_kind, pl.fee_treatment, COALESCE(pl.original_transaction_id::text, ''), COALESCE(pl.fee_transaction_id::text, ''), pl.status, pl.note,
	pl.created_by::text, pl.principal_minor, pl.interest_total_minor, pl.fee_minor, pl.version, COALESCE(pl.opening_remaining_minor, 0),
	COALESCE(pl.interest_bps, 0), pl.installment_count, COALESCE(pl.paid_count_at_import, 0), pl.first_due_on, pl.created_at, pl.imported, pl.next_business_day`

func scanPlan(row pgx.Row) (planRow, error) {
	var p planRow
	err := row.Scan(&p.ID, &p.AccountID, &p.ChargeAccountID, &p.PlanType, &p.Collection, &p.Name, &p.Currency, &p.FeeKind, &p.FeeTreatment,
		&p.OriginalTx, &p.FeeTx, &p.Status, &p.Note, &p.CreatedBy, &p.Principal, &p.InterestTotal, &p.Fee, &p.Version, &p.OpeningRemaining,
		&p.InterestBps, &p.Count, &p.PaidCountImport, &p.FirstDue, &p.CreatedAt, &p.Imported, &p.NextBusinessDay)
	return p, err
}

// monthly reports whether the merchant debits the plan month by month (no expense until a real charge).
func (p planRow) monthly() bool { return p.PlanType == planMerchant && p.Collection == collMonthly }

// inBalance reports whether the remaining principal of the plan is part of what the card owes.
func (p planRow) inBalance() bool { return !p.monthly() }

// loadPlan reads a plan whose card the caller can see; it can lock the row (before any sum is read, see loadAccount).
func loadPlan(ctx context.Context, tx pgx.Tx, a Actor, id string, lock bool) (planRow, error) {
	if lock {
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM finance_installment_plans WHERE workspace_id = $1 AND id::text = $2 FOR UPDATE`, a.WorkspaceID, id).Scan(&locked); err != nil {
			return planRow{}, notFoundOr(err, "installment plan")
		}
	}
	p, err := scanPlan(tx.QueryRow(ctx, `SELECT `+planCols+` FROM finance_installment_plans pl JOIN finance_accounts ac ON ac.id = pl.account_id
		WHERE pl.workspace_id = $1 AND pl.id::text = $3 AND `+canViewSQL("ac"), a.WorkspaceID, a.UserID, id))
	if err != nil {
		return planRow{}, notFoundOr(err, "installment plan")
	}
	return p, nil
}

type periodRow struct {
	ID, PlanID, ChargeTx, AccrualTx, Status                       string
	Seq                                                           int
	Due                                                           time.Time
	ChargedOn                                                     *time.Time
	Principal, Interest, Fee, AmountDue, DirectPaid, Paid, Waived int64
	Historical                                                    bool
}

const periodCols = `p.id::text, p.plan_id::text, p.seq, p.due_on, p.principal_minor, p.interest_minor, p.fee_minor, p.amount_due_minor, p.historical,
	p.charged_on, COALESCE(p.charge_transaction_id::text, ''), COALESCE(p.accrual_transaction_id::text, ''), p.direct_paid_minor, p.paid_minor,
	p.waived_minor, p.status`

func scanPeriod(row pgx.Row) (periodRow, error) {
	var p periodRow
	err := row.Scan(&p.ID, &p.PlanID, &p.Seq, &p.Due, &p.Principal, &p.Interest, &p.Fee, &p.AmountDue, &p.Historical, &p.ChargedOn, &p.ChargeTx,
		&p.AccrualTx, &p.DirectPaid, &p.Paid, &p.Waived, &p.Status)
	return p, err
}

// open reports whether the period still has something to pay.
func (p periodRow) open() bool {
	return p.Status == "planned" || p.Status == "charged" || p.Status == "partially_paid"
}

func (p periodRow) remaining() int64 {
	if !p.open() {
		return 0
	}
	return p.AmountDue - p.Paid - p.Waived
}

func loadPeriods(ctx context.Context, tx pgx.Tx, planID string) ([]periodRow, error) {
	rows, err := tx.Query(ctx, `SELECT `+periodCols+` FROM finance_installment_periods p WHERE p.plan_id = $1::uuid ORDER BY p.seq`, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []periodRow
	for rows.Next() {
		p, err := scanPeriod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// loadPeriod locks the plan of a period (then the period) and returns both.
func loadPeriod(ctx context.Context, tx pgx.Tx, a Actor, id string) (planRow, periodRow, error) {
	var planID string
	if err := tx.QueryRow(ctx, `SELECT plan_id::text FROM finance_installment_periods WHERE workspace_id = $1 AND id::text = $2`, a.WorkspaceID, id).Scan(&planID); err != nil {
		return planRow{}, periodRow{}, notFoundOr(err, "installment period")
	}
	plan, err := loadPlan(ctx, tx, a, planID, true)
	if err != nil {
		return planRow{}, periodRow{}, err
	}
	p, err := scanPeriod(tx.QueryRow(ctx, `SELECT `+periodCols+` FROM finance_installment_periods p WHERE p.id::text = $1 FOR UPDATE`, id))
	if err != nil {
		return planRow{}, periodRow{}, notFoundOr(err, "installment period")
	}
	return plan, p, nil
}

// recomputePeriod is the ONLY writer of paid_minor and status of a period. paid = the direct debit of a charge + the
// non-voided allocations. The status, in order: cancelled (the plan is cancelled or settled and the period is not fully
// paid or waived; what was paid is kept) -> fully covered: waived if something was waived, else paid -> partially_paid ->
// charged -> planned. Undoing a payment therefore restores the right earlier state.
func recomputePeriod(ctx context.Context, tx pgx.Tx, periodID string) error {
	var due, waived, direct, alloc int64
	var charged bool
	var planStatus string
	if err := tx.QueryRow(ctx, `SELECT p.amount_due_minor, p.waived_minor, p.direct_paid_minor, p.charged_on IS NOT NULL, pl.status,
		COALESCE((SELECT sum(x.amount_minor) FROM finance_installment_payments x WHERE x.period_id = p.id AND x.voided_at IS NULL), 0)::bigint
		FROM finance_installment_periods p JOIN finance_installment_plans pl ON pl.id = p.plan_id WHERE p.id = $1::uuid`, periodID).
		Scan(&due, &waived, &direct, &charged, &planStatus, &alloc); err != nil {
		return err
	}
	paid := direct + alloc
	full := paid+waived >= due
	status := "planned"
	switch {
	case (planStatus == "cancelled" || planStatus == "settled") && !full:
		status = "cancelled"
	case full && waived > 0:
		status = "waived"
	case full:
		status = "paid"
	case paid > 0:
		status = "partially_paid"
	case charged:
		status = "charged"
	}
	_, err := tx.Exec(ctx, `UPDATE finance_installment_periods SET paid_minor = $2, status = $3 WHERE id = $1::uuid`, periodID, paid, status)
	return err
}

func recomputePlan(ctx context.Context, tx pgx.Tx, planID string) error {
	rows, err := tx.Query(ctx, `SELECT id::text FROM finance_installment_periods WHERE plan_id = $1::uuid ORDER BY seq`, planID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := recomputePeriod(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// checkPlanInvariants holds I1-I3 of a plan (every period counted, cancelled and settled ones too).
func checkPlanInvariants(ctx context.Context, tx pgx.Tx, planID string) error {
	var bad bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (`+invariantSQL+` AND pl.id = $1::uuid)`, planID).Scan(&bad)
	if err != nil {
		return err
	}
	if bad {
		return invalidReason("schedule_sum", "the schedule does not add up to the plan")
	}
	return nil
}

// invariantSQL selects the plans (of the workspace $1, all when empty... callers add their own filter) that break I1-I3.
const invariantSQL = `SELECT 1 FROM finance_installment_plans pl WHERE
	(SELECT count(*) FROM finance_installment_periods p WHERE p.plan_id = pl.id) <> pl.installment_count
	OR (SELECT COALESCE(sum(p.principal_minor), 0) FROM finance_installment_periods p WHERE p.plan_id = pl.id) <> pl.principal_minor
	OR (SELECT COALESCE(sum(p.interest_minor), 0) FROM finance_installment_periods p WHERE p.plan_id = pl.id) <> pl.interest_total_minor
	OR (SELECT COALESCE(sum(p.fee_minor), 0) FROM finance_installment_periods p WHERE p.plan_id = pl.id) <> pl.fee_minor
	OR (pl.imported AND (SELECT COALESCE(sum(p.principal_minor), 0) FROM finance_installment_periods p WHERE p.plan_id = pl.id AND p.historical) + pl.opening_remaining_minor <> pl.principal_minor)
	OR (pl.imported AND (SELECT COALESCE(sum(p.principal_minor), 0) FROM finance_installment_periods p WHERE p.plan_id = pl.id AND NOT p.historical) <> pl.opening_remaining_minor)`

// ---- enums ----

func planTypeEnum(s string) financev1.InstallmentPlanType {
	switch s {
	case planBank:
		return financev1.InstallmentPlanType_INSTALLMENT_PLAN_TYPE_BANK_CONVERSION
	case planMerchant:
		return financev1.InstallmentPlanType_INSTALLMENT_PLAN_TYPE_MERCHANT
	}
	return financev1.InstallmentPlanType_INSTALLMENT_PLAN_TYPE_UNSPECIFIED
}

func collectionEnum(s string) financev1.InstallmentCollectionMethod {
	switch s {
	case collUpfront:
		return financev1.InstallmentCollectionMethod_INSTALLMENT_COLLECTION_METHOD_FULL_UPFRONT
	case collMonthly:
		return financev1.InstallmentCollectionMethod_INSTALLMENT_COLLECTION_METHOD_MONTHLY_CHARGES
	}
	return financev1.InstallmentCollectionMethod_INSTALLMENT_COLLECTION_METHOD_UNSPECIFIED
}

func treatmentEnum(s string) financev1.InstallmentFeeTreatment {
	switch s {
	case feeCard:
		return financev1.InstallmentFeeTreatment_INSTALLMENT_FEE_TREATMENT_CHARGED_TO_CARD
	case feeBank:
		return financev1.InstallmentFeeTreatment_INSTALLMENT_FEE_TREATMENT_PAID_FROM_BANK
	case feeIncluded:
		return financev1.InstallmentFeeTreatment_INSTALLMENT_FEE_TREATMENT_INCLUDED_IN_INSTALLMENT
	}
	return financev1.InstallmentFeeTreatment_INSTALLMENT_FEE_TREATMENT_UNSPECIFIED
}

func treatmentName(t financev1.InstallmentFeeTreatment) string {
	switch t {
	case financev1.InstallmentFeeTreatment_INSTALLMENT_FEE_TREATMENT_CHARGED_TO_CARD:
		return feeCard
	case financev1.InstallmentFeeTreatment_INSTALLMENT_FEE_TREATMENT_PAID_FROM_BANK:
		return feeBank
	case financev1.InstallmentFeeTreatment_INSTALLMENT_FEE_TREATMENT_INCLUDED_IN_INSTALLMENT:
		return feeIncluded
	}
	return ""
}

func planStatusEnum(s string) financev1.InstallmentPlanStatus {
	switch s {
	case "active":
		return financev1.InstallmentPlanStatus_INSTALLMENT_PLAN_STATUS_ACTIVE
	case "settled":
		return financev1.InstallmentPlanStatus_INSTALLMENT_PLAN_STATUS_SETTLED
	case "cancelled":
		return financev1.InstallmentPlanStatus_INSTALLMENT_PLAN_STATUS_CANCELLED
	}
	return financev1.InstallmentPlanStatus_INSTALLMENT_PLAN_STATUS_UNSPECIFIED
}

func periodStatusEnum(s string) financev1.InstallmentPeriodStatus {
	switch s {
	case "planned":
		return financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_PLANNED
	case "charged":
		return financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_CHARGED
	case "partially_paid":
		return financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_PARTIALLY_PAID
	case "paid":
		return financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_PAID
	case "waived":
		return financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_WAIVED
	case "cancelled":
		return financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_CANCELLED
	}
	return financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_UNSPECIFIED
}

// ---- views ----

type settlementRow struct {
	ID, PlanID, FeeTreatment, TransferTx, InterestTx, FeeTx                                   string
	SettledOn                                                                                 time.Time
	PrincipalSettled, PrincipalWaived, InterestBilled, InterestWaived, Fee, Actual, Allocated int64
	TransferCreated, CanUndo                                                                  bool
}

func loadSettlement(ctx context.Context, tx pgx.Tx, planID string) (*settlementRow, error) {
	var r settlementRow
	err := tx.QueryRow(ctx, `SELECT id::text, plan_id::text, COALESCE(fee_treatment, ''), COALESCE(transfer_transaction_id::text, ''),
		COALESCE(interest_expense_tx_id::text, ''), COALESCE(fee_expense_tx_id::text, ''), settled_on, principal_settled_minor, principal_waived_minor,
		interest_billed_minor, interest_waived_minor, fee_minor, actual_settlement_minor, transfer_allocated_minor, transfer_created,
		created_at > now() - make_interval(secs => $2)
		FROM finance_installment_settlements WHERE plan_id = $1::uuid AND voided_at IS NULL`, planID, UndoGrace.Seconds()).
		Scan(&r.ID, &r.PlanID, &r.FeeTreatment, &r.TransferTx, &r.InterestTx, &r.FeeTx, &r.SettledOn, &r.PrincipalSettled, &r.PrincipalWaived,
			&r.InterestBilled, &r.InterestWaived, &r.Fee, &r.Actual, &r.Allocated, &r.TransferCreated, &r.CanUndo)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return &r, err
}

func settlementProto(r *settlementRow) *financev1.InstallmentSettlement {
	if r == nil {
		return nil
	}
	return &financev1.InstallmentSettlement{
		Id: r.ID, PlanId: r.PlanID, SettledOn: formatDate(r.SettledOn), PrincipalSettledMinor: r.PrincipalSettled, PrincipalWaivedMinor: r.PrincipalWaived,
		InterestBilledMinor: r.InterestBilled, InterestWaivedMinor: r.InterestWaived, FeeMinor: r.Fee, FeeTreatment: treatmentEnum(r.FeeTreatment),
		ActualSettlementMinor: r.Actual, TransferTransactionId: r.TransferTx, TransferAllocatedMinor: r.Allocated,
		InterestExpenseTransactionId: r.InterestTx, FeeExpenseTransactionId: r.FeeTx, BalanceAdjustmentNeededMinor: r.PrincipalWaived, CanUndo: r.CanUndo,
	}
}

type allocRow struct {
	ID, PeriodID, TxID string
	Amount             int64
	CreatedAt          time.Time
}

func loadAllocations(ctx context.Context, tx pgx.Tx, planID string) ([]allocRow, error) {
	rows, err := tx.Query(ctx, `SELECT id::text, period_id::text, transaction_id::text, amount_minor, created_at FROM finance_installment_payments
		WHERE plan_id = $1::uuid AND voided_at IS NULL ORDER BY created_at, id`, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []allocRow
	for rows.Next() {
		var r allocRow
		if err := rows.Scan(&r.ID, &r.PeriodID, &r.TxID, &r.Amount, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func allocProto(planID string, r allocRow) *financev1.InstallmentAllocation {
	return &financev1.InstallmentAllocation{Id: r.ID, PlanId: planID, PeriodId: r.PeriodID, TransactionId: r.TxID, AmountMinor: r.Amount,
		CreatedAt: r.CreatedAt.UTC().Format(time.RFC3339)}
}

// planProto builds the view of a plan; the derived values (progress, remaining principal, due, overdue) are computed here
// and never stored.
func planProto(p planRow, periods []periodRow, allocs []allocRow, st *settlementRow, today time.Time) *financev1.InstallmentPlan {
	out := &financev1.InstallmentPlan{
		Id: p.ID, AccountId: p.AccountID, ChargeAccountId: p.ChargeAccountID, PlanType: planTypeEnum(p.PlanType), CollectionMethod: collectionEnum(p.Collection),
		Name: p.Name, Currency: p.Currency, PrincipalMinor: p.Principal, InterestTotalMinor: p.InterestTotal, InterestBps: int32(p.InterestBps), FeeMinor: p.Fee,
		FeeTreatment: treatmentEnum(p.FeeTreatment), InstallmentCount: int32(p.Count), FirstDueOn: formatDate(p.FirstDue), OriginalTransactionId: p.OriginalTx,
		FeeTransactionId: p.FeeTx, Imported: p.Imported, OpeningRemainingMinor: p.OpeningRemaining, PaidCountAtImport: int32(p.PaidCountImport),
		Status: planStatusEnum(p.Status), Note: p.Note, Version: p.Version, Settlement: settlementProto(st), NextBusinessDay: p.NextBusinessDay,
	}
	if p.FeeKind == "merchant" {
		out.FeeKind = financev1.InstallmentFeeKind_INSTALLMENT_FEE_KIND_MERCHANT
	} else {
		out.FeeKind = financev1.InstallmentFeeKind_INSTALLMENT_FEE_KIND_CONVERSION
	}
	byPeriod := map[string][]*financev1.InstallmentAllocation{}
	for _, r := range allocs {
		byPeriod[r.PeriodID] = append(byPeriod[r.PeriodID], allocProto(p.ID, r))
	}
	var nextSet bool
	for _, pr := range periods {
		pp := &financev1.InstallmentPeriod{
			Id: pr.ID, PlanId: p.ID, Seq: int32(pr.Seq), DueOn: formatDate(pr.Due), PrincipalMinor: pr.Principal, InterestMinor: pr.Interest, FeeMinor: pr.Fee,
			AmountDueMinor: pr.AmountDue, PaidMinor: pr.Paid, WaivedMinor: pr.Waived, RemainingMinor: pr.remaining(), Status: periodStatusEnum(pr.Status),
			Historical: pr.Historical, ChargeTransactionId: pr.ChargeTx, AccrualTransactionId: pr.AccrualTx, Allocations: byPeriod[pr.ID],
		}
		if pr.ChargedOn != nil {
			pp.ChargedOn = formatDate(*pr.ChargedOn)
		}
		switch {
		case pr.Status == "paid" || pr.Status == "waived" || pr.Historical:
			out.ProgressDone++
		case pr.Status == "cancelled" && p.Status == "settled":
			out.ProgressDone++ // closed by the settlement
		}
		if pr.open() {
			out.RemainingPrincipalMinor += pr.Principal
			pp.Due = !pr.Due.After(today)
			pp.Overdue = pr.Due.Before(today)
			if pp.Overdue {
				out.OverdueCount++
			}
			if !nextSet {
				nextSet = true
				out.NextDueOn, out.NextDueMinor = formatDate(pr.Due), pr.remaining()
			}
		}
		out.Periods = append(out.Periods, pp)
	}
	return out
}

// ---- reads ----

// GetInstallmentPlan returns one plan with its periods.
func (s *Store) GetInstallmentPlan(ctx context.Context, a Actor, req *financev1.GetInstallmentPlanRequest) (*financev1.GetInstallmentPlanResponse, error) {
	var out *financev1.GetInstallmentPlanResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		p, err := s.planViewAs(ctx, tx, a, req.GetPlanId())
		out = &financev1.GetInstallmentPlanResponse{Plan: p}
		return err
	})
	return out, err
}

// planViewAs is planView with today of the workspace of the actor.
func (s *Store) planViewAs(ctx context.Context, tx pgx.Tx, a Actor, id string) (*financev1.InstallmentPlan, error) {
	p, err := loadPlan(ctx, tx, a, id, false)
	if err != nil {
		return nil, err
	}
	periods, err := loadPeriods(ctx, tx, p.ID)
	if err != nil {
		return nil, err
	}
	allocs, err := loadAllocations(ctx, tx, p.ID)
	if err != nil {
		return nil, err
	}
	st, err := loadSettlement(ctx, tx, p.ID)
	if err != nil {
		return nil, err
	}
	today, err := s.workspaceToday(ctx, tx, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	return planProto(p, periods, allocs, st, today), nil
}

// ListInstallmentPlans lists the plans of the cards the caller can see, newest first. With account_id it also returns the
// breakdown of what that card owes: installment owed (the remaining principal of the plans whose principal is in the
// balance) + regular owed = the balance.
func (s *Store) ListInstallmentPlans(ctx context.Context, a Actor, req *financev1.ListInstallmentPlansRequest) (*financev1.ListInstallmentPlansResponse, error) {
	size, err := pagination.Size(req.GetPageSize())
	if err != nil {
		return nil, invalidDetail(err.Error())
	}
	var out *financev1.ListInstallmentPlansResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		q := `SELECT ` + planCols + ` FROM finance_installment_plans pl JOIN finance_accounts ac ON ac.id = pl.account_id
			WHERE pl.workspace_id = $1 AND ` + canViewSQL("ac")
		args := []any{a.WorkspaceID, a.UserID}
		add := func(v any) string {
			args = append(args, v)
			return "$" + itoa(len(args))
		}
		if id := req.GetAccountId(); id != "" {
			q += ` AND pl.account_id::text = ` + add(id)
		}
		switch req.GetStatus() {
		case financev1.InstallmentPlanStatus_INSTALLMENT_PLAN_STATUS_UNSPECIFIED:
		default:
			q += ` AND pl.status = ` + add(map[financev1.InstallmentPlanStatus]string{
				financev1.InstallmentPlanStatus_INSTALLMENT_PLAN_STATUS_ACTIVE:    "active",
				financev1.InstallmentPlanStatus_INSTALLMENT_PLAN_STATUS_SETTLED:   "settled",
				financev1.InstallmentPlanStatus_INSTALLMENT_PLAN_STATUS_CANCELLED: "cancelled"}[req.GetStatus()])
		}
		if tok := req.GetPageToken(); tok != "" {
			p, err := pagination.Decode(tok, 2)
			if err != nil {
				return invalidDetail("bad page token")
			}
			q += ` AND (pl.created_at, pl.id) < (` + microsToTime(add(p[0])) + `, ` + add(p[1]) + `::uuid)`
		}
		rows, err := tx.Query(ctx, q+` ORDER BY pl.created_at DESC, pl.id DESC LIMIT `+itoa(size+1), args...)
		if err != nil {
			return err
		}
		var plans []planRow
		for rows.Next() {
			p, err := scanPlan(rows)
			if err != nil {
				rows.Close()
				return err
			}
			plans = append(plans, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		out = &financev1.ListInstallmentPlansResponse{}
		if len(plans) > size {
			plans = plans[:size]
			last := plans[size-1]
			out.NextPageToken = pagination.Encode(micros(last.CreatedAt), last.ID)
		}
		today, err := s.workspaceToday(ctx, tx, a.WorkspaceID)
		if err != nil {
			return err
		}
		for _, p := range plans {
			periods, err := loadPeriods(ctx, tx, p.ID)
			if err != nil {
				return err
			}
			v := planProto(p, periods, nil, nil, today)
			v.Periods = nil // the list carries the derived values, the detail the periods
			out.Plans = append(out.Plans, v)
		}
		if id := req.GetAccountId(); id != "" {
			return s.cardBreakdown(ctx, tx, a, id, out)
		}
		return nil
	})
	return out, err
}

func (s *Store) cardBreakdown(ctx context.Context, tx pgx.Tx, a Actor, accountID string, out *financev1.ListInstallmentPlansResponse) error {
	card, err := loadAccount(ctx, tx, a, accountID, false)
	if err != nil {
		return err
	}
	if card.Class != "liability" {
		return nil
	}
	bal := card.balance()
	inst, future, err := installmentOwed(ctx, tx, card.ID, bal)
	if err != nil {
		return err
	}
	out.InstallmentOwedMinor, out.RegularOwedMinor, out.TotalOwedMinor = inst, bal-inst, bal
	out.FutureCommittedMinor = future
	if card.CreditLimit > 0 {
		out.CreditLimitMinor, out.AvailableMinor = card.CreditLimit, card.CreditLimit-bal
	}
	return nil
}

// installmentOwed is the part of the balance of a card that is installment principal still to pay (never more than the
// balance), and the monthly charges of merchant plans that are committed but not yet charged.
func installmentOwed(ctx context.Context, q querier, cardID string, bal int64) (inst, future int64, err error) {
	var inPlans int64
	if err := q.QueryRow(ctx, `SELECT
		COALESCE(sum(CASE WHEN NOT (pl.plan_type = 'merchant' AND pl.collection_method = 'monthly_charges') AND p.status IN ('planned', 'charged', 'partially_paid') THEN p.principal_minor END), 0)::bigint,
		COALESCE(sum(CASE WHEN pl.plan_type = 'merchant' AND pl.collection_method = 'monthly_charges' AND p.status = 'planned' THEN p.amount_due_minor END), 0)::bigint
		FROM finance_installment_plans pl JOIN finance_installment_periods p ON p.plan_id = pl.id
		WHERE pl.account_id = $1::uuid AND pl.status = 'active'`, cardID).Scan(&inPlans, &future); err != nil {
		return 0, 0, err
	}
	inst = inPlans
	if bal < 0 {
		inst = 0
	} else if inst > bal {
		inst = bal
	}
	return inst, future, nil
}

// ---- guards used by the other writes ----

// allocatedOn is how much of a transfer is applied to installments: the live allocations to periods plus the part a live
// settlement took. Both the periods and the settlement cap on it, under the lock of the transfer row.
func allocatedOn(ctx context.Context, tx pgx.Tx, transferID string) (int64, error) {
	var n int64
	err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT sum(amount_minor) FROM finance_installment_payments WHERE transaction_id = $1::uuid AND voided_at IS NULL), 0)::bigint
		+ COALESCE((SELECT sum(transfer_allocated_minor) FROM finance_installment_settlements WHERE transfer_transaction_id = $1::uuid AND voided_at IS NULL), 0)::bigint`, transferID).Scan(&n)
	return n, err
}

// installmentUse reports whether a transaction is the purchase, the fee, a charge or the expense of a settlement of a live
// plan: such a transaction is changed through the plan.
func installmentUse(ctx context.Context, tx pgx.Tx, id string) (bool, error) {
	var used bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM finance_installment_plans WHERE status <> 'cancelled' AND (original_transaction_id = $1::uuid OR fee_transaction_id = $1::uuid))
		OR EXISTS (SELECT 1 FROM finance_installment_periods WHERE charge_transaction_id = $1::uuid OR accrual_transaction_id = $1::uuid)
		OR EXISTS (SELECT 1 FROM finance_installment_settlements WHERE voided_at IS NULL AND (interest_expense_tx_id = $1::uuid OR fee_expense_tx_id = $1::uuid))`, id).Scan(&used)
	return used, err
}

// guardInstallmentTx refuses to void or change the money of a transaction an installment plan stands on. A transfer with
// live allocations stays until they are undone (ReasonLinkedTransaction); the other linked transactions are changed
// through their plan (ReasonHasInstallment). minAllocated: an edit that keeps the amount at or above what is allocated and
// the card as the destination is allowed (pass the new amount and destination; 0 and "" for a void).
func guardInstallmentTx(ctx context.Context, tx pgx.Tx, r txRow, newAmount int64, newTo string) error {
	if r.Type == "transfer" {
		n, err := allocatedOn(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		if n > 0 && (newAmount < n || newTo != r.ToID) {
			return precondition(ReasonInstallmentPayment, "this transfer is applied to installments: undo those payments first")
		}
		return nil
	}
	used, err := installmentUse(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if used {
		return precondition(ReasonHasInstallment, "this transaction belongs to an installment plan: change it through the plan")
	}
	return nil
}

// ---- create ----

func cleanPlanName(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" || utf8.RuneCountInString(v) > 100 {
		return "", invalidReason("name_length", "the name must have 1 to 100 characters")
	}
	return v, nil
}

// expenseSplits is the interest and the fee as the splits of one expense.
func expenseSplits(interest, fee int64, interestCat, feeCat string) []splitRow {
	var out []splitRow
	if interest > 0 {
		out = append(out, splitRow{CategoryID: interestCat, Amount: interest})
	}
	if fee > 0 {
		if len(out) == 1 && out[0].CategoryID == feeCat {
			out[0].Amount += fee
		} else {
			out = append(out, splitRow{CategoryID: feeCat, Amount: fee})
		}
	}
	return out
}

// postExpense writes a posted expense on an account (the transaction, its splits and its ledger entry). The caller holds
// the account lock and has checked the date is not in the future.
func postExpense(ctx context.Context, tx pgx.Tx, a Actor, acc acct, amount int64, date time.Time, note string, splits []splitRow) (string, error) {
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO finance_transactions (workspace_id, type, amount_minor, currency, occurred_on, note, paid_by, created_by, account_id, status)
		VALUES ($1, 'expense', $2, $3, $4, $5, $6::uuid, $6::uuid, $7::uuid, 'posted') RETURNING id::text`,
		a.WorkspaceID, amount, acc.Currency, date, note, a.UserID, acc.ID).Scan(&id); err != nil {
		return "", err
	}
	if err := insertSplits(ctx, tx, a.WorkspaceID, id, "expense", splits); err != nil {
		return "", err
	}
	row := txRow{ID: id, Type: "expense", Amount: amount, Date: date, AccountID: acc.ID}
	return id, postTxEntries(ctx, tx, a, row, map[string]acct{acc.ID: acc})
}

// postTransfer writes a posted transfer from -> to (both locked and writable, same currency).
func postTransfer(ctx context.Context, tx pgx.Tx, a Actor, from, to acct, amount int64, date time.Time, note string) (string, error) {
	if from.Currency != to.Currency {
		return "", precondition(ReasonCurrencyMismatch, "pay from an account in "+to.Currency)
	}
	if from.ID == to.ID {
		return "", invalidReason("two_accounts", "choose two different accounts")
	}
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO finance_transactions (workspace_id, type, amount_minor, currency, occurred_on, note, paid_by, created_by, from_account_id, to_account_id, status)
		VALUES ($1, 'transfer', $2, $3, $4, $5, $6::uuid, $6::uuid, $7::uuid, $8::uuid, 'posted') RETURNING id::text`,
		a.WorkspaceID, amount, from.Currency, date, note, a.UserID, from.ID, to.ID).Scan(&id); err != nil {
		return "", err
	}
	row := txRow{ID: id, Type: "transfer", Amount: amount, Date: date, FromID: from.ID, ToID: to.ID}
	return id, postTxEntries(ctx, tx, a, row, map[string]acct{from.ID: from, to.ID: to})
}

// voidInternal voids a transaction a plan made (its entries are reversed). The caller has locked its accounts.
func voidInternal(ctx context.Context, tx pgx.Tx, a Actor, id string) error {
	if refunded, err := hasRefunds(ctx, tx, id); err != nil {
		return err
	} else if refunded {
		return precondition(ReasonHasRefunds, "the purchase has refunds: void them first")
	}
	if _, err := tx.Exec(ctx, `UPDATE finance_transactions SET voided_at = now(), version = version + 1, updated_at = now() WHERE id = $1::uuid AND voided_at IS NULL`, id); err != nil {
		return err
	}
	_, err := reverseLinked(ctx, tx, a, "transaction_id", id)
	return err
}

// CreateInstallmentPlan creates a plan and its whole schedule. It posts no entry for the schedule: only the purchase of a
// merchant full_upfront plan (when created here) and the interest/fee when they are charged to the card or paid from a
// bank. A bank conversion links the expense that already is on the card; an imported plan links nothing and adds nothing:
// its remaining principal is already in the opening balance of the card.
func (s *Store) CreateInstallmentPlan(ctx context.Context, a Actor, req *financev1.CreateInstallmentPlanRequest) (*financev1.CreateInstallmentPlanResponse, error) {
	name, err := cleanPlanName(req.GetName())
	if err != nil {
		return nil, err
	}
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	var planType, coll string
	switch req.GetPlanType() {
	case financev1.InstallmentPlanType_INSTALLMENT_PLAN_TYPE_BANK_CONVERSION:
		planType = planBank
	case financev1.InstallmentPlanType_INSTALLMENT_PLAN_TYPE_MERCHANT:
		planType = planMerchant
	default:
		return nil, invalidReason("plan_type_required", "choose the type of the plan")
	}
	switch req.GetCollectionMethod() {
	case financev1.InstallmentCollectionMethod_INSTALLMENT_COLLECTION_METHOD_UNSPECIFIED:
	case financev1.InstallmentCollectionMethod_INSTALLMENT_COLLECTION_METHOD_FULL_UPFRONT:
		coll = collUpfront
	case financev1.InstallmentCollectionMethod_INSTALLMENT_COLLECTION_METHOD_MONTHLY_CHARGES:
		coll = collMonthly
	}
	if (planType == planBank) != (coll == "") {
		return nil, invalidReason("collection_required", "only a merchant plan has a collection method, and it needs one")
	}
	monthly := coll == collMonthly
	if monthly != (req.GetChargeAccountId() != "") {
		return nil, invalidReason("charge_account_required", "the account the merchant charges is needed for monthly charges, and only for them")
	}
	if req.GetInstallmentCount() < 2 || req.GetInstallmentCount() > maxInstallments {
		return nil, invalidReason("count_range", "the number of periods is from 2 to "+itoa(maxInstallments), "max", itoa(maxInstallments))
	}
	count := int(req.GetInstallmentCount())
	if req.GetPrincipalMinor() <= 0 || req.GetInterestTotalMinor() < 0 || req.GetFeeMinor() < 0 || req.GetInterestBps() < 0 {
		return nil, invalidReason("principal_amounts", "the principal must be above zero and the interest and the fee cannot be negative")
	}
	if req.GetFirstDueOn() == "" {
		return nil, invalidReason("first_due_required", "the first due date is required")
	}
	firstDue, err := s.parseDate(req.GetFirstDueOn())
	if err != nil {
		return nil, err
	}
	// the calendar is asked before the transaction opens: a call to another service must not hold a row lock
	var shift func(time.Time) time.Time
	incomplete := false
	if req.GetNextBusinessDay() {
		if shift, incomplete, err = s.dueShift(ctx, a.WorkspaceID, firstDue, count); err != nil {
			return nil, err
		}
	}
	treatment := treatmentName(req.GetFeeTreatment())
	if treatment == "" {
		treatment = feeIncluded
	}
	if (monthly || req.GetImported()) && treatment != feeIncluded && req.GetInterestTotalMinor()+req.GetFeeMinor() > 0 {
		return nil, invalidReason("fee_in_periods", "the interest and the fee of this plan are part of its periods")
	}
	if treatment == feeBank && req.GetInterestTotalMinor()+req.GetFeeMinor() > 0 && req.GetFeeAccountId() == "" {
		return nil, invalidReason("fee_account_required", "choose the account the interest and the fee are paid from")
	}
	feeKind := "conversion"
	if req.GetFeeKind() == financev1.InstallmentFeeKind_INSTALLMENT_FEE_KIND_MERCHANT {
		feeKind = "merchant"
	}
	if req.GetImported() {
		if monthly {
			return nil, invalidReason("monthly_no_import", "a plan of monthly charges cannot be imported")
		}
		if err := validateImport(count, int(req.GetPaidCount()), req.GetPrincipalMinor(), req.GetRemainingPrincipalMinor()); err != nil {
			return nil, err
		}
		if req.GetOriginalTransactionId() != "" || req.GetCreatePurchase() != nil {
			return nil, invalidReason("import_no_purchase", "an imported plan has no purchase to link")
		}
	} else {
		if req.GetPaidCount() != 0 || req.GetRemainingPrincipalMinor() != 0 {
			return nil, invalidReason("import_fields_only", "the periods paid and the remaining principal belong to an imported plan")
		}
		if req.GetPrincipalMinor() < int64(count) {
			return nil, invalidReason("principal_too_small", "the principal is too small for the number of periods")
		}
		switch {
		case planType == planBank && (req.GetOriginalTransactionId() == "" || req.GetCreatePurchase() != nil):
			return nil, invalidReason("conversion_needs_purchase", "a bank conversion converts a purchase that is already on the card: choose it")
		case monthly && (req.GetOriginalTransactionId() != "" || req.GetCreatePurchase() != nil):
			return nil, invalidReason("monthly_no_purchase", "a plan of monthly charges has no purchase: each charge is the expense")
		case planType == planMerchant && !monthly && (req.GetOriginalTransactionId() == "") == (req.GetCreatePurchase() == nil):
			return nil, invalidReason("purchase_choose", "choose the purchase of the plan, or create it")
		}
	}
	hash := hashReq(req, func(r *financev1.CreateInstallmentPlanRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "CreateInstallmentPlan", hash, func(tx pgx.Tx) (Result, error) {
		ids := []string{req.GetAccountId()}
		if monthly {
			ids = append(ids, req.GetChargeAccountId())
		}
		if treatment == feeBank && req.GetInterestTotalMinor()+req.GetFeeMinor() > 0 {
			ids = append(ids, req.GetFeeAccountId())
		}
		accts, err := lockWritable(ctx, tx, a, ids...)
		if err != nil {
			return nil, err
		}
		card := accts[req.GetAccountId()]
		if card.Type != "credit_card" {
			return nil, invalidReason("card_only", "an installment plan belongs to a credit card")
		}
		if monthly {
			ch := accts[req.GetChargeAccountId()]
			if ch.Currency != card.Currency {
				return nil, precondition(ReasonCurrencyMismatch, "the merchant charges an account in "+card.Currency)
			}
			if ch.ID != card.ID && ch.Class != "asset" {
				return nil, invalidReason("charge_account_kind", "the merchant charges this card, or a bank, wallet or cash account")
			}
		}
		today, err := s.workspaceToday(ctx, tx, a.WorkspaceID)
		if err != nil {
			return nil, err
		}
		var originalTx any
		var remainingOpening any
		var paidAtImport any
		if req.GetImported() {
			remainingOpening, paidAtImport = req.GetRemainingPrincipalMinor(), int(req.GetPaidCount())
			var taken int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(opening_remaining_minor), 0)::bigint FROM finance_installment_plans
				WHERE account_id = $1::uuid AND imported AND status = 'active'`, card.ID).Scan(&taken); err != nil {
				return nil, err
			}
			if taken+req.GetRemainingPrincipalMinor() > card.Opening {
				return nil, precondition("exceeds_opening", "the remaining principal of the imported plans is more than the amount the card owed when you started")
			}
		} else if id := req.GetOriginalTransactionId(); id != "" {
			r, err := loadTxRow(ctx, tx, a.WorkspaceID, id, true)
			if err != nil {
				return nil, err
			}
			if _, err := s.getTx(ctx, tx, a, r.ID); err != nil {
				return nil, err
			}
			if r.Type != "expense" || r.Status != statusPosted || r.VoidedAt != nil || r.AccountID != card.ID || r.PaymentID != "" {
				return nil, precondition(ReasonTransferNotEligible, "choose a posted expense of this card")
			}
			if req.GetPrincipalMinor() > r.Amount {
				return nil, invalidReason("principal_over_purchase", "the principal is more than the purchase")
			}
			if used, err := installmentUse(ctx, tx, r.ID); err != nil {
				return nil, err
			} else if used {
				return nil, precondition(ReasonHasInstallment, "the purchase belongs to another plan")
			}
			originalTx = r.ID
		}
		var planID string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_installment_plans (workspace_id, account_id, charge_account_id, plan_type, collection_method, name, currency,
			principal_minor, interest_total_minor, interest_bps, fee_minor, fee_kind, fee_treatment, installment_count, first_due_on, original_transaction_id,
			imported, opening_remaining_minor, paid_count_at_import, note, created_by, next_business_day)
			VALUES ($1, $2::uuid, NULLIF($3, '')::uuid, $4, NULLIF($5, ''), $6, $7, $8, $9, NULLIF($10, 0), $11, $12, $13, $14, $15, $16::uuid, $17, $18, $19, $20, $21::uuid, $22)
			RETURNING id::text`, a.WorkspaceID, card.ID, req.GetChargeAccountId(), planType, coll, name, card.Currency, req.GetPrincipalMinor(),
			req.GetInterestTotalMinor(), req.GetInterestBps(), req.GetFeeMinor(), feeKind, treatment, count, firstDue, originalTx, req.GetImported(),
			remainingOpening, paidAtImport, note, a.UserID, req.GetNextBusinessDay()).Scan(&planID); err != nil {
			return nil, err
		}
		sched := buildSchedule(scheduleInput{Count: count, FirstDue: firstDue, Principal: req.GetPrincipalMinor(), Interest: req.GetInterestTotalMinor(),
			Fee: req.GetFeeMinor(), Imported: req.GetImported(), PaidCount: int(req.GetPaidCount()), Remaining: req.GetRemainingPrincipalMinor(), Shift: shift})
		for _, p := range sched {
			var direct int64
			if p.Historical {
				direct = p.Principal // paid before the app: no payment row, no entry
			}
			if _, err := tx.Exec(ctx, `INSERT INTO finance_installment_periods (plan_id, workspace_id, seq, due_on, principal_minor, interest_minor, fee_minor,
				amount_due_minor, historical, direct_paid_minor) VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				planID, a.WorkspaceID, p.Seq, p.Due, p.Principal, p.Interest, p.Fee, p.Principal+p.Interest+p.Fee, p.Historical, direct); err != nil {
				return nil, err
			}
		}
		if err := recomputePlan(ctx, tx, planID); err != nil {
			return nil, err
		}
		if err := checkPlanInvariants(ctx, tx, planID); err != nil {
			return nil, err
		}
		// the one real expense of the plan, when it has one
		if planType == planMerchant && coll == collUpfront && req.GetCreatePurchase() != nil {
			cp := req.GetCreatePurchase()
			date := today
			if cp.GetOccurredOn() != "" {
				if date, err = s.parseDate(cp.GetOccurredOn()); err != nil {
					return nil, err
				}
			}
			if date.After(today) {
				return nil, invalidReason("purchase_future", "the purchase cannot be dated in the future")
			}
			splits, err := resolveSplits(ctx, tx, a.WorkspaceID, []*financev1.Split{{CategoryId: cp.GetCategoryId()}}, req.GetPrincipalMinor(), "expense", true)
			if err != nil {
				return nil, err
			}
			pn, err := cleanNote(cp.GetNote())
			if err != nil {
				return nil, err
			}
			id, err := postExpense(ctx, tx, a, card, req.GetPrincipalMinor(), date, pn, splits)
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE finance_installment_plans SET original_transaction_id = $2::uuid WHERE id = $1::uuid`, planID, id); err != nil {
				return nil, err
			}
		}
		if extra := req.GetInterestTotalMinor() + req.GetFeeMinor(); extra > 0 && (treatment == feeCard || treatment == feeBank) {
			acc := card
			if treatment == feeBank {
				acc = accts[req.GetFeeAccountId()]
				if acc.Class != "asset" || acc.Currency != card.Currency {
					return nil, invalidReason("fee_account_asset", "pay the interest and the fee from a bank, wallet or cash account in "+card.Currency, "currency", card.Currency)
				}
			}
			ic, err := paymentCategory(ctx, tx, a.WorkspaceID, "expense", CatLoanInterest, "")
			if err != nil {
				return nil, err
			}
			fc, err := paymentCategory(ctx, tx, a.WorkspaceID, "expense", CatLoanFee, req.GetFeeCategoryId())
			if err != nil {
				return nil, err
			}
			id, err := postExpense(ctx, tx, a, acc, extra, today, "", expenseSplits(req.GetInterestTotalMinor(), req.GetFeeMinor(), ic, fc))
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE finance_installment_plans SET fee_transaction_id = $2::uuid WHERE id = $1::uuid`, planID, id); err != nil {
				return nil, err
			}
		}
		return Result{"plan": planID}, useSubject(ctx, tx, a, "account", card.ID)
	})
	if err != nil {
		return nil, err
	}
	var out *financev1.CreateInstallmentPlanResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		p, err := s.planViewAs(ctx, tx, a, res["plan"])
		out = &financev1.CreateInstallmentPlanResponse{Plan: p, Replayed: replayed, CalendarIncomplete: incomplete}
		return err
	})
	return out, err
}

// UpdateInstallmentPlan changes the name and the note; never the amounts or the type.
func (s *Store) UpdateInstallmentPlan(ctx context.Context, a Actor, req *financev1.UpdateInstallmentPlanRequest) (*financev1.UpdateInstallmentPlanResponse, error) {
	name, err := cleanPlanName(req.GetName())
	if err != nil {
		return nil, err
	}
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	var out *financev1.UpdateInstallmentPlanResponse
	incomplete := false
	// the calendar is asked before the transaction opens, for the whole plan: a call to another service must not hold a
	// row lock. The plan is read once outside the lock only to know where its dates start; it is read again under the lock.
	var shift func(time.Time) time.Time
	if req.NextBusinessDay != nil && req.GetNextBusinessDay() {
		first, err := s.planFirstDue(ctx, a, req.GetPlanId())
		if err != nil {
			return nil, err
		}
		if shift, incomplete, err = s.dueShift(ctx, a.WorkspaceID, first.due, first.count); err != nil {
			return nil, err
		}
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		p, err := loadPlan(ctx, tx, a, req.GetPlanId(), true)
		if err != nil {
			return err
		}
		if p.Version != req.GetExpectedVersion() {
			return stale(p.Version)
		}
		if _, err := lockWritable(ctx, tx, a, p.AccountID); err != nil {
			return err
		}
		next := p.NextBusinessDay
		if req.NextBusinessDay != nil {
			next = req.GetNextBusinessDay()
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_plans SET name = $2, note = $3, next_business_day = $4, version = version + 1 WHERE id = $1::uuid`, p.ID, name, note, next); err != nil {
			return err
		}
		if next != p.NextBusinessDay {
			if !next {
				shift = nil
			}
			if err := reshiftPeriods(ctx, tx, p, shift); err != nil {
				return err
			}
			if err := checkPlanInvariants(ctx, tx, p.ID); err != nil {
				return err
			}
		}
		v, err := s.planViewAs(ctx, tx, a, p.ID)
		out = &financev1.UpdateInstallmentPlanResponse{Plan: v, CalendarIncomplete: incomplete}
		return err
	})
	return out, err
}

// planFirstDue reads where the due dates of a plan start (the first period that is not historical) and how many periods
// it has, for the calendar range of an update.
func (s *Store) planFirstDue(ctx context.Context, a Actor, planID string) (struct {
	due   time.Time
	count int
}, error) {
	var out struct {
		due   time.Time
		count int
	}
	err := s.pool.QueryRow(ctx, `SELECT first_due_on, installment_count FROM finance_installment_plans WHERE workspace_id = $1 AND id::text = $2`, a.WorkspaceID, planID).Scan(&out.due, &out.count)
	return out, notFoundOr(err, "installment plan")
}

// reshiftPeriods sets the due date of the periods that are still untouched (not historical, nothing paid or charged, still
// planned) to the nominal date, moved to a working day when shift is not nil. A date that changes is notified again.
func reshiftPeriods(ctx context.Context, tx pgx.Tx, p planRow, shift func(time.Time) time.Time) error {
	k := 0
	if p.Imported {
		k = p.PaidCountImport
	}
	rows, err := tx.Query(ctx, `SELECT id::text, seq, due_on FROM finance_installment_periods
		WHERE plan_id = $1::uuid AND NOT historical AND status = 'planned' AND paid_minor = 0 AND direct_paid_minor = 0 AND waived_minor = 0
		AND charge_transaction_id IS NULL AND accrual_transaction_id IS NULL ORDER BY seq`, p.ID)
	if err != nil {
		return err
	}
	type change struct {
		id  string
		due time.Time
	}
	var changes []change
	for rows.Next() {
		var id string
		var seq int
		var due time.Time
		if err := rows.Scan(&id, &seq, &due); err != nil {
			rows.Close()
			return err
		}
		if want := periodDue(p.FirstDue, seq, k, shift); !want.Equal(due) {
			changes = append(changes, change{id, want})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range changes {
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_periods SET due_on = $2, due_notified_at = NULL, overdue_notified_at = NULL WHERE id = $1::uuid`, c.id, c.due); err != nil {
			return err
		}
	}
	return nil
}

// CancelInstallmentPlan cancels a plan: its open periods are cancelled and the purchase is released. Nothing is deleted or
// reversed (a plan with linked transactions is never hard-deleted). Idempotent by state.
func (s *Store) CancelInstallmentPlan(ctx context.Context, a Actor, req *financev1.CancelInstallmentPlanRequest) (*financev1.CancelInstallmentPlanResponse, error) {
	var out *financev1.CancelInstallmentPlanResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		p, err := loadPlan(ctx, tx, a, req.GetPlanId(), true)
		if err != nil {
			return err
		}
		if p.Status == "cancelled" {
			v, err := s.planViewAs(ctx, tx, a, p.ID)
			out = &financev1.CancelInstallmentPlanResponse{Plan: v, AlreadyApplied: true}
			return err
		}
		if p.Status != "active" {
			return precondition(ReasonPlanNotActive, "a settled plan cannot be cancelled: undo the settlement first")
		}
		if _, err := lockWritable(ctx, tx, a, p.AccountID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_plans SET status = 'cancelled', cancelled_at = now(), version = version + 1 WHERE id = $1::uuid`, p.ID); err != nil {
			return err
		}
		if err := recomputePlan(ctx, tx, p.ID); err != nil {
			return err
		}
		v, err := s.planViewAs(ctx, tx, a, p.ID)
		out = &financev1.CancelInstallmentPlanResponse{Plan: v}
		return err
	})
	return out, err
}
