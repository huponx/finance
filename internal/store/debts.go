package store

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/huponx/finance/internal/ledger"
	"github.com/huponx/gocommon/pagination"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// A debt is between people (a friend, a relative): the counterparty is a name. Outstanding principal is computed, never
// stored: principal + adjustments - the principal of the payments that are not voided. Creating a debt moves money (a
// ledger entry) but is neither an income nor an expense; of a payment only the interest and the fee are.

const outstandingSQL = `(d.principal_minor + COALESCE((SELECT sum(x.delta_minor) FROM finance_debt_adjustments x WHERE x.debt_id = d.id), 0)
	- COALESCE((SELECT sum(p.principal_minor) FROM finance_debt_payments p WHERE p.debt_id = d.id AND p.voided_at IS NULL), 0))::bigint`

const debtCols = `d.id::text, d.kind, d.counterparty, d.currency, d.principal_minor, d.opened_on, d.due_on, d.account_id::text, d.note, d.version, d.voided_at,
	` + outstandingSQL + `,
	COALESCE((SELECT sum(p.principal_minor) FROM finance_debt_payments p WHERE p.debt_id = d.id AND p.voided_at IS NULL), 0)::bigint,
	COALESCE((SELECT sum(p.interest_minor) FROM finance_debt_payments p WHERE p.debt_id = d.id AND p.voided_at IS NULL), 0)::bigint,
	COALESCE((SELECT sum(p.fee_minor) FROM finance_debt_payments p WHERE p.debt_id = d.id AND p.voided_at IS NULL), 0)::bigint,
	d.created_at, d.existing, d.paid_before_minor, d.workspace_id::text, ` + overdueDateSQL + `, ` + loanColumns

type debtRow struct {
	ID, Kind, Counterparty, Currency, AccountID, Note    string
	Principal, Version, Outstanding, Paid, Interest, Fee int64
	Opened                                               time.Time
	Due                                                  *time.Time
	VoidedAt                                             *time.Time
	CreatedAt                                            time.Time
	// Existing: it began before the app; its principal is what remained, no lend/borrow entry was posted.
	Existing bool
	// PaidBefore: principal paid back before the app; display only.
	PaidBefore int64
	Workspace  string
	// OverdueOn is the date the debt is due: the earliest period of a loan not paid in full, else due_on.
	OverdueOn       *time.Time
	NextBusinessDay bool
	// Loan is nil for a debt that is not paid monthly.
	Loan *loanRow
}

func scanDebt(row pgx.Row) (debtRow, error) {
	var d debtRow
	var ls loanScan
	dest := []any{&d.ID, &d.Kind, &d.Counterparty, &d.Currency, &d.Principal, &d.Opened, &d.Due, &d.AccountID, &d.Note, &d.Version, &d.VoidedAt,
		&d.Outstanding, &d.Paid, &d.Interest, &d.Fee, &d.CreatedAt, &d.Existing, &d.PaidBefore, &d.Workspace, &d.OverdueOn}
	if err := row.Scan(append(dest, ls.dest()...)...); err != nil {
		return d, err
	}
	d.NextBusinessDay, d.Loan = ls.nbd, ls.row()
	return d, nil
}

func (s *Store) debtProto(d debtRow) *financev1.Debt {
	p := &financev1.Debt{
		Id: d.ID, Counterparty: d.Counterparty, Currency: d.Currency, PrincipalMinor: d.Principal, OpenedOn: formatDate(d.Opened),
		AccountId: d.AccountID, Note: d.Note, OutstandingMinor: d.Outstanding, PrincipalPaidMinor: d.Paid, InterestMinor: d.Interest,
		FeeMinor: d.Fee, Version: d.Version, PaidBeforeMinor: d.PaidBefore, NextBusinessDay: d.NextBusinessDay, Loan: loanProto(d.Loan, nil),
	}
	if d.Kind == "lend" {
		p.Kind = financev1.DebtKind_DEBT_KIND_LEND
	} else {
		p.Kind = financev1.DebtKind_DEBT_KIND_BORROW
	}
	if d.Due != nil {
		p.DueOn = formatDate(*d.Due)
	}
	today := s.now().UTC().Truncate(24 * time.Hour)
	switch {
	case d.VoidedAt != nil:
		p.Status = financev1.DebtStatus_DEBT_STATUS_VOIDED
	case d.Outstanding == 0:
		p.Status = financev1.DebtStatus_DEBT_STATUS_SETTLED
	case d.OverdueOn != nil && d.OverdueOn.Before(today):
		p.Status = financev1.DebtStatus_DEBT_STATUS_OVERDUE
	default:
		p.Status = financev1.DebtStatus_DEBT_STATUS_OPEN
	}
	return p
}

// loadDebt reads a debt the caller can see (through its account); it can lock the row.
func loadDebt(ctx context.Context, tx pgx.Tx, a Actor, id string, lock bool) (debtRow, error) {
	// Lock first, read the outstanding in the next statement (see loadAccount): it is a sum over other rows.
	if lock {
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM finance_debts WHERE workspace_id = $1 AND id::text = $2 FOR UPDATE`, a.WorkspaceID, id).Scan(&locked); err != nil {
			return debtRow{}, notFoundOr(err, "debt")
		}
	}
	q := `SELECT ` + debtCols + ` FROM finance_debts d JOIN finance_accounts ac ON ac.id = d.account_id
		WHERE d.workspace_id = $1 AND d.id::text = $3 AND ` + canViewSQL("ac")
	d, err := scanDebt(tx.QueryRow(ctx, q, a.WorkspaceID, a.UserID, id))
	if err != nil {
		return debtRow{}, notFoundOr(err, "debt")
	}
	return d, nil
}

func cleanCounterparty(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" || utf8.RuneCountInString(v) > 100 {
		return "", invalid("the counterparty must have 1 to 100 characters")
	}
	return v, nil
}

func (s *Store) optDate(v string) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	d, err := s.parseDate(v)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// CreateDebt opens a lend (a receivable) or a borrow (a payable) and posts its entry on the account.
func (s *Store) CreateDebt(ctx context.Context, a Actor, req *financev1.CreateDebtRequest) (*financev1.CreateDebtResponse, error) {
	kind := "borrow"
	ev := ledger.EvBorrow
	switch req.GetKind() {
	case financev1.DebtKind_DEBT_KIND_LEND:
		kind, ev = "lend", ledger.EvLend
	case financev1.DebtKind_DEBT_KIND_BORROW:
	default:
		return nil, invalid("choose lend or borrow")
	}
	cp, err := cleanCounterparty(req.GetCounterparty())
	if err != nil {
		return nil, err
	}
	if req.GetPrincipalMinor() <= 0 {
		return nil, invalid("the amount must be above zero")
	}
	opened, err := s.parseDate(req.GetOpenedOn())
	if err != nil {
		return nil, err
	}
	due, err := s.optDate(req.GetDueOn())
	if err != nil {
		return nil, err
	}
	if due != nil && due.Before(opened) {
		return nil, invalid("the due date is before the day it was opened")
	}
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	if len(req.GetSchedule()) > 120 {
		return nil, invalidReason("schedule_too_long", "a schedule has at most 120 rows")
	}
	if len(req.GetSchedule()) > 0 && !req.GetExisting() {
		return nil, invalidReason("schedule_needs_existing", "a schedule belongs to a debt that already existed")
	}
	if req.GetPaidBeforeMinor() < 0 {
		return nil, invalid("the amount paid before cannot be negative")
	}
	if req.GetPaidBeforeMinor() > 0 && !req.GetExisting() {
		return nil, invalidReason("paid_before_needs_existing", "an amount paid before belongs to a debt that already existed")
	}
	// a loan paid monthly: its terms give the schedule and the due date of the debt is the one of its last period
	var loan loanInput
	var shift func(time.Time) time.Time
	incomplete := false
	hasLoan := req.GetLoan() != nil
	if hasLoan {
		if len(req.GetSchedule()) > 0 {
			return nil, invalidReason("loan_and_schedule", "a loan has its own schedule")
		}
		if loan, err = s.parseLoan(req.GetLoan()); err != nil {
			return nil, err
		}
		if !req.GetExisting() && (loan.Terms.FromContract || loan.Terms.PaidPeriods > 0) {
			return nil, invalidReason("loan_needs_existing", "the periods already paid belong to a loan that already existed")
		}
		if shift, incomplete, err = s.loanShift(ctx, a.WorkspaceID, req.GetLoan().GetNextBusinessDay(), loan.Terms.FirstDue, loan.Terms.Term); err != nil {
			return nil, err
		}
		due = nil
	} else if due, incomplete, err = s.shiftDate(ctx, a.WorkspaceID, req.GetNextBusinessDay(), due); err != nil {
		return nil, err
	}
	type schedRow struct {
		due       time.Time
		principal int64
	}
	var sched []schedRow
	var schedTotal int64
	for _, r := range req.GetSchedule() {
		d, err := s.parseDate(r.GetDueOn())
		if err != nil || r.GetDueOn() == "" {
			return nil, invalidReason("schedule_row_date", "a schedule row needs a due date (YYYY-MM-DD)")
		}
		if r.GetPrincipalMinor() <= 0 {
			return nil, invalidReason("schedule_row_amount", "a schedule row needs an amount above zero")
		}
		sched = append(sched, schedRow{d, r.GetPrincipalMinor()})
		schedTotal += r.GetPrincipalMinor()
	}
	if schedTotal > req.GetPrincipalMinor() {
		return nil, invalidReason("schedule_over_principal", "the schedule is more than the remaining principal")
	}
	hash := hashReq(req, func(r *financev1.CreateDebtRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "CreateDebt", hash, func(tx pgx.Tx) (Result, error) {
		acc, err := loadAccount(ctx, tx, a, req.GetAccountId(), true)
		if err != nil {
			return nil, err
		}
		if err := acc.requireWritable(); err != nil {
			return nil, err
		}
		if _, _, err := ledger.Side(ledger.Class(acc.Class), ev); err != nil {
			return nil, invalid("a debt of a person goes through a cash, bank or wallet account, not a credit card")
		}
		if err := checkPayAccount(ctx, tx, a, loan.PayAccount, acc.Currency); err != nil {
			return nil, err
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_debts (workspace_id, kind, counterparty, currency, principal_minor, opened_on, due_on, account_id, note, created_by, existing, paid_before_minor, next_business_day)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::uuid, $9, $10::uuid, $11, $12, $13) RETURNING id::text`,
			a.WorkspaceID, kind, cp, acc.Currency, req.GetPrincipalMinor(), opened, due, acc.ID, note, a.UserID, req.GetExisting(), req.GetPaidBeforeMinor(),
			req.GetNextBusinessDay() && !hasLoan).Scan(&id); err != nil {
			return nil, err
		}
		if hasLoan {
			t := loan.Terms
			t.Disbursed = opened
			// the schedule starts from the principal, or from the contract (what remains plus what was paid) of a loan that
			// existed; the first period by days is for a loan that starts with its first period
			base := req.GetPrincipalMinor()
			var opening *int64
			if req.GetExisting() {
				liftToContract(&t, base+req.GetPaidBeforeMinor(), base)
			}
			if t.FromContract {
				base += req.GetPaidBeforeMinor()
				if StartBalance(base, t) != req.GetPrincipalMinor() {
					rem := req.GetPrincipalMinor()
					opening = &rem
				}
				t.OpeningRemaining = req.GetPrincipalMinor()
			} else if req.GetExisting() {
				t.Prorate = false
			}
			if err := checkStepDates(t.Steps, t.FromContract, s.now().UTC().Truncate(24*time.Hour)); err != nil {
				return nil, err
			}
			if err := s.setLoan(ctx, tx, id, loan, t, base, opening, req.GetLoan().GetNextBusinessDay()); err != nil {
				return nil, err
			}
			if err := insertRateSteps(ctx, tx, a.WorkspaceID, id, t.Steps); err != nil {
				return nil, err
			}
			got, err := loadDebt(ctx, tx, a, id, false)
			if err != nil {
				return nil, err
			}
			if err := s.rebuildSchedule(ctx, tx, got, shift); err != nil {
				return nil, err
			}
		}
		// a debt that existed before the app moved its money before it: nothing is posted, the balance of the account is
		// what the user says it is now
		if !req.GetExisting() {
			if _, err := post(ctx, tx, a, acc, ev, req.GetPrincipalMinor(), opened, link{DebtID: id}, ""); err != nil {
				return nil, err
			}
		}
		for i, r := range sched {
			if _, err := tx.Exec(ctx, `INSERT INTO finance_debt_schedule (debt_id, workspace_id, seq, due_on, principal_minor) VALUES ($1::uuid, $2, $3, $4, $5)`,
				id, a.WorkspaceID, i+1, r.due, r.principal); err != nil {
				return nil, err
			}
		}
		return Result{"debt": id}, useSubject(ctx, tx, a, "account", acc.ID)
	})
	if err != nil {
		return nil, err
	}
	d, err := s.GetDebt(ctx, a, &financev1.GetDebtRequest{DebtId: res["debt"]})
	if err != nil {
		return nil, err
	}
	return &financev1.CreateDebtResponse{Debt: d.Debt, Replayed: replayed, CalendarIncomplete: incomplete}, nil
}

// GetDebt returns one debt.
func (s *Store) GetDebt(ctx context.Context, a Actor, req *financev1.GetDebtRequest) (*financev1.GetDebtResponse, error) {
	var out *financev1.GetDebtResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		d, err := loadDebt(ctx, tx, a, req.GetDebtId(), false)
		if err != nil {
			return err
		}
		p, err := s.debtDetail(ctx, tx, a, d)
		out = &financev1.GetDebtResponse{Debt: p}
		return err
	})
	return out, err
}

// ListDebts lists the debts of the accounts the caller can see, newest first, with the outstanding totals per currency.
func (s *Store) ListDebts(ctx context.Context, a Actor, req *financev1.ListDebtsRequest) (*financev1.ListDebtsResponse, error) {
	size, err := pagination.Size(req.GetPageSize())
	if err != nil {
		return nil, invalid(err.Error())
	}
	q := `SELECT ` + debtCols + ` FROM finance_debts d JOIN finance_accounts ac ON ac.id = d.account_id
		WHERE d.workspace_id = $1 AND ` + canViewSQL("ac")
	args := []any{a.WorkspaceID, a.UserID}
	add := func(v any) string {
		args = append(args, v)
		return "$" + itoa(len(args))
	}
	switch req.GetKind() {
	case financev1.DebtKind_DEBT_KIND_LEND:
		q += ` AND d.kind = 'lend'`
	case financev1.DebtKind_DEBT_KIND_BORROW:
		q += ` AND d.kind = 'borrow'`
	}
	if c := strings.TrimSpace(req.GetCounterparty()); c != "" {
		q += ` AND d.counterparty ILIKE ` + add("%"+escapeLike(c)+"%")
	}
	today := s.now().UTC().Truncate(24 * time.Hour)
	switch req.GetStatus() {
	case financev1.DebtStatus_DEBT_STATUS_VOIDED:
		q += ` AND d.voided_at IS NOT NULL`
	case financev1.DebtStatus_DEBT_STATUS_SETTLED:
		q += ` AND d.voided_at IS NULL AND ` + outstandingSQL + ` = 0`
	case financev1.DebtStatus_DEBT_STATUS_OVERDUE:
		q += ` AND d.voided_at IS NULL AND ` + outstandingSQL + ` > 0 AND ` + overdueDateSQL + ` < ` + add(today)
	case financev1.DebtStatus_DEBT_STATUS_OPEN:
		q += ` AND d.voided_at IS NULL AND ` + outstandingSQL + ` > 0 AND (` + overdueDateSQL + ` IS NULL OR ` + overdueDateSQL + ` >= ` + add(today) + `)`
	default:
		q += ` AND d.voided_at IS NULL`
	}
	if tok := req.GetPageToken(); tok != "" {
		p, err := pagination.Decode(tok, 3)
		if err != nil {
			return nil, invalid("bad page token")
		}
		q += ` AND (d.opened_on, d.created_at, d.id) < (` + add(p[0]) + `::date, ` + microsToTime(add(p[1])) + `, ` + add(p[2]) + `::uuid)`
	}
	// a day has no time: within it the one entered last is first (the id only breaks a tie)
	q += ` ORDER BY d.opened_on DESC, d.created_at DESC, d.id DESC LIMIT ` + itoa(size+1)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	out := &financev1.ListDebtsResponse{}
	var listed []debtRow
	for rows.Next() {
		d, err := scanDebt(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		listed = append(listed, d)
		out.Debts = append(out.Debts, s.debtProto(d))
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	if len(out.Debts) > size {
		out.Debts = out.Debts[:size]
		last := listed[size-1]
		out.NextPageToken = pagination.Encode(formatDate(last.Opened), micros(last.CreatedAt), last.ID)
	}
	if err := s.attachNextPeriods(ctx, s.pool, a, out.Debts); err != nil {
		return nil, err
	}
	rec, pay, err := s.debtTotals(ctx, s.pool, a, false)
	if err != nil {
		return nil, wrapDB(err)
	}
	out.Receivables, out.Payables = moneyList(rec), moneyList(pay)
	return out, nil
}

// debtTotals is the outstanding principal of the open debts per currency: receivables (lend) and payables (borrow). With
// overview it counts the family overview scope, otherwise the debts the caller can see.
func (s *Store) debtTotals(ctx context.Context, q querier, a Actor, overview bool) (map[string]int64, map[string]int64, error) {
	scope := canViewSQL("ac")
	args := []any{a.WorkspaceID, a.UserID}
	if overview {
		scope = overviewSQL("ac", a.Family())
		args = []any{a.WorkspaceID}
	}
	rows, err := q.Query(ctx, `SELECT d.kind, d.currency, sum(`+outstandingSQL+`)::bigint FROM finance_debts d JOIN finance_accounts ac ON ac.id = d.account_id
		WHERE d.workspace_id = $1 AND d.voided_at IS NULL AND `+scope+` GROUP BY d.kind, d.currency`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	rec, pay := map[string]int64{}, map[string]int64{}
	for rows.Next() {
		var kind, cur string
		var amount int64
		if err := rows.Scan(&kind, &cur, &amount); err != nil {
			return nil, nil, err
		}
		if kind == "lend" {
			rec[cur] += amount
		} else {
			pay[cur] += amount
		}
	}
	return rec, pay, rows.Err()
}

// UpdateDebt changes the counterparty, the due date, the note and whether due dates move to a working day (and the default
// account of a loan); never the amounts. The due date of a loan is the one of its last period: it is not typed.
func (s *Store) UpdateDebt(ctx context.Context, a Actor, req *financev1.UpdateDebtRequest) (*financev1.UpdateDebtResponse, error) {
	cp, err := cleanCounterparty(req.GetCounterparty())
	if err != nil {
		return nil, err
	}
	due, err := s.optDate(req.GetDueOn())
	if err != nil {
		return nil, err
	}
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	// the calendar is asked before the transaction opens; the debt is read again under the lock
	var first *time.Time
	var term *int32
	var nbd bool
	if err := s.pool.QueryRow(ctx, `SELECT first_due_on, term_months, next_business_day FROM finance_debts WHERE workspace_id = $1 AND id::text = $2`,
		a.WorkspaceID, req.GetDebtId()).Scan(&first, &term, &nbd); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, wrapDB(err)
	}
	if req.NextBusinessDay != nil {
		nbd = req.GetNextBusinessDay()
	}
	var shift func(time.Time) time.Time
	incomplete := false
	if first != nil && term != nil {
		if shift, incomplete, err = s.loanShift(ctx, a.WorkspaceID, nbd, *first, int(*term)); err != nil {
			return nil, err
		}
	} else if due, incomplete, err = s.shiftDate(ctx, a.WorkspaceID, nbd, due); err != nil {
		return nil, err
	}
	var out *financev1.UpdateDebtResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		d, err := loadDebt(ctx, tx, a, req.GetDebtId(), true)
		if err != nil {
			return err
		}
		if d.Version != req.GetExpectedVersion() {
			return stale(d.Version)
		}
		if d.VoidedAt != nil {
			return precondition("voided", "the debt is voided")
		}
		if d.Loan != nil {
			if _, err := tx.Exec(ctx, `UPDATE finance_debts SET counterparty = $2, note = $3, next_business_day = $4, version = version + 1 WHERE id = $1::uuid`, d.ID, cp, note, nbd); err != nil {
				return err
			}
			if req.PayAccountId != nil {
				if err := checkPayAccount(ctx, tx, a, req.GetPayAccountId(), d.Currency); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE finance_debts SET pay_account_id = NULLIF($2, '')::uuid WHERE id = $1::uuid`, d.ID, req.GetPayAccountId()); err != nil {
					return err
				}
			}
			if nbd != d.NextBusinessDay {
				got, err := loadDebt(ctx, tx, a, d.ID, false)
				if err != nil {
					return err
				}
				if err := s.rebuildSchedule(ctx, tx, got, shift); err != nil {
					return err
				}
			}
		} else {
			if req.PayAccountId != nil && req.GetPayAccountId() != "" {
				return invalidReason("not_loan", "the default account belongs to a loan paid monthly")
			}
			if due != nil && due.Before(d.Opened) {
				return invalid("the due date is before the day it was opened")
			}
			if _, err := tx.Exec(ctx, `UPDATE finance_debts SET counterparty = $2, due_on = $3, note = $4, next_business_day = $5, version = version + 1 WHERE id = $1::uuid`, d.ID, cp, due, note, nbd); err != nil {
				return err
			}
		}
		got, err := loadDebt(ctx, tx, a, d.ID, false)
		if err != nil {
			return err
		}
		p, err := s.debtDetail(ctx, tx, a, got)
		out = &financev1.UpdateDebtResponse{Debt: p, CalendarIncomplete: incomplete}
		return err
	})
	return out, err
}

// VoidDebt voids a debt that has no payment (reverses its entry). Idempotent by state.
func (s *Store) VoidDebt(ctx context.Context, a Actor, req *financev1.VoidDebtRequest) (*financev1.VoidDebtResponse, error) {
	var out *financev1.VoidDebtResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		d, err := loadDebt(ctx, tx, a, req.GetDebtId(), true)
		if err != nil {
			return err
		}
		if d.VoidedAt != nil {
			out = &financev1.VoidDebtResponse{Debt: s.debtProto(d), AlreadyApplied: true}
			return nil
		}
		if d.Paid > 0 || d.Interest > 0 || d.Fee > 0 {
			return precondition(ReasonHasPayments, "a debt with payments cannot be voided: void the payments first")
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM finance_debt_payments WHERE debt_id = $1::uuid AND voided_at IS NULL`, d.ID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return precondition(ReasonHasPayments, "a debt with payments cannot be voided: void the payments first")
		}
		if _, err := lockWritable(ctx, tx, a, d.AccountID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_debts SET voided_at = now(), version = version + 1 WHERE id = $1::uuid`, d.ID); err != nil {
			return err
		}
		if _, err := reverseLinked(ctx, tx, a, "debt_id", d.ID); err != nil {
			return err
		}
		got, err := loadDebt(ctx, tx, a, d.ID, false)
		out = &financev1.VoidDebtResponse{Debt: s.debtProto(got)}
		return err
	})
	return out, err
}

// UndoVoidDebt reopens a voided debt within the grace period.
func (s *Store) UndoVoidDebt(ctx context.Context, a Actor, req *financev1.UndoVoidDebtRequest) (*financev1.UndoVoidDebtResponse, error) {
	var out *financev1.UndoVoidDebtResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		d, err := loadDebt(ctx, tx, a, req.GetDebtId(), true)
		if err != nil {
			return err
		}
		if d.VoidedAt == nil {
			out = &financev1.UndoVoidDebtResponse{Debt: s.debtProto(d), AlreadyApplied: true}
			return nil
		}
		if expired, err := graceExpired(ctx, tx, "finance_debts", d.ID); err != nil {
			return err
		} else if expired {
			return precondition(ReasonUndoExpired, "it is too late to undo: record the debt again")
		}
		accts, err := lockWritable(ctx, tx, a, d.AccountID)
		if err != nil {
			return err
		}
		ev := ledger.EvBorrow
		if d.Kind == "lend" {
			ev = ledger.EvLend
		}
		if !d.Existing {
			if _, err := post(ctx, tx, a, accts[d.AccountID], ev, d.Principal, d.Opened, link{DebtID: d.ID}, ""); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_debts SET voided_at = NULL, version = version + 1 WHERE id = $1::uuid`, d.ID); err != nil {
			return err
		}
		got, err := loadDebt(ctx, tx, a, d.ID, false)
		out = &financev1.UndoVoidDebtResponse{Debt: s.debtProto(got)}
		return err
	})
	return out, err
}

// paymentCategory finds or creates the default category of the interest or of the fee of a debt, or checks the one given.
func paymentCategory(ctx context.Context, tx pgx.Tx, workspaceID, kind, def, given string) (string, error) {
	if given != "" {
		c, err := loadCategory(ctx, tx, workspaceID, given, false)
		if err != nil {
			return "", invalid("a category does not exist")
		}
		if kindName(c.Kind) != kind {
			return "", invalid("the category " + c.Name + " is not an " + kind + " category")
		}
		return c.Id, nil
	}
	id, _, err := categoryBySystemKey(ctx, tx, workspaceID, kind, def)
	return id, err
}

// RecordDebtPayment records a payment: Total = principal + interest + fee. The principal is neither income nor expense; the
// interest and the fee are an expense when I repay a borrow and an income when I collect a lend. A principal above the
// outstanding is refused, with the debt locked so two payments cannot overpay it.
func (s *Store) RecordDebtPayment(ctx context.Context, a Actor, req *financev1.RecordDebtPaymentRequest) (*financev1.RecordDebtPaymentResponse, error) {
	if req.GetPrincipalMinor() < 0 || req.GetInterestMinor() < 0 || req.GetFeeMinor() < 0 {
		return nil, invalid("the amounts cannot be negative")
	}
	if req.GetPrincipalMinor()+req.GetInterestMinor()+req.GetFeeMinor() <= 0 {
		return nil, invalid("the payment must be above zero")
	}
	paid, err := s.parseDate(req.GetPaidOn())
	if err != nil {
		return nil, err
	}
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	// the calendar is asked before the transaction opens (only a loan has dates to rebuild)
	shift, _, err := s.debtShift(ctx, a, req.GetDebtId())
	if err != nil {
		return nil, err
	}
	hash := hashReq(req, func(r *financev1.RecordDebtPaymentRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "RecordDebtPayment", hash, func(tx pgx.Tx) (Result, error) {
		// a goal is locked before any account, like every savings write
		var goal goalRow
		if su := req.GetSavingsUse(); su != nil {
			var err error
			if goal, err = s.lockGoalFor(ctx, tx, a, su); err != nil {
				return nil, err
			}
		}
		d, err := loadDebt(ctx, tx, a, req.GetDebtId(), true)
		if err != nil {
			return nil, err
		}
		if d.VoidedAt != nil {
			return nil, precondition("voided", "the debt is voided")
		}
		accts, err := lockWritable(ctx, tx, a, req.GetAccountId())
		if err != nil {
			return nil, err
		}
		acc := accts[req.GetAccountId()]
		if acc.Currency != d.Currency {
			return nil, precondition(ReasonCurrencyMismatch, "pay from an account in "+d.Currency)
		}
		if req.GetPrincipalMinor() > d.Outstanding {
			return nil, precondition(ReasonOverpay, "the principal is more than the outstanding amount of "+itoa64(d.Outstanding)).
				WithReason(ReasonOverpay, "outstanding", itoa64(d.Outstanding))
		}
		// with a loan: the period the payment is for and how a prepayment is applied
		seq, effect := 0, ""
		if d.Loan != nil {
			effect = effectName(req.GetPrepayEffect())
			if effect == "" {
				effect = d.Loan.PrepayMode
			}
			if effect == EffectOffset && d.Loan.Method == MethodFlat {
				return nil, invalidReason("offset_not_for_flat", "a flat loan can only recompute after a prepayment")
			}
			if req.ScheduleSeq != nil {
				seq = int(req.GetScheduleSeq())
				var status string
				err := tx.QueryRow(ctx, `SELECT status FROM finance_debt_schedule WHERE debt_id = $1::uuid AND seq = $2`, d.ID, seq).Scan(&status)
				if errors.Is(err, pgx.ErrNoRows) || (err == nil && status != "planned" && status != "partially_paid") {
					return nil, precondition("period_not_open", "the period is not open for a payment")
				}
				if err != nil {
					return nil, wrapDB(err)
				}
			}
		} else if req.ScheduleSeq != nil || req.PrepayEffect != nil {
			return nil, invalidReason("not_loan", "a period and a prepayment belong to a loan paid monthly")
		}
		lend := d.Kind == "lend"
		txKind, txType, repay, flow := "expense", "expense", ledger.EvRepayBorrow, ledger.EvExpense
		interestDef, feeDef := CatLoanInterest, CatLoanFee
		if lend {
			txKind, txType, repay, flow = "income", "income", ledger.EvCollectLend, ledger.EvIncome
			interestDef, feeDef = CatInterestReceived, CatFeesReceived
		}
		var interestCat, feeCat string
		if req.GetInterestMinor() > 0 {
			if interestCat, err = paymentCategory(ctx, tx, a.WorkspaceID, txKind, interestDef, req.GetInterestCategoryId()); err != nil {
				return nil, err
			}
		}
		if req.GetFeeMinor() > 0 {
			if feeCat, err = paymentCategory(ctx, tx, a.WorkspaceID, txKind, feeDef, req.GetFeeCategoryId()); err != nil {
				return nil, err
			}
		}
		var pid string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_debt_payments (workspace_id, debt_id, paid_on, account_id, principal_minor, interest_minor, fee_minor,
			interest_category_id, fee_category_id, note, created_by, schedule_seq, prepay_effect) VALUES ($1, $2::uuid, $3, $4::uuid, $5, $6, $7, NULLIF($8, '')::uuid, NULLIF($9, '')::uuid, $10, $11::uuid, NULLIF($12::int, 0), NULLIF($13, ''))
			RETURNING id::text`, a.WorkspaceID, d.ID, paid, acc.ID, req.GetPrincipalMinor(), req.GetInterestMinor(), req.GetFeeMinor(),
			interestCat, feeCat, note, a.UserID, seq, effect).Scan(&pid); err != nil {
			return nil, err
		}
		if req.GetPrincipalMinor() > 0 {
			if _, err := post(ctx, tx, a, acc, repay, req.GetPrincipalMinor(), paid, link{PaymentID: pid}, ""); err != nil {
				return nil, err
			}
		}
		if extra := req.GetInterestMinor() + req.GetFeeMinor(); extra > 0 {
			splits := []splitRow{}
			if req.GetInterestMinor() > 0 {
				splits = append(splits, splitRow{CategoryID: interestCat, Amount: req.GetInterestMinor()})
			}
			if req.GetFeeMinor() > 0 {
				if len(splits) == 1 && splits[0].CategoryID == feeCat {
					splits[0].Amount += req.GetFeeMinor()
				} else {
					splits = append(splits, splitRow{CategoryID: feeCat, Amount: req.GetFeeMinor()})
				}
			}
			var tid string
			if err := tx.QueryRow(ctx, `INSERT INTO finance_transactions (workspace_id, type, amount_minor, currency, occurred_on, note, paid_by, created_by, account_id, debt_payment_id)
				VALUES ($1, $2, $3, $4, $5, $6, $7::uuid, $7::uuid, $8::uuid, $9::uuid) RETURNING id::text`,
				a.WorkspaceID, txType, extra, acc.Currency, paid, "", a.UserID, acc.ID, pid).Scan(&tid); err != nil {
				return nil, err
			}
			if err := insertSplits(ctx, tx, a.WorkspaceID, tid, txType, splits); err != nil {
				return nil, err
			}
			if _, err := post(ctx, tx, a, acc, flow, extra, paid, link{TransactionID: tid}, ""); err != nil {
				return nil, err
			}
		}
		if su := req.GetSavingsUse(); su != nil {
			if err := s.applyUseInput(ctx, tx, a, goal, su, paymentSource(pid)); err != nil {
				return nil, err
			}
		}
		if d.Loan != nil {
			if err := s.rebuildSchedule(ctx, tx, d, shift); err != nil {
				return nil, err
			}
		}
		return Result{"payment": pid, "debt": d.ID}, useSubject(ctx, tx, a, "account", acc.ID)
	})
	if err != nil {
		return nil, err
	}
	var out *financev1.RecordDebtPaymentResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		d, err := loadDebt(ctx, tx, a, res["debt"], false)
		if err != nil {
			return err
		}
		p, err := loadPayment(ctx, tx, a.WorkspaceID, res["payment"], false)
		if err != nil {
			return err
		}
		dp, err := s.debtDetail(ctx, tx, a, d)
		if err != nil {
			return err
		}
		out = &financev1.RecordDebtPaymentResponse{Payment: paymentProto(p), Debt: dp, Replayed: replayed}
		return s.attachPaymentUses(ctx, tx, a, []*financev1.DebtPayment{out.Payment})
	})
	return out, err
}

type payRow struct {
	ID, DebtID, AccountID, InterestCat, FeeCat, Note string
	Paid                                             time.Time
	Principal, Interest, Fee, Version                int64
	VoidedAt                                         *time.Time
	Seq                                              *int32
	Effect                                           string
}

const payCols = `p.id::text, p.debt_id::text, p.account_id::text, COALESCE(p.interest_category_id::text, ''), COALESCE(p.fee_category_id::text, ''), p.note,
	p.paid_on, p.principal_minor, p.interest_minor, p.fee_minor, p.version, p.voided_at, p.schedule_seq, COALESCE(p.prepay_effect, '')`

func scanPay(row pgx.Row) (payRow, error) {
	var p payRow
	err := row.Scan(&p.ID, &p.DebtID, &p.AccountID, &p.InterestCat, &p.FeeCat, &p.Note, &p.Paid, &p.Principal, &p.Interest, &p.Fee, &p.Version, &p.VoidedAt, &p.Seq, &p.Effect)
	return p, err
}

func loadPayment(ctx context.Context, tx pgx.Tx, workspaceID, id string, lock bool) (payRow, error) {
	q := `SELECT ` + payCols + ` FROM finance_debt_payments p WHERE p.workspace_id = $1 AND p.id::text = $2`
	if lock {
		q += ` FOR UPDATE`
	}
	p, err := scanPay(tx.QueryRow(ctx, q, workspaceID, id))
	if err != nil {
		return payRow{}, notFoundOr(err, "payment")
	}
	return p, nil
}

func paymentProto(p payRow) *financev1.DebtPayment {
	return &financev1.DebtPayment{
		ScheduleSeq: p.Seq, PrepayEffect: effectEnum(p.Effect),
		Id: p.ID, DebtId: p.DebtID, PaidOn: formatDate(p.Paid), AccountId: p.AccountID, PrincipalMinor: p.Principal, InterestMinor: p.Interest,
		FeeMinor: p.Fee, TotalMinor: p.Principal + p.Interest + p.Fee, InterestCategoryId: p.InterestCat, FeeCategoryId: p.FeeCat, Note: p.Note,
		Voided: p.VoidedAt != nil, Version: p.Version,
	}
}

// ListDebtPayments lists the payments of a debt the caller can see.
func (s *Store) ListDebtPayments(ctx context.Context, a Actor, req *financev1.ListDebtPaymentsRequest) (*financev1.ListDebtPaymentsResponse, error) {
	var out *financev1.ListDebtPaymentsResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		d, err := loadDebt(ctx, tx, a, req.GetDebtId(), false)
		if err != nil {
			return err
		}
		q := `SELECT ` + payCols + `, ` + canViewSQL("pa") + ` FROM finance_debt_payments p JOIN finance_accounts pa ON pa.id = p.account_id WHERE p.workspace_id = $1 AND p.debt_id = $3::uuid`
		if req.GetIncludeVoided() == 0 {
			q += ` AND p.voided_at IS NULL`
		}
		rows, err := tx.Query(ctx, q+` ORDER BY p.paid_on DESC, p.created_at DESC, p.id DESC`, a.WorkspaceID, a.UserID, d.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = &financev1.ListDebtPaymentsResponse{}
		for rows.Next() {
			var p payRow
			var can bool
			if err := rows.Scan(&p.ID, &p.DebtID, &p.AccountID, &p.InterestCat, &p.FeeCat, &p.Note, &p.Paid, &p.Principal, &p.Interest, &p.Fee, &p.Version, &p.VoidedAt, &p.Seq, &p.Effect, &can); err != nil {
				return err
			}
			pp := paymentProto(p)
			if !can {
				pp.AccountId = "" // an account the caller cannot see is not named
			}
			out.Payments = append(out.Payments, pp)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		return s.attachPaymentUses(ctx, tx, a, out.Payments)
	})
	return out, err
}

// VoidDebtPayment voids a payment: its principal entry is reversed and its interest/fee transaction voided. Idempotent by state.
func (s *Store) VoidDebtPayment(ctx context.Context, a Actor, req *financev1.VoidDebtPaymentRequest) (*financev1.VoidDebtPaymentResponse, error) {
	var out *financev1.VoidDebtPaymentResponse
	shift, err := s.shiftForPayment(ctx, a, req.GetPaymentId())
	if err != nil {
		return nil, err
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		p, err := loadPayment(ctx, tx, a.WorkspaceID, req.GetPaymentId(), true)
		if err != nil {
			return err
		}
		d, err := loadDebt(ctx, tx, a, p.DebtID, true)
		if err != nil {
			return err
		}
		if p.VoidedAt != nil {
			out = &financev1.VoidDebtPaymentResponse{Payment: paymentProto(p), AlreadyApplied: true}
			return nil
		}
		if d.Loan != nil {
			var before bool
			if err := tx.QueryRow(ctx, `SELECT created_at <= $2 FROM finance_debt_payments WHERE id = $1::uuid`, p.ID, d.Loan.BaseAt).Scan(&before); err != nil {
				return wrapDB(err)
			}
			if before {
				return precondition(ReasonLoanPaymentBeforeConversion, "the schedule starts from the balance at the conversion: remove the monthly schedule and convert the debt again to change this payment")
			}
		}
		if _, err := lockWritable(ctx, tx, a, p.AccountID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_debt_payments SET voided_at = now(), version = version + 1 WHERE id = $1::uuid`, p.ID); err != nil {
			return err
		}
		if err := s.releaseUsesTx(ctx, tx, a, paymentSource(p.ID)); err != nil {
			return err
		}
		if _, err := reverseLinked(ctx, tx, a, "debt_payment_id", p.ID); err != nil {
			return err
		}
		var tid string
		err = tx.QueryRow(ctx, `SELECT id::text FROM finance_transactions WHERE debt_payment_id = $1::uuid AND voided_at IS NULL`, p.ID).Scan(&tid)
		if err == nil {
			if _, err := tx.Exec(ctx, `UPDATE finance_transactions SET voided_at = now(), version = version + 1, updated_at = now() WHERE id = $1::uuid`, tid); err != nil {
				return err
			}
			if _, err := reverseLinked(ctx, tx, a, "transaction_id", tid); err != nil {
				return err
			}
		} else if err != pgx.ErrNoRows {
			return err
		}
		if err := s.rebuildSchedule(ctx, tx, d, shift); err != nil {
			return err
		}
		got, err := loadPayment(ctx, tx, a.WorkspaceID, p.ID, false)
		out = &financev1.VoidDebtPaymentResponse{Payment: paymentProto(got)}
		return err
	})
	return out, err
}

// UndoVoidDebtPayment reposts a voided payment within the grace period, if the principal still fits the outstanding.
func (s *Store) UndoVoidDebtPayment(ctx context.Context, a Actor, req *financev1.UndoVoidDebtPaymentRequest) (*financev1.UndoVoidDebtPaymentResponse, error) {
	var out *financev1.UndoVoidDebtPaymentResponse
	shift, err := s.shiftForPayment(ctx, a, req.GetPaymentId())
	if err != nil {
		return nil, err
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		p, err := loadPayment(ctx, tx, a.WorkspaceID, req.GetPaymentId(), true)
		if err != nil {
			return err
		}
		d, err := loadDebt(ctx, tx, a, p.DebtID, true)
		if err != nil {
			return err
		}
		if p.VoidedAt == nil {
			out = &financev1.UndoVoidDebtPaymentResponse{Payment: paymentProto(p), AlreadyApplied: true}
			return nil
		}
		if expired, err := graceExpired(ctx, tx, "finance_debt_payments", p.ID); err != nil {
			return err
		} else if expired {
			return precondition(ReasonUndoExpired, "it is too late to undo: record the payment again")
		}
		if d.VoidedAt != nil {
			return precondition("voided", "the debt is voided")
		}
		if p.Principal > d.Outstanding {
			return precondition(ReasonOverpay, "the principal is now more than the outstanding amount of "+itoa64(d.Outstanding))
		}
		accts, err := lockWritable(ctx, tx, a, p.AccountID)
		if err != nil {
			return err
		}
		acc := accts[p.AccountID]
		repay := ledger.EvRepayBorrow
		if d.Kind == "lend" {
			repay = ledger.EvCollectLend
		}
		if p.Principal > 0 {
			if _, err := post(ctx, tx, a, acc, repay, p.Principal, p.Paid, link{PaymentID: p.ID}, ""); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_debt_payments SET voided_at = NULL, version = version + 1 WHERE id = $1::uuid`, p.ID); err != nil {
			return err
		}
		var tid string
		err = tx.QueryRow(ctx, `SELECT id::text FROM finance_transactions WHERE debt_payment_id = $1::uuid AND voided_at IS NOT NULL ORDER BY voided_at DESC LIMIT 1`, p.ID).Scan(&tid)
		if err == nil {
			tr, err := loadTxRow(ctx, tx, a.WorkspaceID, tid, true)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE finance_transactions SET voided_at = NULL, version = version + 1, updated_at = now() WHERE id = $1::uuid`, tid); err != nil {
				return err
			}
			if err := postTxEntries(ctx, tx, a, tr, accts); err != nil {
				return err
			}
		} else if err != pgx.ErrNoRows {
			return err
		}
		if err := s.rebuildSchedule(ctx, tx, d, shift); err != nil {
			return err
		}
		got, err := loadPayment(ctx, tx, a.WorkspaceID, p.ID, false)
		out = &financev1.UndoVoidDebtPaymentResponse{Payment: paymentProto(got)}
		return err
	})
	return out, err
}

// AdjustDebt raises or lowers the outstanding principal with a required reason. No cash moves; it is neither income nor
// expense. The outstanding can never become negative.
func (s *Store) AdjustDebt(ctx context.Context, a Actor, req *financev1.AdjustDebtRequest) (*financev1.AdjustDebtResponse, error) {
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" || utf8.RuneCountInString(reason) > 200 {
		return nil, invalid("the reason is required (1 to 200 characters)")
	}
	if req.GetDeltaMinor() == 0 {
		return nil, invalid("the change cannot be zero")
	}
	shift, _, err := s.debtShift(ctx, a, req.GetDebtId())
	if err != nil {
		return nil, err
	}
	hash := hashReq(req, func(r *financev1.AdjustDebtRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "AdjustDebt", hash, func(tx pgx.Tx) (Result, error) {
		d, err := loadDebt(ctx, tx, a, req.GetDebtId(), true)
		if err != nil {
			return nil, err
		}
		if d.VoidedAt != nil {
			return nil, precondition("voided", "the debt is voided")
		}
		if _, err := lockWritable(ctx, tx, a, d.AccountID); err != nil {
			return nil, err
		}
		if d.Outstanding+req.GetDeltaMinor() < 0 {
			return nil, precondition(ReasonOverpay, "the outstanding amount cannot go below zero ("+itoa64(d.Outstanding)+" is outstanding)")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO finance_debt_adjustments (workspace_id, debt_id, delta_minor, reason, created_by) VALUES ($1, $2::uuid, $3, $4, $5::uuid)`,
			a.WorkspaceID, d.ID, req.GetDeltaMinor(), reason, a.UserID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_debts SET version = version + 1 WHERE id = $1::uuid`, d.ID); err != nil {
			return nil, err
		}
		if err := s.rebuildSchedule(ctx, tx, d, shift); err != nil {
			return nil, err
		}
		return Result{"debt": d.ID}, nil
	})
	if err != nil {
		return nil, err
	}
	got, err := s.GetDebt(ctx, a, &financev1.GetDebtRequest{DebtId: res["debt"]})
	if err != nil {
		return nil, err
	}
	return &financev1.AdjustDebtResponse{Debt: got.Debt, Replayed: replayed}, nil
}
