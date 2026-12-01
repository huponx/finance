package store

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// Moving accounts between workspaces. An account, its whole history (same ids: transactions, splits, ledger entries,
// debts, payments, adjustments) and every account linked to it by a transfer, a refund or a debt payment change
// workspace together, in one database transaction. See finance/README.md ("Moving accounts") and V59.

// Reasons of a refused move.
const (
	ReasonGroupIncomplete = "group_incomplete"
	ReasonNotOwner        = "not_owner"
)

// ReasonHasAllocation: savings goals hold (or held) an allocation on the account.
const ReasonHasAllocation = "has_allocation"

// MaxMoveAccounts bounds a request (a group can be every account of a workspace).
const MaxMoveAccounts = 200

type moveAccount struct {
	ID, Name, Currency, Owner string
	Viewable                  bool
}

type moveEdge struct{ to, kind string }

// moveCategory is a category the moved rows use, and what becomes of it in the target.
type moveCategory struct {
	ID, Kind, Name, Icon, Colour, Key string
	Archived                          bool
	Action, TargetID                  string
}

type movePlan struct {
	group      []*financev1.AccountMoveItem
	ids        []string // sorted
	accounts   map[string]moveAccount
	blockers   []*financev1.AccountMoveBlocker
	counts     *financev1.AccountMoveCounts
	categories []*moveCategory
	dropped    []*financev1.DroppedGrant
	currencies []string
}

func cleanMoveIDs(ids []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		u, err := uuid.Parse(id)
		if err != nil {
			return nil, invalid("an account id is not valid")
		}
		id = u.String()
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, invalid("choose the account to move")
	}
	if len(out) > MaxMoveAccounts {
		return nil, invalid("too many accounts to move at once")
	}
	return out, nil
}

// lockAccounts locks the accounts in id order (no deadlock between two moves or a transfer).
func lockAccounts(ctx context.Context, tx pgx.Tx, workspaceID string, ids []string) error {
	rows, err := tx.Query(ctx, `SELECT id FROM finance_accounts WHERE workspace_id = $1 AND id = ANY($2::uuid[]) ORDER BY id FOR UPDATE`, workspaceID, ids)
	if err != nil {
		return err
	}
	rows.Close()
	return rows.Err()
}

// loadMoveAccounts reads the accounts of the workspace as the caller sees them: the name of an account the caller
// cannot view is not told.
func loadMoveAccounts(ctx context.Context, tx pgx.Tx, a Actor, ids []string) (map[string]moveAccount, error) {
	rows, err := tx.Query(ctx, `SELECT a.id::text, a.name, a.currency, COALESCE(a.owner_user_id::text, ''), `+canViewSQL("a")+`
		FROM finance_accounts a WHERE a.workspace_id = $1 AND a.id = ANY($3::uuid[])`, a.WorkspaceID, a.UserID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]moveAccount{}
	for rows.Next() {
		var m moveAccount
		if err := rows.Scan(&m.ID, &m.Name, &m.Currency, &m.Owner, &m.Viewable); err != nil {
			return nil, err
		}
		if !m.Viewable {
			m.Name = ""
		}
		out[m.ID] = m
	}
	return out, rows.Err()
}

// groupOf returns the accounts that must move with the requested ones: the connected component of the account-to-account
// links of the workspace (a transfer and its fee account, a refund and its purchase on another account, a debt and the
// account of each of its payments, a debt payment and the transaction it made). Requested accounts come first.
func groupOf(ctx context.Context, tx pgx.Tx, a Actor, requested []string) ([]*financev1.AccountMoveItem, error) {
	found, err := loadMoveAccounts(ctx, tx, a, requested)
	if err != nil {
		return nil, err
	}
	for _, id := range requested {
		if m, ok := found[id]; !ok || !m.Viewable {
			return nil, notFound("account")
		}
	}
	rows, err := tx.Query(ctx, `SELECT a::text, b::text, kind FROM (
			SELECT from_account_id a, to_account_id b, 'transfer' kind FROM finance_transactions WHERE workspace_id = $1 AND type = 'transfer'
			UNION ALL SELECT from_account_id, fee_account_id, 'transfer' FROM finance_transactions WHERE workspace_id = $1 AND type = 'transfer' AND fee_account_id IS NOT NULL
			UNION ALL SELECT r.account_id, p.account_id, 'refund' FROM finance_transactions r
				JOIN finance_transactions p ON p.id = r.refund_of_transaction_id AND p.workspace_id = r.workspace_id
				WHERE r.workspace_id = $1 AND r.type = 'refund'
			UNION ALL SELECT d.account_id, pay.account_id, 'debt' FROM finance_debts d
				JOIN finance_debt_payments pay ON pay.debt_id = d.id AND pay.workspace_id = d.workspace_id WHERE d.workspace_id = $1
			UNION ALL SELECT pay.account_id, t.account_id, 'debt' FROM finance_transactions t
				JOIN finance_debt_payments pay ON pay.id = t.debt_payment_id AND pay.workspace_id = t.workspace_id
				WHERE t.workspace_id = $1 AND t.account_id IS NOT NULL
		) e WHERE a IS NOT NULL AND b IS NOT NULL AND a <> b ORDER BY 1, 2, 3`, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	adj := map[string][]moveEdge{}
	for rows.Next() {
		var x, y, kind string
		if err := rows.Scan(&x, &y, &kind); err != nil {
			rows.Close()
			return nil, err
		}
		adj[x] = append(adj[x], moveEdge{y, kind})
		adj[y] = append(adj[y], moveEdge{x, kind})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type reached struct{ reason, via string }
	seen := map[string]reached{}
	var order []string
	for _, id := range requested {
		seen[id] = reached{"requested", ""}
		order = append(order, id)
	}
	for i := 0; i < len(order); i++ {
		for _, e := range adj[order[i]] {
			if _, ok := seen[e.to]; !ok {
				seen[e.to] = reached{e.kind, order[i]}
				order = append(order, e.to)
			}
		}
	}
	all, err := loadMoveAccounts(ctx, tx, a, order)
	if err != nil {
		return nil, err
	}
	out := make([]*financev1.AccountMoveItem, 0, len(order))
	for _, id := range order {
		m, ok := all[id]
		if !ok {
			return nil, notFound("account")
		}
		out = append(out, &financev1.AccountMoveItem{AccountId: id, Name: m.Name, Currency: m.Currency, Reason: seen[id].reason, ViaAccountId: seen[id].via})
	}
	return out, nil
}

// movedSets are the ids of the rows that move with the accounts.
type movedSets struct{ tx, debts, payments []string }

func loadMovedSets(ctx context.Context, tx pgx.Tx, workspaceID string, ids []string) (movedSets, error) {
	var m movedSets
	for _, q := range []struct {
		dst *[]string
		sql string
	}{
		{&m.tx, `SELECT id::text FROM finance_transactions WHERE workspace_id = $1 AND (account_id = ANY($2::uuid[]) OR from_account_id = ANY($2::uuid[])
			OR to_account_id = ANY($2::uuid[]) OR fee_account_id = ANY($2::uuid[]))`},
		{&m.debts, `SELECT id::text FROM finance_debts WHERE workspace_id = $1 AND account_id = ANY($2::uuid[])`},
		{&m.payments, `SELECT id::text FROM finance_debt_payments WHERE workspace_id = $1
			AND (account_id = ANY($2::uuid[]) OR debt_id IN (SELECT id FROM finance_debts WHERE workspace_id = $1 AND account_id = ANY($2::uuid[])))`},
	} {
		rows, err := tx.Query(ctx, q.sql, workspaceID, ids)
		if err != nil {
			return m, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return m, err
			}
			*q.dst = append(*q.dst, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return m, err
		}
	}
	return m, nil
}

// planCategories finds, for every category the moved splits and payments use, the category of the target that takes
// its place: by system key, else by kind and name (archived ones included), else a new one. With create the new ones
// are inserted (with their icon, colour and names) and TargetID is set for all.
func planCategories(ctx context.Context, tx pgx.Tx, srcWS, tgtWS string, sets movedSets, create bool) ([]*moveCategory, error) {
	rows, err := tx.Query(ctx, `SELECT c.id::text, c.kind, c.name, c.icon, c.colour, COALESCE(c.system_key, ''), c.archived_at IS NOT NULL
		FROM finance_categories c WHERE c.workspace_id = $1 AND c.id IN (
			SELECT category_id FROM finance_transaction_splits WHERE transaction_id = ANY($2::uuid[])
			UNION SELECT interest_category_id FROM finance_debt_payments WHERE id = ANY($3::uuid[]) AND interest_category_id IS NOT NULL
			UNION SELECT fee_category_id FROM finance_debt_payments WHERE id = ANY($3::uuid[]) AND fee_category_id IS NOT NULL)
		ORDER BY c.kind, lower(c.name), c.id`, srcWS, sets.tx, sets.payments)
	if err != nil {
		return nil, err
	}
	var cats []*moveCategory
	for rows.Next() {
		c := &moveCategory{}
		if err := rows.Scan(&c.ID, &c.Kind, &c.Name, &c.Icon, &c.Colour, &c.Key, &c.Archived); err != nil {
			rows.Close()
			return nil, err
		}
		cats = append(cats, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	taken := map[string]bool{} // target categories already chosen: two source categories never share one
	// 1. system key
	for _, c := range cats {
		if c.Key == "" {
			continue
		}
		var id string
		err := tx.QueryRow(ctx, `SELECT id::text FROM finance_categories WHERE workspace_id = $1 AND kind = $2 AND system_key = $3`, tgtWS, c.Kind, c.Key).Scan(&id)
		if err == nil && !taken[id] {
			c.Action, c.TargetID, taken[id] = "key", id, true
		} else if err != nil && err != pgx.ErrNoRows {
			return nil, err
		}
	}
	// 2. name
	for _, c := range cats {
		if c.Action != "" {
			continue
		}
		var id string
		err := tx.QueryRow(ctx, `SELECT id::text FROM finance_categories WHERE workspace_id = $1 AND kind = $2 AND lower(name) = lower($3)`, tgtWS, c.Kind, c.Name).Scan(&id)
		if err == nil && !taken[id] {
			c.Action, c.TargetID, taken[id] = "name", id, true
		} else if err != nil && err != pgx.ErrNoRows {
			return nil, err
		}
	}
	// 3. create
	for _, c := range cats {
		if c.Action != "" {
			continue
		}
		c.Action = "create"
		if !create {
			continue
		}
		name := c.Name
		for n := 2; ; n++ {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM finance_categories WHERE workspace_id = $1 AND kind = $2 AND lower(name) = lower($3))`, tgtWS, c.Kind, name).Scan(&exists); err != nil {
				return nil, err
			}
			if !exists {
				break
			}
			name = fmt.Sprintf("%s (%d)", c.Name, n)
		}
		var key any
		if c.Key != "" {
			var has bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM finance_categories WHERE workspace_id = $1 AND system_key = $2)`, tgtWS, c.Key).Scan(&has); err != nil {
				return nil, err
			}
			if !has {
				key = c.Key
			}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO finance_categories (workspace_id, kind, name, icon, colour, system_key, archived_at)
			SELECT $1, kind, $3, icon, colour, $4, archived_at FROM finance_categories WHERE id = $2::uuid RETURNING id::text`,
			tgtWS, c.ID, name, key).Scan(&c.TargetID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO finance_category_names (category_id, locale, name)
			SELECT $1::uuid, locale, name FROM finance_category_names WHERE category_id = $2::uuid`, c.TargetID, c.ID); err != nil {
			return nil, err
		}
	}
	return cats, nil
}

// planMove is what the preview and the move share: the group, the checks of the source side, the counts, the category plan
// (create = false: nothing is written) and the grants that do not survive the move. The caller holds the source actor
// `a` and the target actor `t`.
func planMove(ctx context.Context, tx pgx.Tx, a, t Actor, requested []string) (*movePlan, error) {
	if a.WorkspaceID == t.WorkspaceID {
		return nil, invalid("choose another workspace")
	}
	group, err := groupOf(ctx, tx, a, requested)
	if err != nil {
		return nil, err
	}
	p := &movePlan{group: group}
	for _, g := range group {
		p.ids = append(p.ids, g.AccountId)
	}
	sort.Strings(p.ids)
	if p.accounts, err = loadMoveAccounts(ctx, tx, a, p.ids); err != nil {
		return nil, err
	}
	curs := map[string]bool{}
	for _, id := range p.ids {
		m := p.accounts[id]
		curs[m.Currency] = true
		if m.Owner != a.UserID {
			b := &financev1.AccountMoveBlocker{Code: ReasonNotOwner, Message: "only the owner of an account can move it"}
			if m.Viewable {
				b.AccountId = id
				b.Message = "only the owner of the account " + m.Name + " can move it"
			}
			p.blockers = append(p.blockers, b)
		}
	}
	// A savings goal claims money on the account: the goals stay in this workspace, so the account cannot leave it
	// until every allocation is withdrawn (and its history, which the goals keep, is not a reason to move it away).
	brows, err := tx.Query(ctx, `SELECT x.account_id::text, COALESCE(sum(CASE WHEN x.kind = 'contribution' THEN x.amount_minor ELSE -x.amount_minor END), 0)::bigint
		FROM finance_savings_entries x WHERE x.account_id = ANY($1::uuid[]) GROUP BY x.account_id ORDER BY 1`, p.ids)
	if err != nil {
		return nil, err
	}
	for brows.Next() {
		var id string
		var held int64
		if err := brows.Scan(&id, &held); err != nil {
			brows.Close()
			return nil, err
		}
		m := p.accounts[id]
		b := &financev1.AccountMoveBlocker{Code: ReasonHasAllocation, Message: "savings goals use an account of the group: it stays in this workspace"}
		if m.Viewable {
			b.AccountId = id
			b.Message = "savings goals use the account " + m.Name + ": its savings history keeps it in this workspace"
			if held > 0 {
				b.Message = "savings goals hold money on the account " + m.Name + ": withdraw the savings first"
			}
		}
		p.blockers = append(p.blockers, b)
	}
	brows.Close()
	if err := brows.Err(); err != nil {
		return nil, err
	}
	// An installment plan stands on its card, the account its merchant charges and the transfers and expenses it links: they
	// stay in this workspace.
	irows, err := tx.Query(ctx, `SELECT DISTINCT acc::text FROM (
			SELECT account_id acc FROM finance_installment_plans WHERE workspace_id = $1
			UNION ALL SELECT charge_account_id FROM finance_installment_plans WHERE workspace_id = $1
			UNION ALL SELECT x.acc FROM finance_transactions t CROSS JOIN LATERAL (VALUES (t.account_id), (t.from_account_id), (t.to_account_id)) AS x (acc)
				WHERE t.workspace_id = $1 AND t.id IN (
					SELECT transaction_id FROM finance_installment_payments WHERE workspace_id = $1
					UNION SELECT transfer_transaction_id FROM finance_installment_settlements WHERE workspace_id = $1
					UNION SELECT interest_expense_tx_id FROM finance_installment_settlements WHERE workspace_id = $1
					UNION SELECT fee_expense_tx_id FROM finance_installment_settlements WHERE workspace_id = $1
					UNION SELECT charge_transaction_id FROM finance_installment_periods WHERE workspace_id = $1
					UNION SELECT accrual_transaction_id FROM finance_installment_periods WHERE workspace_id = $1
					UNION SELECT original_transaction_id FROM finance_installment_plans WHERE workspace_id = $1
					UNION SELECT fee_transaction_id FROM finance_installment_plans WHERE workspace_id = $1)
		) u WHERE acc = ANY($2::uuid[]) ORDER BY 1`, a.WorkspaceID, p.ids)
	if err != nil {
		return nil, err
	}
	for irows.Next() {
		var id string
		if err := irows.Scan(&id); err != nil {
			irows.Close()
			return nil, err
		}
		m := p.accounts[id]
		b := &financev1.AccountMoveBlocker{Code: ReasonHasInstallment, Message: "installment plans use an account of the group: it stays in this workspace"}
		if m.Viewable {
			b.AccountId = id
			b.Message = "installment plans use the account " + m.Name + ": it stays in this workspace"
		}
		p.blockers = append(p.blockers, b)
	}
	irows.Close()
	if err := irows.Err(); err != nil {
		return nil, err
	}
	for c := range curs {
		p.currencies = append(p.currencies, c)
	}
	sort.Strings(p.currencies)
	sets, err := loadMovedSets(ctx, tx, a.WorkspaceID, p.ids)
	if err != nil {
		return nil, err
	}
	p.counts = &financev1.AccountMoveCounts{Transactions: int32(len(sets.tx)), Debts: int32(len(sets.debts)), Payments: int32(len(sets.payments))}
	var entries int32
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM finance_ledger_entries WHERE workspace_id = $1 AND account_id = ANY($2::uuid[])`, a.WorkspaceID, p.ids).Scan(&entries); err != nil {
		return nil, err
	}
	p.counts.LedgerEntries = entries
	if p.categories, err = planCategories(ctx, tx, a.WorkspaceID, t.WorkspaceID, sets, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT g.account_id::text, g.user_id::text FROM finance_account_access g
		WHERE g.account_id = ANY($1::uuid[]) AND ($2::bool OR NOT EXISTS (SELECT 1 FROM workspace_members m WHERE m.workspace_id = $3 AND m.user_id = g.user_id))
		ORDER BY 1, 2`, p.ids, !t.Family(), t.WorkspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		d := &financev1.DroppedGrant{}
		if err := rows.Scan(&d.AccountId, &d.UserId); err != nil {
			return nil, err
		}
		p.dropped = append(p.dropped, d)
	}
	return p, rows.Err()
}

// PreviewAccountMove tells what MoveAccounts would do. It writes nothing.
func (s *Store) PreviewAccountMove(ctx context.Context, a, t Actor, req *financev1.PreviewAccountMoveRequest) (*financev1.PreviewAccountMoveResponse, error) {
	ids, err := cleanMoveIDs(req.GetAccountIds())
	if err != nil {
		return nil, err
	}
	var out *financev1.PreviewAccountMoveResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		p, err := planMove(ctx, tx, a, t, ids)
		if err != nil {
			return err
		}
		out = &financev1.PreviewAccountMoveResponse{Group: p.group, Blockers: p.blockers, Counts: p.counts, DroppedGrants: p.dropped,
			Currencies: p.currencies, TargetFamily: t.Family(), TargetManager: t.Manager()}
		for _, c := range p.categories {
			out.Categories = append(out.Categories, &financev1.AccountMoveCategory{CategoryId: c.ID, Name: c.Name, Kind: kindEnum(c.Kind),
				Action: c.Action, TargetCategoryId: c.TargetID})
		}
		return nil
	})
	return out, err
}

// MoveAccounts moves the group of the requested accounts to the target workspace. account_ids must be exactly the group.
// Idempotent by key (recorded in the source workspace, where the caller sent the request).
func (s *Store) MoveAccounts(ctx context.Context, a, t Actor, req *financev1.MoveAccountsRequest) (*financev1.MoveAccountsResponse, error) {
	ids, err := cleanMoveIDs(req.GetAccountIds())
	if err != nil {
		return nil, err
	}
	if a.UserID != t.UserID {
		return nil, apperrorDenied("not the same user")
	}
	vis := visibilityName(req.GetVisibility())
	if !t.Family() || vis == "" {
		vis = "private"
	}
	if vis == "shared" && !t.Manager() {
		return nil, apperrorDenied("only an owner or an admin shares an account with everybody")
	}
	hash := hashReq(req, func(r *financev1.MoveAccountsRequest) {
		r.IdempotencyKey = ""
		r.AccountIds = append([]string(nil), ids...)
		sort.Strings(r.AccountIds)
	})
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "MoveAccounts", hash, func(tx pgx.Tx) (Result, error) {
		if err := lockAccounts(ctx, tx, a.WorkspaceID, ids); err != nil {
			return nil, err
		}
		p, err := planMove(ctx, tx, a, t, ids)
		if err != nil {
			return nil, err
		}
		if err := lockAccounts(ctx, tx, a.WorkspaceID, p.ids); err != nil {
			return nil, err
		}
		have := map[string]bool{}
		for _, id := range ids {
			have[id] = true
		}
		var missing []string
		for _, id := range p.ids {
			if !have[id] {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			return nil, precondition(ReasonGroupIncomplete, "the accounts linked to the chosen ones must move with them").
				WithReason(ReasonGroupIncomplete, "missing_ids", strings.Join(missing, ","))
		}
		if len(p.blockers) > 0 {
			msgs := make([]string, len(p.blockers))
			for i, b := range p.blockers {
				msgs[i] = b.Message
			}
			reason := ReasonNotOwner
			if p.blockers[0].Code == ReasonHasAllocation || p.blockers[0].Code == ReasonHasInstallment {
				reason = p.blockers[0].Code
			}
			return nil, apperrorDenied(strings.Join(msgs, "; ")).WithReason(reason)
		}
		sets, err := loadMovedSets(ctx, tx, a.WorkspaceID, p.ids)
		if err != nil {
			return nil, err
		}
		// The two relaxations of V59, local to this transaction.
		if _, err := tx.Exec(ctx, `SELECT set_config('finance.account_move', 'on', true)`); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
			return nil, err
		}
		cats, err := planCategories(ctx, tx, a.WorkspaceID, t.WorkspaceID, sets, true)
		if err != nil {
			return nil, err
		}
		olds := make([]string, len(cats))
		news := make([]string, len(cats))
		for i, c := range cats {
			olds[i], news[i] = c.ID, c.TargetID
		}
		include := req.GetIncludeInOverview() && vis != "shared"
		steps := []struct {
			sql  string
			args []any
		}{
			{`UPDATE finance_accounts SET workspace_id = $1, visibility = $2, include_in_overview = $3, version = version + 1 WHERE id = ANY($4::uuid[])`,
				[]any{t.WorkspaceID, vis, include, p.ids}},
			{`DELETE FROM finance_account_access WHERE account_id = ANY($1::uuid[]) AND ($2::bool OR NOT EXISTS
				(SELECT 1 FROM workspace_members m WHERE m.workspace_id = $3 AND m.user_id = finance_account_access.user_id))`,
				[]any{p.ids, !t.Family() || vis == "shared", t.WorkspaceID}},
			{`UPDATE finance_transactions SET workspace_id = $1 WHERE id = ANY($2::uuid[])`, []any{t.WorkspaceID, sets.tx}},
			{`UPDATE finance_transaction_splits s SET workspace_id = $1, category_id = m.new_id
				FROM unnest($3::uuid[], $4::uuid[]) AS m (old_id, new_id)
				WHERE s.transaction_id = ANY($2::uuid[]) AND s.category_id = m.old_id`, []any{t.WorkspaceID, sets.tx, olds, news}},
			{`UPDATE finance_ledger_entries SET workspace_id = $1 WHERE workspace_id = $3 AND account_id = ANY($2::uuid[])`, []any{t.WorkspaceID, p.ids, a.WorkspaceID}},
			{`UPDATE finance_debts SET workspace_id = $1 WHERE id = ANY($2::uuid[])`, []any{t.WorkspaceID, sets.debts}},
			{`UPDATE finance_debt_payments p SET workspace_id = $1,
				interest_category_id = COALESCE((SELECT m.new_id FROM unnest($3::uuid[], $4::uuid[]) AS m (old_id, new_id) WHERE m.old_id = p.interest_category_id), p.interest_category_id),
				fee_category_id = COALESCE((SELECT m.new_id FROM unnest($3::uuid[], $4::uuid[]) AS m (old_id, new_id) WHERE m.old_id = p.fee_category_id), p.fee_category_id)
				WHERE p.id = ANY($2::uuid[])`, []any{t.WorkspaceID, sets.payments, olds, news}},
			{`UPDATE finance_debt_adjustments SET workspace_id = $1 WHERE debt_id = ANY($2::uuid[])`, []any{t.WorkspaceID, sets.debts}},
			{`DELETE FROM finance_user_usage WHERE workspace_id = $1 AND kind = 'account' AND subject_id = ANY($2::uuid[])`, []any{a.WorkspaceID, p.ids}},
		}
		for _, st := range steps {
			if _, err := tx.Exec(ctx, st.sql, st.args...); err != nil {
				return nil, err
			}
		}
		return Result{"accounts": strings.Join(p.ids, ","), "transactions": strconv.Itoa(len(sets.tx)), "ledger_entries": strconv.Itoa(int(p.counts.LedgerEntries)),
			"debts": strconv.Itoa(len(sets.debts)), "payments": strconv.Itoa(len(sets.payments))}, nil
	})
	if err != nil {
		return nil, err
	}
	out := &financev1.MoveAccountsResponse{Replayed: replayed, Counts: &financev1.AccountMoveCounts{
		Transactions: atoi32(res["transactions"]), LedgerEntries: atoi32(res["ledger_entries"]), Debts: atoi32(res["debts"]), Payments: atoi32(res["payments"])}}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		for _, id := range strings.Split(res["accounts"], ",") {
			r, err := loadAccount(ctx, tx, t, id, false)
			if err != nil {
				if replayed {
					continue // moved on since the first answer
				}
				return err
			}
			out.Accounts = append(out.Accounts, r.proto())
		}
		return nil
	})
	return out, err
}

func atoi32(v string) int32 {
	n, _ := strconv.Atoi(v)
	return int32(n)
}
