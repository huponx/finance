package store

import (
	"context"
	"sort"
	"time"

	"github.com/huponx/finance/internal/ledger"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// ---- settings ----

// GetSettings returns the settings of the workspace.
func (s *Store) GetSettings(ctx context.Context, a Actor, _ *financev1.GetSettingsRequest) (*financev1.GetSettingsResponse, error) {
	c, err := s.Currency(ctx, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	n, err := s.NotifySettings(ctx, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	tz, err := s.Timezone(ctx, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	cn, err := s.Country(ctx, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	return &financev1.GetSettingsResponse{Settings: &financev1.Settings{Currency: c, Notifications: n, Timezone: tz, Country: cn}}, nil
}

// UpdateSettings changes the default currency and the time zone (empty: unchanged) and the notification switches (absent: unchanged) of
// the workspace (owner or admin).
func (s *Store) UpdateSettings(ctx context.Context, a Actor, req *financev1.UpdateSettingsRequest) (*financev1.UpdateSettingsResponse, error) {
	if err := requireManager(a, "changes the settings"); err != nil {
		return nil, err
	}
	if req.GetCurrency() != "" {
		if err := s.SetCurrency(ctx, a.WorkspaceID, req.GetCurrency()); err != nil {
			return nil, err
		}
	}
	if req.GetTimezone() != "" {
		if err := s.SetTimezone(ctx, a.WorkspaceID, req.GetTimezone()); err != nil {
			return nil, err
		}
	}
	if req.GetCountry() != "" {
		if err := s.SetCountry(ctx, a.WorkspaceID, req.GetCountry()); err != nil {
			return nil, err
		}
	}
	if req.GetNotifications() != nil {
		if err := s.SetNotifySettings(ctx, a.WorkspaceID, req.GetNotifications()); err != nil {
			return nil, err
		}
	}
	got, err := s.GetSettings(ctx, a, nil)
	if err != nil {
		return nil, err
	}
	return &financev1.UpdateSettingsResponse{Settings: got.GetSettings()}, nil
}

// ---- quick add ----

// GetQuickAdd returns the categories and the accounts in the order of the caller's own usage (never another member's),
// the last account and the last payer of the caller.
func (s *Store) GetQuickAdd(ctx context.Context, a Actor, _ *financev1.GetQuickAddRequest) (*financev1.GetQuickAddResponse, error) {
	cur, err := s.Currency(ctx, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	out := &financev1.GetQuickAddResponse{Currency: cur}
	rows, err := s.pool.Query(ctx, `SELECT `+catCols+` FROM finance_categories c
		LEFT JOIN finance_user_usage u ON u.workspace_id = $1 AND u.user_id = $2 AND u.kind = 'category' AND u.subject_id = c.id
		WHERE `+visibleSQL+` AND c.archived_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM finance_workspace_hidden_categories h WHERE h.category_id = c.id AND h.workspace_id = $1)
		ORDER BY u.last_used_at DESC NULLS LAST, u.use_count DESC NULLS LAST, lower(c.name), c.id`, a.WorkspaceID, a.UserID)
	if err != nil {
		return nil, wrapDB(err)
	}
	for rows.Next() {
		c, err := scanCategory(rows)
		if err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		if c.Kind == financev1.CategoryKind_CATEGORY_KIND_INCOME {
			out.IncomeCategories = append(out.IncomeCategories, c)
		} else {
			out.ExpenseCategories = append(out.ExpenseCategories, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	arows, err := s.pool.Query(ctx, `SELECT `+acctCols+`, `+accessCols()+`, `+netCreditSQL("a")+`, `+openingSQL("a")+`, `+savingsAllocatedSQL("a")+`,
		u.last_used_at IS NOT NULL
		FROM finance_accounts a
		LEFT JOIN finance_user_usage u ON u.workspace_id = a.workspace_id AND u.user_id = $2 AND u.kind = 'account' AND u.subject_id = a.id
		WHERE a.workspace_id = $1 ORDER BY u.last_used_at DESC NULLS LAST, u.use_count DESC NULLS LAST, a.created_at, a.id`,
		a.WorkspaceID, a.UserID, a.Manager())
	if err != nil {
		return nil, wrapDB(err)
	}
	defer arows.Close()
	first := true
	for arows.Next() {
		var r acct
		var used bool
		if err := arows.Scan(&r.ID, &r.Name, &r.Type, &r.Class, &r.Currency, &r.CreditLimit, &r.Visibility, &r.OwnerID, &r.IncludeOverview,
			&r.Archived, &r.Version, &r.DueDay, &r.DueNextBD, &r.StmtDay, &r.StmtOffset, &r.OwnerActive, &r.CanView, &r.CanWrite, &r.CanManage, &r.NetCredit, &r.Opening, &r.Allocated, &used); err != nil {
			return nil, wrapDB(err)
		}
		if !r.CanView || !r.CanWrite || r.effectiveArchived() {
			continue
		}
		qa := &financev1.QuickAddAccount{Account: r.proto()}
		if first && used {
			qa.LastUsed = true
		}
		first = false
		out.Accounts = append(out.Accounts, qa)
	}
	if err := arows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	out.LastPayer = a.UserID
	var payer string
	err = s.pool.QueryRow(ctx, `SELECT u.subject_id::text FROM finance_user_usage u
		JOIN workspace_members m ON m.workspace_id = u.workspace_id AND m.user_id = u.subject_id
		WHERE u.workspace_id = $1 AND u.user_id = $2 AND u.kind = 'payer' ORDER BY u.last_used_at DESC LIMIT 1`, a.WorkspaceID, a.UserID).Scan(&payer)
	if err == nil {
		out.LastPayer = payer
	}
	return out, nil
}

// ---- flows (income and expense), the one query behind the dashboard and the reports ----

type flowKey struct {
	Month    time.Time
	Category string
	Currency string
	PaidBy   string
	Income   bool
}

// flows sums the splits of the transactions of the scope in [from, to): per month, category, currency, payer and side.
// Expense is net of refunds (a refund is a negative expense in the month it is recorded and never an income); a transfer
// only contributes its fee. mine is the accounts the caller can see; otherwise the family overview scope.
func flows(ctx context.Context, q querier, a Actor, mine bool, from, to time.Time) (map[flowKey]int64, error) {
	args := []any{a.WorkspaceID}
	scope := overviewSQL("sa", a.Family())
	if mine {
		args = append(args, a.UserID)
		scope = canViewSQL("sa")
	}
	args = append(args, from, to)
	pf, pt := "$"+itoa(len(args)-1), "$"+itoa(len(args))
	rows, err := q.Query(ctx, `SELECT date_trunc('month', t.occurred_on)::date, s.category_id::text, t.currency, t.paid_by::text, s.split_kind = 'income',
		sum(CASE WHEN t.type = 'refund' THEN -s.amount_minor ELSE s.amount_minor END)::bigint
		FROM finance_transaction_splits s
		JOIN finance_transactions t ON t.id = s.transaction_id
		JOIN finance_accounts sa ON sa.id = COALESCE(t.account_id, t.fee_account_id)
		WHERE t.workspace_id = $1 AND t.voided_at IS NULL AND t.status = 'posted' AND t.occurred_on >= `+pf+` AND t.occurred_on < `+pt+` AND `+scope+`
		GROUP BY 1, 2, 3, 4, 5`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[flowKey]int64{}
	for rows.Next() {
		var k flowKey
		var amount int64
		if err := rows.Scan(&k.Month, &k.Category, &k.Currency, &k.PaidBy, &k.Income, &amount); err != nil {
			return nil, err
		}
		out[k] += amount
	}
	return out, rows.Err()
}

func totalsByCurrency(m map[flowKey]int64) (income, expense map[string]int64) {
	income, expense = map[string]int64{}, map[string]int64{}
	for k, v := range m {
		if k.Income {
			income[k.Currency] += v
		} else {
			expense[k.Currency] += v
		}
	}
	return
}

func ranked(m map[string]int64) []*financev1.RankedAmount {
	out := make([]*financev1.RankedAmount, 0, len(m))
	for id, v := range m {
		out = append(out, &financev1.RankedAmount{Id: id, AmountMinor: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AmountMinor != out[j].AmountMinor {
			return out[i].AmountMinor > out[j].AmountMinor
		}
		return out[i].Id < out[j].Id
	})
	return out
}

// ---- dashboard ----

// GetDashboard returns the balances, the income and expense of the month, the budgets and the family block. The totals
// are the family overview scope, the same for every member; the list of recent activities is what the caller can see.
func (s *Store) GetDashboard(ctx context.Context, a Actor, req *financev1.GetDashboardRequest) (*financev1.GetDashboardResponse, error) {
	month, err := monthStart(req.GetMonth())
	if err != nil {
		return nil, err
	}
	cur, err := s.Currency(ctx, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	out := &financev1.GetDashboardResponse{Currency: cur}
	// the accounts the caller sees
	list, err := s.ListAccounts(ctx, a, &financev1.ListAccountsRequest{})
	if err != nil {
		return nil, err
	}
	out.Accounts = list.Accounts
	// balances of the overview scope, per class and currency
	rows, err := s.pool.Query(ctx, `SELECT a.class, a.currency, `+netCreditSQL("a")+` FROM finance_accounts a
		WHERE a.workspace_id = $1 AND a.archived_at IS NULL AND `+overviewSQL("a", a.Family()), a.WorkspaceID)
	if err != nil {
		return nil, wrapDB(err)
	}
	assets, liabs := map[string]int64{}, map[string]int64{}
	for rows.Next() {
		var class, c string
		var net int64
		if err := rows.Scan(&class, &c, &net); err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		if class == string(ledger.Liability) && net <= 0 {
			liabs[c] += -net
		} else if class == string(ledger.Liability) {
			assets[c] += net // a card paid beyond its debt (a credit balance) is an asset, never a negative liability
		} else {
			assets[c] += net
		}
	}
	rows.Close()
	if a.Family() {
		prows, err := s.pool.Query(ctx, `SELECT a.currency, sum(`+netCreditSQL("a")+`)::bigint, count(*) FROM finance_accounts a
			WHERE a.workspace_id = $1 AND a.archived_at IS NULL AND a.class = 'asset' AND a.visibility <> 'shared' AND `+overviewSQL("a", true)+` GROUP BY a.currency`, a.WorkspaceID)
		if err != nil {
			return nil, wrapDB(err)
		}
		agg := map[string]int64{}
		n := 0
		for prows.Next() {
			var c string
			var v int64
			var cnt int
			if err := prows.Scan(&c, &v, &cnt); err != nil {
				prows.Close()
				return nil, wrapDB(err)
			}
			agg[c] += v
			n += cnt
		}
		prows.Close()
		if n > 0 {
			out.PrivateAccounts = &financev1.PrivateAggregate{Assets: moneyList(agg), Accounts: int32(n)}
		}
	}
	rec, pay, err := s.debtTotals(ctx, s.pool, a, true)
	if err != nil {
		return nil, wrapDB(err)
	}
	net := map[string]int64{}
	for c, v := range assets {
		net[c] += v
	}
	for c, v := range rec {
		net[c] += v
	}
	for c, v := range liabs {
		net[c] -= v
	}
	for c, v := range pay {
		net[c] -= v
	}
	out.Assets, out.Liabilities, out.Receivables, out.Payables, out.NetWorth = moneyList(assets), moneyList(liabs), moneyList(rec), moneyList(pay), moneyList(net)

	cur1, err := flows(ctx, s.pool, a, false, month, month.AddDate(0, 1, 0))
	if err != nil {
		return nil, wrapDB(err)
	}
	prev, err := flows(ctx, s.pool, a, false, month.AddDate(0, -1, 0), month)
	if err != nil {
		return nil, wrapDB(err)
	}
	inc, exp := totalsByCurrency(cur1)
	pinc, pexp := totalsByCurrency(prev)
	out.Income, out.Expense, out.PreviousIncome, out.PreviousExpense = moneyList(inc), moneyList(exp), moneyList(pinc), moneyList(pexp)
	byCat, byMember := map[string]int64{}, map[string]int64{}
	for k, v := range cur1 {
		if !k.Income && k.Currency == cur {
			byCat[k.Category] += v
			byMember[k.PaidBy] += v
		}
	}
	out.ExpenseByCategory = ranked(byCat)
	if a.Family() {
		out.ExpenseByMember = ranked(byMember)
	}
	// budgets: the same numbers as the Budgets page
	rules, err := rulesAt(ctx, s.pool, a.WorkspaceID, month)
	if err != nil {
		return nil, wrapDB(err)
	}
	spent, _, err := spentByCategory(ctx, s.pool, a, month, cur)
	if err != nil {
		return nil, wrapDB(err)
	}
	var total int64
	for _, v := range spent {
		total += v
	}
	ws, has := rules[""]
	out.WorkspaceBudget = budgetLine("", ws, has, total)
	for cat, r := range rules {
		if cat != "" {
			out.CategoryBudgets = append(out.CategoryBudgets, budgetLine(cat, r, true, spent[cat]))
		}
	}
	sort.Slice(out.CategoryBudgets, func(i, j int) bool { return out.CategoryBudgets[i].CategoryId < out.CategoryBudgets[j].CategoryId })
	recent, err := s.ListTransactions(ctx, a, &financev1.ListTransactionsRequest{PageSize: 10, Status: financev1.TransactionStatus_TRANSACTION_STATUS_POSTED})
	if err != nil {
		return nil, err
	}
	out.Recent = recent.Transactions
	// planned: of every month, soonest first, so a due or overdue one never hides behind the month stepper
	localToday, err := s.workspaceToday(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	out.Today = formatDate(localToday)
	prows, err := s.pool.Query(ctx, txSelect()+` AND t.status = 'planned' AND t.voided_at IS NULL ORDER BY t.occurred_on, t.id LIMIT 10`, a.WorkspaceID, a.UserID)
	if err != nil {
		return nil, wrapDB(err)
	}
	if out.Upcoming, err = scanTxs(ctx, s.pool, prows); err != nil {
		return nil, wrapDB(err)
	}
	today := s.now().UTC().Truncate(24 * time.Hour)
	if out.SavingsTotal, out.UnderfundedGoals, err = s.dashboardSavings(ctx, a); err != nil {
		return nil, err
	}
	allDebts, debtsTotal, err := s.upcomingDebts(ctx, a, localToday, dueScanLimit)
	if err != nil {
		return nil, err
	}
	out.UpcomingDebts, out.UpcomingDebtsTotal = firstN(allDebts, 10), debtsTotal
	if out.UpcomingInstallments, out.UpcomingInstallmentsTotal, out.OverdueInstallments, err = s.upcomingInstallments(ctx, a, localToday, 10); err != nil {
		return nil, err
	}
	allCards, cardsTotal, err := s.upcomingCards(ctx, a, list.Accounts, localToday, dueScanLimit)
	if err != nil {
		return nil, err
	}
	out.UpcomingCards, out.UpcomingCardsTotal = firstN(allCards, 10), cardsTotal
	if out.DueThisMonth, err = s.dueThisMonth(ctx, a, localToday, allCards, allDebts); err != nil {
		return nil, err
	}
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM finance_debts d JOIN finance_accounts ac ON ac.id = d.account_id
		WHERE d.workspace_id = $1 AND d.voided_at IS NULL AND `+overdueDateSQL+` < $2 AND `+outstandingSQL+` > 0 AND `+overviewSQL("ac", a.Family()), a.WorkspaceID, today).Scan(&out.OverdueDebts); err != nil {
		return nil, wrapDB(err)
	}
	return out, nil
}

// upcomingDebts is the next thing to pay of every open debt the caller can see: the first period of a loan not paid in full,
// else the due date of the debt. Soonest first; a period past its date stays at the top.
func (s *Store) upcomingDebts(ctx context.Context, a Actor, today time.Time, limit int) ([]*financev1.DebtDue, int32, error) {
	rows, err := s.pool.Query(ctx, `SELECT d.id::text, d.kind, d.counterparty, d.currency, `+debtDueSQL+`, `+debtDueAmountSQL()+`, COALESCE(np.seq, 0), COALESCE(d.term_months, 0), count(*) OVER()
		FROM finance_debts d JOIN finance_accounts ac ON ac.id = d.account_id `+nextPeriodJoin+`
		WHERE d.workspace_id = $1 AND d.voided_at IS NULL AND `+outstandingSQL+` > 0 AND `+canViewSQL("ac")+` AND `+debtDueSQL+` IS NOT NULL
		ORDER BY `+debtDueSQL+`, d.id LIMIT `+itoa(limit), a.WorkspaceID, a.UserID)
	if err != nil {
		return nil, 0, wrapDB(err)
	}
	defer rows.Close()
	var total int32
	var out []*financev1.DebtDue
	for rows.Next() {
		var id, kind string
		var due time.Time
		var x financev1.DebtDue
		var seq, term int
		if err := rows.Scan(&id, &kind, &x.Counterparty, &x.Currency, &due, &x.AmountDueMinor, &seq, &term, &total); err != nil {
			return nil, 0, wrapDB(err)
		}
		x.DebtId, x.DueOn, x.Overdue = id, formatDate(due), due.Before(today)
		x.Kind = financev1.DebtKind_DEBT_KIND_BORROW
		if kind == "lend" {
			x.Kind = financev1.DebtKind_DEBT_KIND_LEND
		}
		if seq > 0 {
			x.Period = periodLabel(seq, term)
		}
		out = append(out, &x)
	}
	return out, total, wrapDB(rows.Err())
}

// dueScanLimit is how many dues of each kind are read to add up what is due in the month: far more than a family has.
const dueScanLimit = 1000

func firstN[T any](l []T, n int) []T {
	if len(l) > n {
		return l[:n]
	}
	return l
}

// dueThisMonth adds up, per currency, what is to be paid by the last day of the month of today (overdue included): the
// payments of the cards and the loans borrowed that are due by then (the lists the dashboard read already), and every open
// period of the installment plans.
func (s *Store) dueThisMonth(ctx context.Context, a Actor, today time.Time, cards []*financev1.CardDue, debts []*financev1.DebtDue) ([]*financev1.MonthDue, error) {
	end := time.Date(today.Year(), today.Month()+1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	last := formatDate(end)
	by := map[string]*financev1.MonthDue{}
	of := func(cur string) *financev1.MonthDue {
		if by[cur] == nil {
			by[cur] = &financev1.MonthDue{Currency: cur}
		}
		return by[cur]
	}
	for _, c := range cards {
		if c.DueOn <= last {
			of(c.Currency).CardsMinor += c.RegularOwedMinor
		}
	}
	for _, d := range debts {
		if d.Kind == financev1.DebtKind_DEBT_KIND_BORROW && d.DueOn <= last {
			of(d.Currency).DebtsMinor += d.AmountDueMinor
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT pl.currency, COALESCE(sum(p.amount_due_minor - p.paid_minor - p.waived_minor), 0)::bigint
		FROM finance_installment_plans pl JOIN finance_accounts ac ON ac.id = pl.account_id
		JOIN finance_installment_periods p ON p.plan_id = pl.id
		WHERE pl.workspace_id = $1 AND pl.status = 'active' AND `+canViewSQL("ac")+` AND `+openPeriodSQL+` AND p.due_on <= $3
		GROUP BY pl.currency`, a.WorkspaceID, a.UserID, end)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	for rows.Next() {
		var cur string
		var n int64
		if err := rows.Scan(&cur, &n); err != nil {
			return nil, wrapDB(err)
		}
		of(cur).InstallmentsMinor += n
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	keys := make([]string, 0, len(by))
	for k := range by {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*financev1.MonthDue, 0, len(keys))
	for _, k := range keys {
		out = append(out, by[k])
	}
	return out, nil
}

// openPeriodSQL is a period of a plan that can still be paid: not historical, not paid, waived or cancelled.
const openPeriodSQL = `p.historical = false AND p.status IN ('planned', 'charged', 'partially_paid')`

// upcomingInstallments is the first open period of every active plan on a card the caller can see, soonest first, and the
// number of open periods past their date (of all those plans, not only the listed ones).
func (s *Store) upcomingInstallments(ctx context.Context, a Actor, today time.Time, limit int) ([]*financev1.InstallmentDue, int32, int32, error) {
	rows, err := s.pool.Query(ctx, `SELECT pl.id::text, pl.account_id::text, pl.name, ac.name, pl.currency, np.due_on,
			np.amount_due_minor - np.paid_minor - np.waived_minor, np.seq, pl.installment_count, count(*) OVER()
		FROM finance_installment_plans pl JOIN finance_accounts ac ON ac.id = pl.account_id
		JOIN LATERAL (SELECT p.due_on, p.amount_due_minor, p.paid_minor, p.waived_minor, p.seq, p.id FROM finance_installment_periods p
			WHERE p.plan_id = pl.id AND `+openPeriodSQL+` ORDER BY p.due_on, p.seq LIMIT 1) np ON true
		WHERE pl.workspace_id = $1 AND pl.status = 'active' AND `+canViewSQL("ac")+`
		ORDER BY np.due_on, np.id LIMIT `+itoa(limit), a.WorkspaceID, a.UserID)
	if err != nil {
		return nil, 0, 0, wrapDB(err)
	}
	defer rows.Close()
	var out []*financev1.InstallmentDue
	var total int32
	for rows.Next() {
		var x financev1.InstallmentDue
		var due time.Time
		var seq, count int
		if err := rows.Scan(&x.PlanId, &x.AccountId, &x.PlanName, &x.AccountName, &x.Currency, &due, &x.RemainingMinor, &seq, &count, &total); err != nil {
			return nil, 0, 0, wrapDB(err)
		}
		x.DueOn, x.Overdue, x.Period = formatDate(due), due.Before(today), periodLabel(seq, count)
		out = append(out, &x)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, wrapDB(err)
	}
	var overdue int32
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM finance_installment_plans pl JOIN finance_accounts ac ON ac.id = pl.account_id
		JOIN finance_installment_periods p ON p.plan_id = pl.id
		WHERE pl.workspace_id = $1 AND pl.status = 'active' AND `+canViewSQL("ac")+` AND `+openPeriodSQL+` AND p.due_on < $3`,
		a.WorkspaceID, a.UserID, today).Scan(&overdue); err != nil {
		return nil, 0, 0, wrapDB(err)
	}
	return out, total, overdue, nil
}

// nextPaymentDue is the next time the day of the month dueDay comes, today included; a month without the day gives its last
// day. shift (nil: none) moves a date to a working day: a date that moves is compared after the move, so a due date on a
// Saturday still counts on the Sunday after it (it is paid on the Monday).
func nextPaymentDue(today time.Time, dueDay int, shift func(time.Time) time.Time) time.Time {
	first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	for n := 0; ; n++ {
		m := addMonths(first, n)
		d := time.Date(m.Year(), m.Month(), min(dueDay, addMonths(m, 1).AddDate(0, 0, -1).Day()), 0, 0, 0, 0, time.UTC)
		if shift != nil {
			d = shift(d)
		}
		if !d.Before(today) {
			return d
		}
	}
}

// upcomingCards is the next payment of every card (of the accounts the caller sees) that has a payment due day and owes
// something apart from its installments, soonest first. A card with a statement day asks what its statement asks (see
// cardStatementDue); one without asks its whole regular balance.
func (s *Store) upcomingCards(ctx context.Context, a Actor, accounts []*financev1.Account, today time.Time, limit int) ([]*financev1.CardDue, int32, error) {
	type card struct {
		ac            *financev1.Account
		regular, inst int64
	}
	var cards []card
	var shift func(time.Time) time.Time
	for _, ac := range accounts {
		if !ac.Liability || ac.Archived || ac.PaymentDueDay == 0 {
			continue
		}
		inst, _, err := installmentOwed(ctx, s.pool, ac.Id, ac.BalanceMinor)
		if err != nil {
			return nil, 0, wrapDB(err)
		}
		if ac.BalanceMinor-inst <= 0 {
			continue
		}
		cards = append(cards, card{ac, ac.BalanceMinor - inst, inst})
		if ac.PaymentDueNextBusinessDay && shift == nil {
			// asked once for the months around today: the last statement may be two months back, the next due date two months ahead
			if shift, _, err = s.dueShift(ctx, a.WorkspaceID, today.AddDate(0, -2, 0), 6); err != nil {
				return nil, 0, err
			}
		}
	}
	var out []*financev1.CardDue
	for _, c := range cards {
		var sh func(time.Time) time.Time
		if c.ac.PaymentDueNextBusinessDay {
			sh = shift
		}
		x := &financev1.CardDue{AccountId: c.ac.Id, AccountName: c.ac.Name, Currency: c.ac.Currency, RegularOwedMinor: c.regular, InstallmentOwedMinor: c.inst}
		if c.ac.StatementDay == 0 {
			x.DueOn = formatDate(nextPaymentDue(today, int(c.ac.PaymentDueDay), sh))
		} else {
			cy := statementCycleOf(today, int(c.ac.StatementDay), int(c.ac.StatementOffsetDays), int(c.ac.PaymentDueDay), sh)
			charges, err := s.chargesSince(ctx, c.ac.Id, cy.Stmt)
			if err != nil {
				return nil, 0, err
			}
			if unpaid := c.regular - charges; unpaid > 0 {
				// the statement that closed last still has something to pay: spending after it is not in it
				x.DueOn, x.StatementOn, x.RegularOwedMinor, x.Overdue = formatDate(cy.Due), formatDate(cy.Stmt), unpaid, today.After(cy.Due)
			} else {
				// that statement is paid: the next one is not closed yet, it holds what the card owes now
				x.DueOn, x.StatementOn, x.Estimated = formatDate(cy.NextDue), formatDate(cy.NextStmt), true
			}
		}
		out = append(out, x)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].DueOn < out[j].DueOn })
	total := int32(len(out))
	if len(out) > limit {
		out = out[:limit]
	}
	return out, total, nil
}

// ---- reports ----

// GetReport returns the analysis, the cash flow and the trends of the last `months` months ending at `month`. Scope
// FAMILY is the overview scope (the numbers of the dashboard), MINE the accounts the caller can see.
func (s *Store) GetReport(ctx context.Context, a Actor, req *financev1.GetReportRequest) (*financev1.GetReportResponse, error) {
	end, err := monthStart(req.GetMonth())
	if err != nil {
		return nil, err
	}
	n := int(req.GetMonths())
	if n != 1 && n != 3 && n != 6 && n != 12 {
		return nil, invalid("the range is 1, 3, 6 or 12 months")
	}
	cur, err := s.Currency(ctx, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	mine := req.GetScope() == financev1.ReportScope_REPORT_SCOPE_MINE
	start := end.AddDate(0, -(n - 1), 0)
	stop := end.AddDate(0, 1, 0)
	fl, err := flows(ctx, s.pool, a, mine, start, stop)
	if err != nil {
		return nil, wrapDB(err)
	}
	prev, err := flows(ctx, s.pool, a, mine, start.AddDate(0, -n, 0), start)
	if err != nil {
		return nil, wrapDB(err)
	}
	out := &financev1.GetReportResponse{Currency: cur}
	months := make([]time.Time, 0, n)
	idx := map[time.Time]int{}
	for m := start; m.Before(stop); m = m.AddDate(0, 1, 0) {
		idx[m] = len(months)
		months = append(months, m)
	}
	incCat, expCat, byMember := map[string]int64{}, map[string]int64{}, map[string]int64{}
	points := make([]*financev1.MonthPoint, len(months))
	for i, m := range months {
		points[i] = &financev1.MonthPoint{Month: m.Format("2006-01")}
		out.TrendMonths = append(out.TrendMonths, m.Format("2006-01"))
	}
	trend := map[string][]int64{}
	other := map[string]int64{}
	for k, v := range fl {
		if k.Currency != cur {
			if !k.Income {
				other[k.Currency] += v
			}
			continue
		}
		p := points[idx[k.Month]]
		if k.Income {
			out.IncomeMinor += v
			incCat[k.Category] += v
			p.IncomeMinor += v
		} else {
			out.ExpenseMinor += v
			expCat[k.Category] += v
			byMember[k.PaidBy] += v
			p.ExpenseMinor += v
			if trend[k.Category] == nil {
				trend[k.Category] = make([]int64, len(months))
			}
			trend[k.Category][idx[k.Month]] += v
		}
	}
	for _, p := range points {
		p.NetMinor = p.IncomeMinor - p.ExpenseMinor
	}
	out.NetMinor = out.IncomeMinor - out.ExpenseMinor
	for k, v := range prev {
		if !k.Income && k.Currency == cur {
			out.PreviousExpenseMinor += v
		}
	}
	out.ExpenseByCategory, out.IncomeByCategory = ranked(expCat), ranked(incCat)
	if a.Family() {
		out.ExpenseByMember = ranked(byMember)
	}
	out.OtherCurrencies = moneyList(other)
	for _, r := range ranked(expCat) {
		out.Trends = append(out.Trends, &financev1.CategoryTrend{CategoryId: r.Id, MonthlyMinor: trend[r.Id]})
	}

	// adjustments per month and the flow of each account, from the ledger entries
	args := []any{a.WorkspaceID}
	scope := overviewSQL("ac", a.Family())
	if mine {
		args = append(args, a.UserID)
		scope = canViewSQL("ac")
	}
	args = append(args, start, stop)
	pf, pt := "$"+itoa(len(args)-1), "$"+itoa(len(args))
	erows, err := s.pool.Query(ctx, `SELECT e.account_id::text, date_trunc('month', e.occurred_on)::date, e.entry_type, ac.currency,
		sum(CASE WHEN e.direction = 'credit' THEN e.amount_minor ELSE -e.amount_minor END)::bigint
		FROM finance_ledger_entries e JOIN finance_accounts ac ON ac.id = e.account_id
		WHERE e.workspace_id = $1 AND e.occurred_on >= `+pf+` AND e.occurred_on < `+pt+` AND `+scope+`
		GROUP BY 1, 2, 3, 4`, args...)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer erows.Close()
	flowOf := map[string]*financev1.AccountFlow{}
	var order []string
	for erows.Next() {
		var id, typ, c string
		var m time.Time
		var net int64 // credits - debits
		if err := erows.Scan(&id, &m, &typ, &c, &net); err != nil {
			return nil, wrapDB(err)
		}
		f := flowOf[id]
		if f == nil {
			f = &financev1.AccountFlow{AccountId: id}
			flowOf[id] = f
			order = append(order, id)
		}
		switch typ {
		case "income", "refund":
			f.InflowMinor += net
		case "expense":
			f.OutflowMinor += -net
		case "transfer_in":
			f.TransfersInMinor += net
		case "transfer_out":
			f.TransfersOutMinor += -net
		case "adjustment":
			if c == cur {
				points[idx[m]].AdjustmentsMinor += net
			}
		}
	}
	if err := erows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	sort.Strings(order)
	for _, id := range order {
		out.AccountFlow = append(out.AccountFlow, flowOf[id])
	}
	out.CashFlow = points

	// the biggest expenses the caller can see
	rows, err := s.pool.Query(ctx, txSelect()+` AND t.type = 'expense' AND t.voided_at IS NULL AND t.status = 'posted' AND t.currency = $3 AND t.occurred_on >= $4 AND t.occurred_on < $5
		ORDER BY t.amount_minor DESC, t.id LIMIT 10`, a.WorkspaceID, a.UserID, cur, start, stop)
	if err != nil {
		return nil, wrapDB(err)
	}
	out.TopTransactions, err = scanTxs(ctx, s.pool, rows)
	if err != nil {
		return nil, wrapDB(err)
	}
	return out, nil
}

// ---- reconciliation ----

// Reconcile checks the invariants of the data of a workspace (all workspaces when workspaceID is empty) and returns a
// description of every violation; it returns nothing when the ledger and the business records agree. Used by the tests
// after every sequence of operations and available to operations.
func (s *Store) Reconcile(ctx context.Context, workspaceID string) ([]string, error) {
	var problems []string
	run := func(what, sql string) error {
		rows, err := s.pool.Query(ctx, sql, workspaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				return err
			}
			problems = append(problems, what+": "+d)
		}
		return rows.Err()
	}
	const scope = `($1 = '' OR t.workspace_id::text = $1)`
	checks := []struct{ what, sql string }{
		// a posted transaction (not voided) has entries that net to its amount, a voided one nets to zero
		{"income/expense/refund entry", `SELECT t.id::text FROM finance_transactions t WHERE ` + scope + ` AND t.type IN ('income', 'expense', 'refund') AND t.voided_at IS NULL AND t.status = 'posted'
			AND abs(COALESCE((SELECT sum(CASE WHEN e.direction = 'credit' THEN e.amount_minor ELSE -e.amount_minor END) FROM finance_ledger_entries e
				WHERE e.transaction_id = t.id), 0)) <> t.amount_minor`},
		{"voided transaction does not net to zero", `SELECT t.id::text FROM finance_transactions t WHERE ` + scope + ` AND t.voided_at IS NOT NULL AND t.debt_payment_id IS NULL
			AND EXISTS (SELECT 1 FROM finance_ledger_entries e WHERE e.transaction_id = t.id GROUP BY e.account_id
				HAVING sum(CASE WHEN e.direction = 'credit' THEN e.amount_minor ELSE -e.amount_minor END) <> 0)`},
		// a transfer: one out and one in of the same amount, and its fee
		{"transfer legs", `SELECT t.id::text FROM finance_transactions t WHERE ` + scope + ` AND t.type = 'transfer' AND t.voided_at IS NULL AND t.status = 'posted' AND (
			COALESCE((SELECT sum(CASE WHEN e.direction = 'debit' THEN e.amount_minor ELSE -e.amount_minor END) FROM finance_ledger_entries e
				WHERE e.transaction_id = t.id AND e.entry_type = 'transfer_out'), 0) <> t.amount_minor
			OR COALESCE((SELECT sum(CASE WHEN e.direction = 'credit' THEN e.amount_minor ELSE -e.amount_minor END) FROM finance_ledger_entries e
				WHERE e.transaction_id = t.id AND e.entry_type = 'transfer_in'), 0) <> t.amount_minor
			OR COALESCE((SELECT sum(CASE WHEN e.direction = 'debit' THEN e.amount_minor ELSE -e.amount_minor END) FROM finance_ledger_entries e
				WHERE e.transaction_id = t.id AND e.entry_type = 'expense'), 0) <> t.fee_minor)`},
		// a planned transaction has no entries
		{"planned transaction has entries", `SELECT t.id::text FROM finance_transactions t WHERE ` + scope + ` AND t.status = 'planned'
			AND EXISTS (SELECT 1 FROM finance_ledger_entries e WHERE e.transaction_id = t.id)`},
		// a reversal mirrors its original
		{"reversal mirror", `SELECT r.id::text FROM finance_ledger_entries r JOIN finance_ledger_entries o ON o.id = r.reverses_entry_id
			WHERE ($1 = '' OR r.workspace_id::text = $1) AND (o.account_id <> r.account_id OR o.amount_minor <> r.amount_minor OR o.direction = r.direction OR o.currency <> r.currency)`},
		{"entry currency", `SELECT e.id::text FROM finance_ledger_entries e JOIN finance_accounts a ON a.id = e.account_id
			WHERE ($1 = '' OR e.workspace_id::text = $1) AND e.currency <> a.currency`},
		// refunds never exceed their purchase
		{"refunds exceed the purchase", `SELECT t.id::text FROM finance_transactions t WHERE ` + scope + ` AND t.type = 'expense'
			AND COALESCE((SELECT sum(r.amount_minor) FROM finance_transactions r WHERE r.refund_of_transaction_id = t.id AND r.voided_at IS NULL), 0) > t.amount_minor`},
		// debts: the entry of the debt, the principal entries of the payments, a non-negative outstanding
		{"debt entry", `SELECT d.id::text FROM finance_debts d WHERE ($1 = '' OR d.workspace_id::text = $1) AND d.voided_at IS NULL
			AND NOT d.existing AND abs(COALESCE((SELECT sum(CASE WHEN e.direction = 'credit' THEN e.amount_minor ELSE -e.amount_minor END) FROM finance_ledger_entries e WHERE e.debt_id = d.id), 0)) <> d.principal_minor`},
		{"existing debt has a lend/borrow entry", `SELECT d.id::text FROM finance_debts d WHERE ($1 = '' OR d.workspace_id::text = $1) AND d.existing
			AND EXISTS (SELECT 1 FROM finance_ledger_entries e WHERE e.debt_id = d.id)`},
		// installments: a plan is metadata, the periods are written by recomputePeriod only, and the sums hold (V64)
		{"installment period paid", `SELECT p.id::text FROM finance_installment_periods p WHERE ($1 = '' OR p.workspace_id::text = $1)
			AND p.paid_minor <> p.direct_paid_minor + COALESCE((SELECT sum(x.amount_minor) FROM finance_installment_payments x WHERE x.period_id = p.id AND x.voided_at IS NULL), 0)`},
		{"installment period status", `SELECT p.id::text FROM finance_installment_periods p JOIN finance_installment_plans pl ON pl.id = p.plan_id WHERE ($1 = '' OR p.workspace_id::text = $1)
			AND p.status <> CASE WHEN pl.status IN ('cancelled', 'settled') AND p.paid_minor + p.waived_minor < p.amount_due_minor THEN 'cancelled'
				WHEN p.paid_minor + p.waived_minor >= p.amount_due_minor THEN CASE WHEN p.waived_minor > 0 THEN 'waived' ELSE 'paid' END
				WHEN p.paid_minor > 0 THEN 'partially_paid' WHEN p.charged_on IS NOT NULL THEN 'charged' ELSE 'planned' END`},
		// categories: no copy of a system category inside a workspace, every use points at a category the workspace may use
		{"workspace copy of a system category", `SELECT c.id::text FROM finance_categories c WHERE ($1 = '' OR c.workspace_id::text = $1) AND c.workspace_id IS NOT NULL AND c.system_key IS NOT NULL`},
		{"split of a category of another workspace", `SELECT sp.id::text FROM finance_transaction_splits sp JOIN finance_categories c ON c.id = sp.category_id
			WHERE ($1 = '' OR sp.workspace_id::text = $1) AND c.workspace_id IS NOT NULL AND c.workspace_id <> sp.workspace_id`},
		{"budget rule of a category of another workspace", `SELECT r.id::text FROM finance_budget_rules r JOIN finance_categories c ON c.id = r.category_id
			WHERE ($1 = '' OR r.workspace_id::text = $1) AND c.workspace_id IS NOT NULL AND c.workspace_id <> r.workspace_id`},
		{"debt payment points at a category that is not usable", `SELECT p.id::text FROM finance_debt_payments p
			WHERE ($1 = '' OR p.workspace_id::text = $1) AND (
			(p.interest_category_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM finance_categories c WHERE c.id = p.interest_category_id AND (c.workspace_id IS NULL OR c.workspace_id = p.workspace_id)))
			OR (p.fee_category_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM finance_categories c WHERE c.id = p.fee_category_id AND (c.workspace_id IS NULL OR c.workspace_id = p.workspace_id))))`},
		{"names of a workspace on a category of its own", `SELECT n.category_id::text FROM finance_category_names n JOIN finance_categories c ON c.id = n.category_id
			WHERE ($1 = '' OR n.workspace_id::text = $1) AND n.workspace_id IS NOT NULL AND c.workspace_id IS NOT NULL`},
		{"installment plan sums", invariantSQL + ` AND ($1 = '' OR pl.workspace_id::text = $1)`},
		{"historical installment period has payments or entries", `SELECT p.id::text FROM finance_installment_periods p WHERE ($1 = '' OR p.workspace_id::text = $1) AND p.historical
			AND (EXISTS (SELECT 1 FROM finance_installment_payments x WHERE x.period_id = p.id) OR p.charge_transaction_id IS NOT NULL OR p.accrual_transaction_id IS NOT NULL)`},
		{"transfer allocated beyond its amount", `SELECT t.id::text FROM finance_transactions t WHERE ($1 = '' OR t.workspace_id::text = $1) AND t.type = 'transfer'
			AND COALESCE((SELECT sum(x.amount_minor) FROM finance_installment_payments x WHERE x.transaction_id = t.id AND x.voided_at IS NULL), 0)
			  + COALESCE((SELECT sum(x.transfer_allocated_minor) FROM finance_installment_settlements x WHERE x.transfer_transaction_id = t.id AND x.voided_at IS NULL), 0) > t.amount_minor`},
		{"installment payment is not into the card of its plan", `SELECT x.id::text FROM finance_installment_payments x JOIN finance_installment_plans pl ON pl.id = x.plan_id
			JOIN finance_transactions t ON t.id = x.transaction_id WHERE ($1 = '' OR x.workspace_id::text = $1) AND x.voided_at IS NULL AND (t.to_account_id <> pl.account_id OR t.voided_at IS NOT NULL)`},
		{"imported plans exceed the opening balance", `SELECT a.id::text FROM finance_accounts a WHERE ($1 = '' OR a.workspace_id::text = $1)
			AND COALESCE((SELECT sum(pl.opening_remaining_minor) FROM finance_installment_plans pl WHERE pl.account_id = a.id AND pl.imported AND pl.status = 'active'), 0) > ` + openingSQL("a")},
		{"debt principal paid", `SELECT d.id::text FROM finance_debts d WHERE ($1 = '' OR d.workspace_id::text = $1)
			AND abs(COALESCE((SELECT sum(CASE WHEN e.direction = 'credit' THEN e.amount_minor ELSE -e.amount_minor END) FROM finance_ledger_entries e
				JOIN finance_debt_payments p ON p.id = e.debt_payment_id WHERE p.debt_id = d.id), 0))
			<> COALESCE((SELECT sum(p.principal_minor) FROM finance_debt_payments p WHERE p.debt_id = d.id AND p.voided_at IS NULL), 0)`},
		{"negative outstanding", `SELECT d.id::text FROM finance_debts d WHERE ($1 = '' OR d.workspace_id::text = $1) AND d.voided_at IS NULL AND ` + outstandingSQL + ` < 0`},
		{"interest and fee of a payment", `SELECT p.id::text FROM finance_debt_payments p WHERE ($1 = '' OR p.workspace_id::text = $1) AND p.voided_at IS NULL
			AND p.interest_minor + p.fee_minor <> COALESCE((SELECT sum(t.amount_minor) FROM finance_transactions t WHERE t.debt_payment_id = p.id AND t.voided_at IS NULL), 0)`},
		// savings goals: an allocation is never negative, in the currency of its goal and of its (asset) account, and an
		// archived goal holds nothing
		{"negative savings allocation", `SELECT x.goal_id::text || ' ' || x.account_id::text FROM finance_savings_entries x WHERE ($1 = '' OR x.workspace_id::text = $1)
			GROUP BY x.goal_id, x.account_id HAVING sum(` + allocSQL + `) < 0`},
		{"savings entry currency", `SELECT x.id::text FROM finance_savings_entries x JOIN finance_savings_goals g ON g.id = x.goal_id JOIN finance_accounts a ON a.id = x.account_id
			WHERE ($1 = '' OR x.workspace_id::text = $1) AND (x.currency <> g.currency OR x.currency <> a.currency)`},
		{"savings on a non-asset account", `SELECT x.id::text FROM finance_savings_entries x JOIN finance_accounts a ON a.id = x.account_id
			WHERE ($1 = '' OR x.workspace_id::text = $1) AND a.class <> 'asset'`},
		{"savings use over its source", `SELECT x.transaction_id::text FROM finance_savings_entries x JOIN finance_transactions t ON t.id = x.transaction_id
			WHERE ($1 = '' OR x.workspace_id::text = $1) GROUP BY x.transaction_id, t.amount_minor HAVING sum(` + usedSQL + `) > t.amount_minor OR sum(` + usedSQL + `) < 0`},
		{"savings use over its payment", `SELECT x.debt_payment_id::text FROM finance_savings_entries x JOIN finance_debt_payments p ON p.id = x.debt_payment_id
			WHERE ($1 = '' OR x.workspace_id::text = $1) GROUP BY x.debt_payment_id, p.principal_minor, p.interest_minor, p.fee_minor
			HAVING sum(` + usedSQL + `) > p.principal_minor + p.interest_minor + p.fee_minor OR sum(` + usedSQL + `) < 0`},
		{"archived goal holds an allocation", `SELECT g.id::text FROM finance_savings_goals g WHERE ($1 = '' OR g.workspace_id::text = $1) AND g.archived_at IS NOT NULL
			AND COALESCE((SELECT sum(` + allocSQL + `) FROM finance_savings_entries x WHERE x.goal_id = g.id), 0) <> 0`},
	}
	for _, c := range checks {
		if err := run(c.what, c.sql); err != nil {
			return nil, wrapDB(err)
		}
	}
	// per workspace and currency the sum of the transfers out equals the sum of the transfers in
	rows, err := s.pool.Query(ctx, `SELECT e.workspace_id::text || ' ' || e.currency FROM finance_ledger_entries e
		WHERE ($1 = '' OR e.workspace_id::text = $1) AND e.entry_type IN ('transfer_out', 'transfer_in') GROUP BY e.workspace_id, e.currency
		HAVING sum(CASE WHEN e.entry_type = 'transfer_out' THEN (CASE WHEN e.direction = 'debit' THEN e.amount_minor ELSE -e.amount_minor END) ELSE 0 END)
		    <> sum(CASE WHEN e.entry_type = 'transfer_in' THEN (CASE WHEN e.direction = 'credit' THEN e.amount_minor ELSE -e.amount_minor END) ELSE 0 END)`, workspaceID)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		problems = append(problems, "transfers out and in differ: "+d)
	}
	return problems, rows.Err()
}

var _ pgx.Tx
