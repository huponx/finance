package store

import (
	"context"
	"fmt"
	"sort"
	"time"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// querier is what a pool and a transaction share.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// A budget is an effective-dated rule: [effective_from, effective_to) in whole months. The budget of a month is the rule
// whose period contains it, so a new amount never rewrites an earlier month. Only effective_to of a rule ever changes
// (to close it); a rule that covered a past month is never deleted (a trigger of the table enforces both).

func (s *Store) lockBudgets(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('finance-budgets:' || $1::text, 0))`, workspaceID)
	return err
}

// categoryClause is the SQL of "the rules of this scope": the workspace budget (no category) or one category.
func categoryClause(categoryID string) (string, []any) {
	if categoryID == "" {
		return `category_id IS NULL`, nil
	}
	return `category_id = $3::uuid`, []any{categoryID}
}

// endRules deletes the rules of the scope that start in or after `from` (none of them covered a past month, from being
// the current month or later) and closes the one that is running at `from`.
func endRules(ctx context.Context, tx pgx.Tx, workspaceID, categoryID string, from time.Time) error {
	clause, extra := categoryClause(categoryID)
	args := append([]any{workspaceID, from}, extra...)
	if _, err := tx.Exec(ctx, `DELETE FROM finance_budget_rules WHERE workspace_id = $1 AND `+clause+` AND effective_from >= $2`, args...); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE finance_budget_rules SET effective_to = $2 WHERE workspace_id = $1 AND `+clause+`
		AND effective_from < $2 AND (effective_to IS NULL OR effective_to > $2)`, args...)
	return err
}

func (s *Store) checkFrom(raw string) (time.Time, error) {
	from, err := monthStart(raw)
	if err != nil {
		return time.Time{}, err
	}
	if from.Before(s.currentMonth()) {
		return time.Time{}, precondition(ReasonPastMonth, "a budget applies from the current month or later: past months are frozen")
	}
	return from, nil
}

// validateAllocation checks, for every month from `from` on, that the category budgets add up to at most the workspace
// budget (when there is one). The rules are constant between change points, so only the change points are checked.
func validateAllocation(ctx context.Context, tx pgx.Tx, workspaceID string, from time.Time) error {
	points := map[time.Time]bool{from: true}
	rows, err := tx.Query(ctx, `SELECT effective_from, effective_to FROM finance_budget_rules WHERE workspace_id = $1
		AND (effective_to IS NULL OR effective_to > $2)`, workspaceID, from)
	if err != nil {
		return err
	}
	for rows.Next() {
		var f time.Time
		var t *time.Time
		if err := rows.Scan(&f, &t); err != nil {
			rows.Close()
			return err
		}
		if !f.Before(from) {
			points[f] = true
		}
		if t != nil && !t.Before(from) {
			points[*t] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	months := make([]time.Time, 0, len(points))
	for m := range points {
		months = append(months, m)
	}
	sort.Slice(months, func(i, j int) bool { return months[i].Before(months[j]) })
	for _, m := range months {
		var budget *int64
		var allocated int64
		err := tx.QueryRow(ctx, `SELECT
			(SELECT amount_minor FROM finance_budget_rules WHERE workspace_id = $1 AND category_id IS NULL AND effective_from <= $2 AND (effective_to IS NULL OR effective_to > $2)),
			COALESCE((SELECT sum(amount_minor) FROM finance_budget_rules WHERE workspace_id = $1 AND category_id IS NOT NULL AND effective_from <= $2 AND (effective_to IS NULL OR effective_to > $2)), 0)::bigint`,
			workspaceID, m).Scan(&budget, &allocated)
		if err != nil {
			return err
		}
		if budget != nil && allocated > *budget {
			return precondition(ReasonOverBudget, fmt.Sprintf("the category budgets add up to %d, which is %d over the workspace budget of %d in %s: lower a category or raise the workspace budget first",
				allocated, allocated-*budget, *budget, m.Format("2006-01")))
		}
	}
	return nil
}

func ruleProto(id, categoryID string, amount int64, from time.Time, to *time.Time) *financev1.BudgetRule {
	r := &financev1.BudgetRule{Id: id, CategoryId: categoryID, AmountMinor: amount, EffectiveFrom: formatDate(from)}
	if to != nil {
		r.EffectiveTo = formatDate(*to)
	}
	return r
}

func (s *Store) setRule(ctx context.Context, a Actor, categoryID string, amount int64, fromRaw string) (*financev1.BudgetRule, error) {
	if err := requireManager(a, "sets budgets"); err != nil {
		return nil, err
	}
	if amount < 0 {
		return nil, invalid("a budget cannot be negative")
	}
	from, err := s.checkFrom(fromRaw)
	if err != nil {
		return nil, err
	}
	var out *financev1.BudgetRule
	err = s.tx(ctx, func(tx pgx.Tx) error {
		if err := s.lockBudgets(ctx, tx, a.WorkspaceID); err != nil {
			return err
		}
		if categoryID != "" {
			c, err := loadCategory(ctx, tx, a.WorkspaceID, categoryID, false)
			if err != nil {
				return err
			}
			if c.Kind != financev1.CategoryKind_CATEGORY_KIND_EXPENSE {
				return invalid("only an expense category has a budget")
			}
			if c.Archived {
				return precondition(ReasonArchived, "the category is archived")
			}
		}
		if err := endRules(ctx, tx, a.WorkspaceID, categoryID, from); err != nil {
			return err
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_budget_rules (workspace_id, category_id, amount_minor, effective_from, created_by)
			VALUES ($1, NULLIF($2, '')::uuid, $3, $4, $5::uuid) RETURNING id::text`, a.WorkspaceID, categoryID, amount, from, a.UserID).Scan(&id); err != nil {
			return err
		}
		if err := validateAllocation(ctx, tx, a.WorkspaceID, from); err != nil {
			return err
		}
		out = ruleProto(id, categoryID, amount, from, nil)
		return nil
	})
	return out, err
}

// SetWorkspaceBudget sets the workspace budget from a month on.
func (s *Store) SetWorkspaceBudget(ctx context.Context, a Actor, req *financev1.SetWorkspaceBudgetRequest) (*financev1.SetWorkspaceBudgetResponse, error) {
	r, err := s.setRule(ctx, a, "", req.GetAmountMinor(), req.GetEffectiveFrom())
	if err != nil {
		return nil, err
	}
	return &financev1.SetWorkspaceBudgetResponse{Rule: r}, nil
}

// SetCategoryBudget sets the budget of an expense category from a month on.
func (s *Store) SetCategoryBudget(ctx context.Context, a Actor, req *financev1.SetCategoryBudgetRequest) (*financev1.SetCategoryBudgetResponse, error) {
	if req.GetCategoryId() == "" {
		return nil, invalid("category_id is required")
	}
	r, err := s.setRule(ctx, a, req.GetCategoryId(), req.GetAmountMinor(), req.GetEffectiveFrom())
	if err != nil {
		return nil, err
	}
	return &financev1.SetCategoryBudgetResponse{Rule: r}, nil
}

// ClearBudget ends a budget (the workspace one or a category's) from a month on.
func (s *Store) ClearBudget(ctx context.Context, a Actor, req *financev1.ClearBudgetRequest) (*financev1.ClearBudgetResponse, error) {
	if err := requireManager(a, "clears budgets"); err != nil {
		return nil, err
	}
	from, err := s.checkFrom(req.GetEffectiveFrom())
	if err != nil {
		return nil, err
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		if err := s.lockBudgets(ctx, tx, a.WorkspaceID); err != nil {
			return err
		}
		if req.GetCategoryId() != "" {
			if _, err := loadCategory(ctx, tx, a.WorkspaceID, req.GetCategoryId(), false); err != nil {
				return err
			}
		}
		return endRules(ctx, tx, a.WorkspaceID, req.GetCategoryId(), from)
	})
	if err != nil {
		return nil, err
	}
	return &financev1.ClearBudgetResponse{}, nil
}

// ListBudgetHistory lists every rule of the workspace budget or of a category, newest first.
func (s *Store) ListBudgetHistory(ctx context.Context, a Actor, req *financev1.ListBudgetHistoryRequest) (*financev1.ListBudgetHistoryResponse, error) {
	q := `SELECT id::text, COALESCE(category_id::text, ''), amount_minor, effective_from, effective_to FROM finance_budget_rules WHERE workspace_id = $1`
	args := []any{a.WorkspaceID}
	if req.GetCategoryId() == "" {
		q += ` AND category_id IS NULL`
	} else {
		q += ` AND category_id = $2::uuid`
		args = append(args, req.GetCategoryId())
	}
	rows, err := s.pool.Query(ctx, q+` ORDER BY effective_from DESC`, args...)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	out := &financev1.ListBudgetHistoryResponse{}
	for rows.Next() {
		var id, cat string
		var amount int64
		var from time.Time
		var to *time.Time
		if err := rows.Scan(&id, &cat, &amount, &from, &to); err != nil {
			return nil, wrapDB(err)
		}
		out.Rules = append(out.Rules, ruleProto(id, cat, amount, from, to))
	}
	return out, wrapDB(rows.Err())
}

// spentByCategory is what was spent in a month per expense category and, apart, in the other currencies: expense
// splits, the fee of transfers, minus the refunds, of the accounts in the family overview scope (a personal workspace:
// all of them). The workspace currency only is counted per category.
func spentByCategory(ctx context.Context, q querier, a Actor, month time.Time, currency string) (map[string]int64, map[string]int64, error) {
	rows, err := q.Query(ctx, `SELECT s.category_id::text, t.currency, sum(CASE WHEN t.type = 'refund' THEN -s.amount_minor ELSE s.amount_minor END)::bigint
		FROM finance_transaction_splits s
		JOIN finance_transactions t ON t.id = s.transaction_id
		JOIN finance_accounts sa ON sa.id = COALESCE(t.account_id, t.fee_account_id)
		WHERE t.workspace_id = $1 AND t.voided_at IS NULL AND t.status = 'posted' AND t.occurred_on >= $2 AND t.occurred_on < $3 AND s.split_kind = 'expense'
		  AND `+overviewSQL("sa", a.Family())+`
		GROUP BY s.category_id, t.currency`, a.WorkspaceID, month, month.AddDate(0, 1, 0))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	by, other := map[string]int64{}, map[string]int64{}
	for rows.Next() {
		var cat, cur string
		var amount int64
		if err := rows.Scan(&cat, &cur, &amount); err != nil {
			return nil, nil, err
		}
		if cur == currency {
			by[cat] += amount
		} else {
			other[cur] += amount
		}
	}
	return by, other, rows.Err()
}

type ruleAt struct {
	Amount int64
	From   time.Time
}

// rulesAt returns the rules in force in a month: the workspace budget under "" and the categories by id.
func rulesAt(ctx context.Context, q querier, workspaceID string, month time.Time) (map[string]ruleAt, error) {
	rows, err := q.Query(ctx, `SELECT COALESCE(category_id::text, ''), amount_minor, effective_from FROM finance_budget_rules
		WHERE workspace_id = $1 AND effective_from <= $2 AND (effective_to IS NULL OR effective_to > $2)`, workspaceID, month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ruleAt{}
	for rows.Next() {
		var cat string
		var r ruleAt
		if err := rows.Scan(&cat, &r.Amount, &r.From); err != nil {
			return nil, err
		}
		out[cat] = r
	}
	return out, rows.Err()
}

func budgetLine(cat string, r ruleAt, has bool, spent int64) *financev1.BudgetLine {
	l := &financev1.BudgetLine{CategoryId: cat, SpentMinor: spent}
	if has {
		l.HasBudget, l.BudgetMinor, l.EffectiveFrom = true, r.Amount, formatDate(r.From)
		l.RemainingMinor = r.Amount - spent
	}
	return l
}

// monthBudget is the figures of a month: the rules in force, what was spent per category (the workspace currency) and in
// total, and what was spent in the other currencies. The lines of the budgets screen and the budget alerts both read it,
// so they always show the same numbers.
type monthBudget struct {
	Currency string
	Rules    map[string]ruleAt
	Spent    map[string]int64
	Total    int64
	Other    map[string]int64
}

func (s *Store) monthBudget(ctx context.Context, a Actor, month time.Time) (monthBudget, error) {
	cur, err := s.Currency(ctx, a.WorkspaceID)
	if err != nil {
		return monthBudget{}, err
	}
	rules, err := rulesAt(ctx, s.pool, a.WorkspaceID, month)
	if err != nil {
		return monthBudget{}, wrapDB(err)
	}
	by, other, err := spentByCategory(ctx, s.pool, a, month, cur)
	if err != nil {
		return monthBudget{}, wrapDB(err)
	}
	var total int64
	for _, v := range by {
		total += v
	}
	return monthBudget{Currency: cur, Rules: rules, Spent: by, Total: total, Other: other}, nil
}

// ListBudgets returns the budgets in force in a month with what was spent and what is left. A past month returns the
// amounts that applied then.
func (s *Store) ListBudgets(ctx context.Context, a Actor, req *financev1.ListBudgetsRequest) (*financev1.ListBudgetsResponse, error) {
	month, err := monthStart(req.GetMonth())
	if err != nil {
		return nil, err
	}
	mb, err := s.monthBudget(ctx, a, month)
	if err != nil {
		return nil, err
	}
	rules, by := mb.Rules, mb.Spent
	rows, err := s.pool.Query(ctx, `SELECT c.id::text, (c.archived_at IS NOT NULL OR EXISTS (SELECT 1 FROM finance_workspace_hidden_categories h WHERE h.category_id = c.id AND h.workspace_id = $1))
		FROM finance_categories c WHERE `+visibleSQL+` AND c.kind = 'expense' ORDER BY lower(c.name), c.id`, a.WorkspaceID)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	out := &financev1.ListBudgetsResponse{Currency: mb.Currency, OtherCurrenciesSpent: moneyList(mb.Other)}
	var allocated int64
	for rows.Next() {
		var id string
		var archived bool
		if err := rows.Scan(&id, &archived); err != nil {
			return nil, wrapDB(err)
		}
		r, has := rules[id]
		spent := by[id]
		if has {
			allocated += r.Amount
		}
		if archived && !has && spent == 0 {
			continue
		}
		out.Categories = append(out.Categories, budgetLine(id, r, has, spent))
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	ws, hasWS := rules[""]
	out.Workspace = budgetLine("", ws, hasWS, mb.Total)
	out.AllocatedMinor = allocated
	if hasWS {
		out.UnallocatedMinor = ws.Amount - allocated
	}
	return out, nil
}
