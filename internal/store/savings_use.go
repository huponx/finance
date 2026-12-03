package store

import (
	"context"
	"fmt"
	"github.com/huponx/gocommon/pagination"
	"time"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// Using the money of a goal. A goal only sets money aside on an account; when an expense, a transfer or a debt payment
// takes that money out of the account, the goal is told with a `use` entry linked to it (and the ledger stays the only
// place where money moves: nothing is posted here). A voided expense, transfer or payment gives the money back to the
// goal with an `unuse` entry. The goal becomes used only when the person confirms it (markUsedTx).

// useSource is what used the money: the column of finance_savings_entries that names it, and its id.
type useSource struct {
	Column string // transaction_id (an expense or a transfer) or debt_payment_id
	ID     string
}

func txSource(id string) useSource      { return useSource{"transaction_id", id} }
func paymentSource(id string) useSource { return useSource{"debt_payment_id", id} }

// usedSQL is the part of a goal given to a source: uses - unuses.
const usedSQL = `CASE WHEN x.kind = 'use' THEN x.amount_minor ELSE -x.amount_minor END`

// useInfo is what a use needs to know of its source.
type useInfo struct {
	AccountID string
	Total     int64
	Date      time.Time
}

// useInfoOf reads a source that is in the ledger, as the caller (who must be able to write its account) and checks that
// money can be given to it: an expense, a transfer (from its source account) or a payment of a debt I owe, posted, not
// voided, in the currency of the goal.
func useInfoOf(ctx context.Context, tx pgx.Tx, a Actor, g goalRow, src useSource) (useInfo, error) {
	var in useInfo
	var voided *time.Time
	var typ, status, currency string
	var linked bool
	if src.Column == "transaction_id" {
		var account, from string
		err := tx.QueryRow(ctx, `SELECT t.type, t.status, t.currency, t.amount_minor, t.occurred_on, t.voided_at, COALESCE(t.account_id::text, ''), COALESCE(t.from_account_id::text, ''),
			t.debt_payment_id IS NOT NULL FROM finance_transactions t WHERE t.workspace_id = $1 AND t.id::text = $2`, a.WorkspaceID, src.ID).
			Scan(&typ, &status, &currency, &in.Total, &in.Date, &voided, &account, &from, &linked)
		if err != nil {
			return in, notFoundOr(err, "transaction")
		}
		switch typ {
		case "expense":
			in.AccountID = account
		case "transfer":
			in.AccountID = from
		default:
			return in, invalid("only an expense, a transfer or a debt payment uses the money of a goal")
		}
		if linked {
			return in, invalid("the interest and the fee of a debt payment are part of the payment: link the payment")
		}
		if status != statusPosted {
			return in, precondition("not_posted", "a planned transaction moves no money yet: link it once it is completed")
		}
	} else {
		var kind string
		var principal, interest, fee int64
		err := tx.QueryRow(ctx, `SELECT p.account_id::text, p.paid_on, p.voided_at, d.currency, d.kind, p.principal_minor, p.interest_minor, p.fee_minor
			FROM finance_debt_payments p JOIN finance_debts d ON d.id = p.debt_id AND d.workspace_id = p.workspace_id
			WHERE p.workspace_id = $1 AND p.id::text = $2`, a.WorkspaceID, src.ID).Scan(&in.AccountID, &in.Date, &voided, &currency, &kind, &principal, &interest, &fee)
		if err != nil {
			return in, notFoundOr(err, "payment")
		}
		if kind != "borrow" {
			return in, invalid("the money of a goal pays a debt I owe, not one I am owed")
		}
		in.Total = principal + interest + fee
	}
	if voided != nil {
		return in, precondition("voided", "it is voided")
	}
	if currency != g.Currency {
		return in, precondition(ReasonCurrencyMismatch, "it is in "+currency+" and the goal in "+g.Currency)
	}
	if in.AccountID == "" {
		return in, invalid("it has no account to take the money from")
	}
	if _, err := lockWritable(ctx, tx, a, in.AccountID); err != nil {
		return in, err
	}
	return in, nil
}

// applyUseTx gives `amount` of the goal to a source. The goal row is locked by the caller (before any account, like every
// savings write). It checks what the goal holds on the account the money left and what the source cost.
func (s *Store) applyUseTx(ctx context.Context, tx pgx.Tx, a Actor, g goalRow, src useSource, amount int64) (string, error) {
	if !g.CanWrite {
		return "", apperrorDenied("you cannot change the savings of this goal")
	}
	if g.Archived {
		return "", precondition(ReasonArchived, "the goal is archived")
	}
	if g.UsedAt != nil {
		return "", precondition(ReasonUsed, "the goal is used: reopen it first")
	}
	if amount <= 0 {
		return "", invalid("the amount must be above zero")
	}
	in, err := useInfoOf(ctx, tx, a, g, src)
	if err != nil {
		return "", err
	}
	var given int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(`+usedSQL+`), 0)::bigint FROM finance_savings_entries x WHERE x.`+src.Column+` = $1::uuid`, src.ID).Scan(&given); err != nil {
		return "", err
	}
	if amount > in.Total-given {
		return "", precondition(ReasonOverAllocation, fmt.Sprintf("only %d of it is left to cover from goals", in.Total-given)).
			WithReason(ReasonOverAllocation, "left_minor", fmt.Sprint(in.Total-given))
	}
	var held int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(`+allocSQL+`), 0)::bigint FROM finance_savings_entries x WHERE x.goal_id = $1::uuid AND x.account_id::text = $2`,
		g.ID, in.AccountID).Scan(&held); err != nil {
		return "", err
	}
	if amount > held {
		return "", precondition(ReasonOverAllocation, fmt.Sprintf("the goal holds only %d on this account", held)).
			WithReason(ReasonOverAllocation, "held_minor", fmt.Sprint(held))
	}
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO finance_savings_entries (workspace_id, goal_id, account_id, kind, amount_minor, currency, occurred_on, note, created_by, `+src.Column+`)
		VALUES ($1, $2::uuid, $3::uuid, 'use', $4, $5, $6, '', $7::uuid, $8::uuid) RETURNING id::text`,
		a.WorkspaceID, g.ID, in.AccountID, amount, g.Currency, in.Date, a.UserID, src.ID).Scan(&id); err != nil {
		return "", err
	}
	return id, syncCompletion(ctx, tx, g.ID, g.Target)
}

// markUsedTx confirms that the goal did its job. With release, what it still holds goes back to its accounts (a closing
// withdrawal per account); without, the goal keeps it. Idempotent: a used goal stays as it is.
func (s *Store) markUsedTx(ctx context.Context, tx pgx.Tx, a Actor, g goalRow, release bool) (bool, error) {
	if !g.CanWrite {
		return false, apperrorDenied("you cannot change the savings of this goal")
	}
	if g.Archived {
		return false, precondition(ReasonArchived, "the goal is archived")
	}
	if g.UsedAt != nil {
		return false, nil
	}
	if release {
		today, err := s.workspaceToday(ctx, tx, a.WorkspaceID)
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO finance_savings_entries (workspace_id, goal_id, account_id, kind, amount_minor, currency, occurred_on, note, created_by, closing)
			SELECT $1, x.goal_id, x.account_id, 'withdrawal', sum(`+allocSQL+`), $3, $4, '', $5::uuid, true FROM finance_savings_entries x
			WHERE x.goal_id = $2::uuid GROUP BY x.goal_id, x.account_id HAVING sum(`+allocSQL+`) > 0`, a.WorkspaceID, g.ID, g.Currency, today, a.UserID); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE finance_savings_goals SET used_at = now(), version = version + 1, updated_at = now() WHERE id = $1::uuid`, g.ID); err != nil {
		return false, err
	}
	return true, syncCompletion(ctx, tx, g.ID, g.Target)
}

// applyUseInput is what a create call does for its optional savings_use: lock the goal first (see lockGoalFor), then the
// caller creates the source, then this gives the money and, when asked, marks the goal as used.
func (s *Store) lockGoalFor(ctx context.Context, tx pgx.Tx, a Actor, in *financev1.SavingsUseInput) (goalRow, error) {
	if in.GetGoalId() == "" {
		return goalRow{}, invalid("choose the goal")
	}
	return loadGoal(ctx, tx, a, in.GetGoalId(), true)
}

func (s *Store) applyUseInput(ctx context.Context, tx pgx.Tx, a Actor, g goalRow, in *financev1.SavingsUseInput, src useSource) error {
	if _, err := s.applyUseTx(ctx, tx, a, g, src, in.GetAmountMinor()); err != nil {
		return err
	}
	if in.GetMarkUsed() {
		fresh, err := loadGoal(ctx, tx, a, g.ID, false)
		if err != nil {
			return err
		}
		_, err = s.markUsedTx(ctx, tx, a, fresh, in.GetReleaseUnused())
		return err
	}
	return nil
}

// releaseUsesTx gives back to the goals what a source that is voided had used (an `unuse` entry per goal and account)
// and takes the goals back from used: what it paid for is not done any more. The goals are locked in id order.
func (s *Store) releaseUsesTx(ctx context.Context, tx pgx.Tx, a Actor, src useSource) error {
	rows, err := tx.Query(ctx, `SELECT x.goal_id::text, x.account_id::text, sum(`+usedSQL+`)::bigint FROM finance_savings_entries x
		WHERE x.`+src.Column+` = $1::uuid GROUP BY x.goal_id, x.account_id HAVING sum(`+usedSQL+`) > 0 ORDER BY 1, 2`, src.ID)
	if err != nil {
		return err
	}
	type back struct {
		goal, account string
		amount        int64
	}
	var list []back
	for rows.Next() {
		var b back
		if err := rows.Scan(&b.goal, &b.account, &b.amount); err != nil {
			rows.Close()
			return err
		}
		list = append(list, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}
	today, err := s.workspaceToday(ctx, tx, a.WorkspaceID)
	if err != nil {
		return err
	}
	done := map[string]bool{}
	for _, b := range list {
		if !done[b.goal] {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM finance_savings_goals WHERE id = $1::uuid FOR UPDATE`, b.goal); err != nil {
				return err
			}
			done[b.goal] = true
		}
		var currency string
		if err := tx.QueryRow(ctx, `SELECT currency FROM finance_savings_goals WHERE id = $1::uuid`, b.goal).Scan(&currency); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO finance_savings_entries (workspace_id, goal_id, account_id, kind, amount_minor, currency, occurred_on, note, created_by, `+src.Column+`)
			VALUES ($1, $2::uuid, $3::uuid, 'unuse', $4, $5, $6, '', $7::uuid, $8::uuid)`, a.WorkspaceID, b.goal, b.account, b.amount, currency, today, a.UserID, src.ID); err != nil {
			return err
		}
	}
	for goal := range done {
		var target int64
		if err := tx.QueryRow(ctx, `UPDATE finance_savings_goals SET used_at = NULL, version = CASE WHEN used_at IS NULL THEN version ELSE version + 1 END, updated_at = now()
			WHERE id = $1::uuid RETURNING target_minor`, goal).Scan(&target); err != nil {
			return err
		}
		if err := syncCompletion(ctx, tx, goal, target); err != nil {
			return err
		}
	}
	return nil
}

// guardUsesTx refuses a change of the amount or the account of a source a goal gave money to: void it, or take the goal off it first.
func guardUsesTx(ctx context.Context, tx pgx.Tx, src useSource) error {
	var net int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(`+usedSQL+`), 0)::bigint FROM finance_savings_entries x WHERE x.`+src.Column+` = $1::uuid`, src.ID).Scan(&net); err != nil {
		return err
	}
	if net > 0 {
		return precondition(ReasonHasSavingsUse, "a savings goal gave money to this: void it instead of changing its amount or account")
	}
	return nil
}

// usesOf reads the goals that gave money to each of the sources (an expense or a transfer, or a payment), as the caller:
// a goal the caller cannot see is counted with no name.
func (s *Store) usesOf(ctx context.Context, q querier, a Actor, col string, ids []string) (map[string][]*financev1.SavingsUse, error) {
	out := map[string][]*financev1.SavingsUse{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT s.src, CASE WHEN v.can THEN s.goal_id ELSE '' END, CASE WHEN v.can THEN v.name ELSE '' END, s.amount
		FROM (SELECT x.`+col+`::text AS src, x.goal_id::text AS goal_id, sum(`+usedSQL+`)::bigint AS amount FROM finance_savings_entries x
			WHERE x.workspace_id = $1 AND x.`+col+` = ANY($4::uuid[]) GROUP BY 1, 2 HAVING sum(`+usedSQL+`) > 0) s
		JOIN LATERAL (SELECT g.name, `+goalCanViewSQL("g")+` AS can FROM finance_savings_goals g WHERE g.id::text = s.goal_id) v ON true ORDER BY 1, 3`,
		a.WorkspaceID, a.UserID, a.Manager(), ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var src string
		u := &financev1.SavingsUse{}
		if err := rows.Scan(&src, &u.GoalId, &u.GoalName, &u.AmountMinor); err != nil {
			return nil, err
		}
		out[src] = append(out[src], u)
	}
	return out, rows.Err()
}

// attachTxUses fills the savings uses of a list of transactions.
func (s *Store) attachTxUses(ctx context.Context, q querier, a Actor, list []*financev1.Transaction) error {
	ids := make([]string, 0, len(list))
	for _, t := range list {
		if t.GetType() == financev1.TransactionType_TRANSACTION_TYPE_EXPENSE || t.GetType() == financev1.TransactionType_TRANSACTION_TYPE_TRANSFER {
			ids = append(ids, t.GetId())
		}
	}
	uses, err := s.usesOf(ctx, q, a, "transaction_id", ids)
	if err != nil {
		return err
	}
	for _, t := range list {
		t.SavingsUses = uses[t.GetId()]
	}
	return nil
}

// attachPaymentUses fills the savings uses of a list of debt payments.
func (s *Store) attachPaymentUses(ctx context.Context, q querier, a Actor, list []*financev1.DebtPayment) error {
	ids := make([]string, len(list))
	for i, p := range list {
		ids[i] = p.GetId()
	}
	uses, err := s.usesOf(ctx, q, a, "debt_payment_id", ids)
	if err != nil {
		return err
	}
	for _, p := range list {
		p.SavingsUses = uses[p.GetId()]
	}
	return nil
}

// UseSavings links an expense, a transfer or a debt payment of the ledger to a goal: the goal gives that much of its
// money to it. It moves no money and posts nothing.
func (s *Store) UseSavings(ctx context.Context, a Actor, req *financev1.UseSavingsRequest) (*financev1.UseSavingsResponse, error) {
	if (req.GetTransactionId() == "") == (req.GetDebtPaymentId() == "") {
		return nil, invalid("name the expense or transfer, or the debt payment, but not both")
	}
	src := txSource(req.GetTransactionId())
	if req.GetTransactionId() == "" {
		src = paymentSource(req.GetDebtPaymentId())
	}
	hash := hashReq(req, func(r *financev1.UseSavingsRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "UseSavings", hash, func(tx pgx.Tx) (Result, error) {
		g, err := loadGoal(ctx, tx, a, req.GetGoalId(), true)
		if err != nil {
			return nil, err
		}
		entry, err := s.applyUseTx(ctx, tx, a, g, src, req.GetAmountMinor())
		if err != nil {
			return nil, err
		}
		if req.GetMarkUsed() {
			fresh, err := loadGoal(ctx, tx, a, g.ID, false)
			if err != nil {
				return nil, err
			}
			if _, err := s.markUsedTx(ctx, tx, a, fresh, req.GetReleaseUnused()); err != nil {
				return nil, err
			}
		}
		return Result{"goal": g.ID, "entry": entry}, nil
	})
	if err != nil {
		return nil, err
	}
	goal, err := s.goalResponse(ctx, a, res["goal"])
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, entrySQL()+` AND x.id::text = $4`, a.WorkspaceID, a.UserID, a.Manager(), res["entry"])
	if err != nil {
		return nil, wrapDB(err)
	}
	list, err := scanSavingsEntries(rows)
	rows.Close()
	if err != nil || len(list) == 0 {
		return nil, wrapDB(err)
	}
	return &financev1.UseSavingsResponse{Goal: goal, Entry: list[0], Replayed: replayed}, nil
}

// MarkSavingsGoalUsed confirms that the goal did its job. Needs idempotency_key; a goal already used stays as it is.
func (s *Store) MarkSavingsGoalUsed(ctx context.Context, a Actor, req *financev1.MarkSavingsGoalUsedRequest) (*financev1.MarkSavingsGoalUsedResponse, error) {
	hash := hashReq(req, func(r *financev1.MarkSavingsGoalUsedRequest) { r.IdempotencyKey = "" })
	_, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "MarkSavingsGoalUsed", hash, func(tx pgx.Tx) (Result, error) {
		g, err := loadGoal(ctx, tx, a, req.GetGoalId(), true)
		if err != nil {
			return nil, err
		}
		if _, err := s.markUsedTx(ctx, tx, a, g, req.GetReleaseUnused()); err != nil {
			return nil, err
		}
		return Result{"goal": g.ID}, nil
	})
	if err != nil {
		return nil, err
	}
	goal, err := s.goalResponse(ctx, a, req.GetGoalId())
	if err != nil {
		return nil, err
	}
	return &financev1.MarkSavingsGoalUsedResponse{Goal: goal, Replayed: replayed}, nil
}

// ReopenSavingsGoal takes a goal back from used; its history stays. Idempotent by state.
func (s *Store) ReopenSavingsGoal(ctx context.Context, a Actor, req *financev1.ReopenSavingsGoalRequest) (*financev1.ReopenSavingsGoalResponse, error) {
	applied := true
	err := s.tx(ctx, func(tx pgx.Tx) error {
		g, err := loadGoal(ctx, tx, a, req.GetGoalId(), true)
		if err != nil {
			return err
		}
		if !g.CanManage {
			return apperrorDenied("you cannot reopen this goal")
		}
		if g.UsedAt == nil {
			applied = false
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE finance_savings_goals SET used_at = NULL, version = version + 1, updated_at = now() WHERE id = $1::uuid`, g.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	goal, err := s.goalResponse(ctx, a, req.GetGoalId())
	if err != nil {
		return nil, err
	}
	return &financev1.ReopenSavingsGoalResponse{Goal: goal, AlreadyApplied: !applied}, nil
}

// listGoalsGroup lists one group of goals: the active ones (all of them), or the used or the archived ones a page at a
// time, the one used (archived) last first. It also says how many goals each group has and what the goals that are not
// archived hold, so a page can show the headers and the total without reading every goal.
func (s *Store) listGoalsGroup(ctx context.Context, a Actor, req *financev1.ListSavingsGoalsRequest) (*financev1.ListSavingsGoalsResponse, error) {
	group := req.GetGroup()
	paged := group != financev1.SavingsGroup_SAVINGS_GROUP_ACTIVE
	size := 0
	if paged {
		var err error
		if size, err = pagination.Size(req.GetPageSize()); err != nil {
			return nil, invalid(err.Error())
		}
	}
	args := []any{a.WorkspaceID, a.UserID, a.Manager()}
	where := ` WHERE g.workspace_id = $1 AND ` + goalCanViewSQL("g")
	held := `COALESCE((SELECT sum(` + allocSQL + `) FROM finance_savings_entries x WHERE x.goal_id = g.id), 0)`
	var order, key string
	switch group {
	case financev1.SavingsGroup_SAVINGS_GROUP_ACTIVE:
		where += ` AND g.archived_at IS NULL AND g.used_at IS NULL`
		order = ` ORDER BY g.completed_at IS NOT NULL, g.target_date NULLS LAST, g.created_at, g.id`
	case financev1.SavingsGroup_SAVINGS_GROUP_USED:
		where += ` AND g.archived_at IS NULL AND g.used_at IS NOT NULL`
		if req.GetHideEmpty() != 0 {
			where += ` AND ` + held + ` > 0`
		}
		order, key = ` ORDER BY g.used_at DESC, g.id DESC`, "g.used_at"
	case financev1.SavingsGroup_SAVINGS_GROUP_ARCHIVED:
		where += ` AND g.archived_at IS NOT NULL`
		order, key = ` ORDER BY g.archived_at DESC, g.id DESC`, "g.archived_at"
	default:
		return nil, invalid("unknown group")
	}
	if tok := req.GetPageToken(); tok != "" && paged {
		p, err := pagination.Decode(tok, 2)
		if err != nil {
			return nil, invalid("bad page token")
		}
		where += ` AND (` + key + `, g.id) < (` + microsToTime("$4") + `, $5::uuid)`
		args = append(args, p[0], p[1])
	}
	sql := `SELECT ` + goalCols + `, ` + goalAccessCols() + ` FROM finance_savings_goals g` + where + order
	if paged {
		sql += ` LIMIT ` + itoa(size+1)
	}
	var out *financev1.ListSavingsGoalsResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		var list []goalRow
		for rows.Next() {
			r, err := scanGoal(rows)
			if err != nil {
				rows.Close()
				return err
			}
			list = append(list, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		next := ""
		if paged && len(list) > size {
			list = list[:size]
			last := list[len(list)-1]
			stamp := last.UsedAt
			if group == financev1.SavingsGroup_SAVINGS_GROUP_ARCHIVED {
				stamp = last.ArchivedAt
			}
			next = pagination.Encode(micros(*stamp), last.ID)
		}
		goals, err := s.goalViews(ctx, tx, a, list, "")
		if err != nil {
			return err
		}
		today, err := s.workspaceToday(ctx, tx, a.WorkspaceID)
		if err != nil {
			return err
		}
		out = &financev1.ListSavingsGoalsResponse{Goals: goals, Today: formatDate(today), NextPageToken: next}
		var used, usedEmpty, archived int32
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE g.archived_at IS NULL AND g.used_at IS NOT NULL),
			count(*) FILTER (WHERE g.archived_at IS NULL AND g.used_at IS NOT NULL AND `+held+` <= 0), count(*) FILTER (WHERE g.archived_at IS NOT NULL)
			FROM finance_savings_goals g WHERE g.workspace_id = $1 AND `+goalCanViewSQL("g"), a.WorkspaceID, a.UserID, a.Manager()).Scan(&used, &usedEmpty, &archived); err != nil {
			return err
		}
		out.UsedCount, out.UsedEmptyCount, out.ArchivedCount = used, usedEmpty, archived
		totals, err := tx.Query(ctx, `SELECT g.currency, sum(`+allocSQL+`)::bigint FROM finance_savings_goals g JOIN finance_savings_entries x ON x.goal_id = g.id
			WHERE g.workspace_id = $1 AND `+goalCanViewSQL("g")+` AND g.archived_at IS NULL GROUP BY g.currency HAVING sum(`+allocSQL+`) <> 0 ORDER BY 1`, a.WorkspaceID, a.UserID, a.Manager())
		if err != nil {
			return err
		}
		defer totals.Close()
		for totals.Next() {
			var m financev1.Money
			if err := totals.Scan(&m.Currency, &m.AmountMinor); err != nil {
				return err
			}
			out.Allocated = append(out.Allocated, &m)
		}
		return totals.Err()
	})
	return out, err
}
