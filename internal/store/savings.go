package store

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/huponx/finance/internal/ledger"
	"github.com/huponx/gocommon/pagination"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Savings goals. A goal is a CLAIM on money that already sits in real asset accounts, not an account and not a
// transaction: the ledger stays the only source of balances, and nothing in this file writes finance_ledger_entries.
// The allocation of a goal on an account is sum(contribution) - sum(withdrawal) of finance_savings_entries; what is left
// of an account for a new allocation is its balance minus what ALL the goals hold on it (the "available" balance).
// Spending is never blocked: when the balance falls below the total allocated, the goals that hold money there are
// reported underfunded (with the shortfall) and their allocations are left as they are.

// Reasons a client may want to recognize.
const (
	ReasonOverAvailable  = "exceeds_available"
	ReasonOverAllocation = "exceeds_allocation"
	// ReasonUsed: the goal is used. ReasonHasSavingsUse: a goal gave money to the expense, transfer or payment, so its amount and its
	// account stay as they are.
	ReasonUsed          = "goal_used"
	ReasonHasSavingsUse = "has_savings_use"
)

// allocSQL is the signed amount of a savings entry: a contribution adds to the allocation, a withdrawal releases it; a
// use releases it too (an expense, a transfer or a debt payment took the money), an unuse gives it back (that was voided).
const allocSQL = `CASE WHEN x.kind IN ('contribution', 'unuse') THEN x.amount_minor ELSE -x.amount_minor END`

// ---- arithmetic (amounts are int64 minor units: a product of two of them can overflow an int64) ----

func mulDiv(a, b, c int64, ceil bool) int64 {
	if c <= 0 {
		return 0
	}
	n := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	q, r := new(big.Int).QuoRem(n, big.NewInt(c), new(big.Int))
	if ceil && r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 1<<63 - 1
	}
	return q.Int64()
}

// paceOf is the pace of a goal and what a linear plan from the start to the target date would hold today.
func paceOf(g goalRow, allocated int64, today time.Time) (financev1.SavingsPace, int64) {
	switch {
	case allocated >= g.Target:
		return financev1.SavingsPace_SAVINGS_PACE_COMPLETED, 0
	case g.TargetDate == nil:
		return financev1.SavingsPace_SAVINGS_PACE_NO_DEADLINE, 0
	case today.After(*g.TargetDate):
		return financev1.SavingsPace_SAVINGS_PACE_OVERDUE, g.Target
	}
	total := int64(g.TargetDate.Sub(g.Start).Hours() / 24)
	elapsed := int64(today.Sub(g.Start).Hours() / 24)
	if elapsed < 0 {
		elapsed = 0
	}
	expected := g.Target
	if total > 0 && elapsed < total {
		expected = mulDiv(g.Target, elapsed, total, false)
	}
	if allocated < expected {
		return financev1.SavingsPace_SAVINGS_PACE_BEHIND, expected
	}
	return financev1.SavingsPace_SAVINGS_PACE_ON_TRACK, expected
}

// ---- allocations and the state of the accounts they sit on ----

type allocation struct {
	GoalID, AccountID string
	Amount            int64
}

// goalAllocations returns what the goals of the workspace (or the one goal) hold per account, never zero.
func goalAllocations(ctx context.Context, q querier, workspaceID, goalID string) (map[string][]allocation, error) {
	rows, err := q.Query(ctx, `SELECT x.goal_id::text, x.account_id::text, sum(`+allocSQL+`)::bigint FROM finance_savings_entries x
		WHERE x.workspace_id = $1 AND ($2 = '' OR x.goal_id::text = $2) GROUP BY 1, 2 HAVING sum(`+allocSQL+`) <> 0 ORDER BY 1, 2`, workspaceID, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]allocation{}
	for rows.Next() {
		var al allocation
		if err := rows.Scan(&al.GoalID, &al.AccountID, &al.Amount); err != nil {
			return nil, err
		}
		out[al.GoalID] = append(out[al.GoalID], al)
	}
	return out, rows.Err()
}

// acctPosition is the balance of an account and what the goals hold on it; Visible says whether the caller sees the account.
type acctPosition struct {
	Balance, Allocated int64
	Visible            bool
}

// accountPositions reads the position of every asset account of the workspace a goal holds money on.
func accountPositions(ctx context.Context, q querier, a Actor) (map[string]acctPosition, error) {
	rows, err := q.Query(ctx, `SELECT a.id::text, `+netCreditSQL("a")+`, `+savingsAllocatedSQL("a")+`, `+canViewSQL("a")+`
		FROM finance_accounts a WHERE a.workspace_id = $1 AND a.class = 'asset'
		AND EXISTS (SELECT 1 FROM finance_savings_entries x WHERE x.account_id = a.id)`, a.WorkspaceID, a.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]acctPosition{}
	for rows.Next() {
		var id string
		var p acctPosition
		if err := rows.Scan(&id, &p.Balance, &p.Allocated, &p.Visible); err != nil {
			return nil, err
		}
		out[id] = p
	}
	return out, rows.Err()
}

// shortfall is what a goal misses on an account that holds less than the goals claim on it: its share of the missing
// money, in proportion to what it holds there (rounded up, never more than it holds).
func (p acctPosition) shortfall(amount int64) int64 {
	if p.Allocated <= p.Balance || p.Allocated <= 0 {
		return 0
	}
	s := mulDiv(amount, p.Allocated-p.Balance, p.Allocated, true)
	if s > amount {
		s = amount
	}
	return s
}

func grantsOf(ctx context.Context, q querier, workspaceID string, goalIDs []string) (map[string][]*financev1.AccessGrant, error) {
	out := map[string][]*financev1.AccessGrant{}
	if len(goalIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT ga.goal_id::text, ga.user_id::text, ga.level FROM finance_savings_goal_access ga
		WHERE ga.goal_id = ANY($2::uuid[]) AND ga.user_id = ANY(@members)
		AND EXISTS (SELECT 1 FROM finance_savings_goals g WHERE g.id = ga.goal_id AND g.workspace_id = $1) ORDER BY 1, 2`, workspaceID, goalIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var gid, uid, lvl string
		if err := rows.Scan(&gid, &uid, &lvl); err != nil {
			return nil, err
		}
		l := financev1.AccessLevel_ACCESS_LEVEL_VIEW
		if lvl == "write" {
			l = financev1.AccessLevel_ACCESS_LEVEL_WRITE
		}
		out[gid] = append(out[gid], &financev1.AccessGrant{UserId: uid, Level: l})
	}
	return out, rows.Err()
}

// goalViews is the ONE place the derived values of a goal are computed (allocated, percent, pace, underfunded), reused by
// the list, the detail, the dashboard, the report and the reminders. onlyID limits the allocations read to one goal.
func (s *Store) goalViews(ctx context.Context, q querier, a Actor, rows []goalRow, onlyID string) ([]*financev1.SavingsGoal, error) {
	today, err := s.workspaceToday(ctx, q, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	allocs, err := goalAllocations(ctx, q, a.WorkspaceID, onlyID)
	if err != nil {
		return nil, wrapDB(err)
	}
	pos, err := accountPositions(ctx, q, a)
	if err != nil {
		return nil, wrapDB(err)
	}
	var managed []string
	for _, r := range rows {
		if r.CanManage {
			managed = append(managed, r.ID)
		}
	}
	grants, err := grantsOf(ctx, q, a.WorkspaceID, managed)
	if err != nil {
		return nil, wrapDB(err)
	}
	out := make([]*financev1.SavingsGoal, 0, len(rows))
	for _, r := range rows {
		out = append(out, goalProto(r, allocs[r.ID], pos, grants[r.ID], today))
	}
	return out, nil
}

func goalProto(r goalRow, allocs []allocation, pos map[string]acctPosition, grants []*financev1.AccessGrant, today time.Time) *financev1.SavingsGoal {
	g := &financev1.SavingsGoal{
		Id: r.ID, Name: r.Name, Note: r.Note, Currency: r.Currency, TargetMinor: r.Target, StartDate: formatDate(r.Start),
		MonthlyMinor: r.Monthly, ReminderDay: int32(r.ReminderDay), Visibility: visibilityEnum(r.Visibility), OwnerUserId: r.OwnerID,
		CanWrite: r.CanWrite && !r.Archived, CanManage: r.CanManage, Archived: r.Archived, Version: r.Version, Grants: grants,
	}
	if r.TargetDate != nil {
		g.TargetDate = formatDate(*r.TargetDate)
	}
	if r.CompletedAt != nil {
		g.CompletedAt = timestamppb.New(*r.CompletedAt)
	}
	if r.UsedAt != nil {
		g.UsedAt = timestamppb.New(*r.UsedAt)
	}
	for _, al := range allocs {
		g.AllocatedMinor += al.Amount
		p := pos[al.AccountID]
		if sf := p.shortfall(al.Amount); sf > 0 {
			g.Underfunded = true
			g.ShortfallMinor += sf
		}
		g.Allocations = append(g.Allocations, &financev1.SavingsAllocation{AccountId: al.AccountID, Masked: !p.Visible, AmountMinor: al.Amount})
	}
	g.Percent = int32(mulDiv(g.AllocatedMinor, 100, r.Target, false))
	g.Pace, g.ExpectedMinor = paceOf(r, g.AllocatedMinor, today)
	switch {
	case r.Archived:
		g.Status = financev1.SavingsStatus_SAVINGS_STATUS_ARCHIVED
	case r.UsedAt != nil:
		g.Status = financev1.SavingsStatus_SAVINGS_STATUS_USED
	case r.CompletedAt != nil:
		g.Status = financev1.SavingsStatus_SAVINGS_STATUS_COMPLETED
	default:
		g.Status = financev1.SavingsStatus_SAVINGS_STATUS_ACTIVE
	}
	return g
}

// visibleGoals reads the goals the caller can see (all of them, or one).
func visibleGoals(ctx context.Context, q querier, a Actor, includeArchived bool, onlyID string) ([]goalRow, error) {
	sql := `SELECT ` + goalCols + `, ` + goalAccessCols() + ` FROM finance_savings_goals g WHERE g.workspace_id = $1 AND ` + goalCanViewSQL("g") +
		` AND ($4 = '' OR g.id::text = $4)`
	if !includeArchived {
		sql += ` AND g.archived_at IS NULL`
	}
	rows, err := q.Query(ctx, sql+` ORDER BY g.archived_at IS NOT NULL, g.used_at IS NOT NULL, g.completed_at IS NOT NULL, g.target_date NULLS LAST, g.created_at, g.id`,
		a.WorkspaceID, a.UserID, a.Manager(), onlyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []goalRow
	for rows.Next() {
		r, err := scanGoal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// goalsOf is visibleGoals and goalViews together: the goals the caller sees, with everything derived.
func (s *Store) goalsOf(ctx context.Context, q querier, a Actor, includeArchived bool) ([]*financev1.SavingsGoal, error) {
	rows, err := visibleGoals(ctx, q, a, includeArchived, "")
	if err != nil {
		return nil, wrapDB(err)
	}
	return s.goalViews(ctx, q, a, rows, "")
}

// ---- reading ----

// ListSavingsGoals lists the goals the caller can see.
func (s *Store) ListSavingsGoals(ctx context.Context, a Actor, req *financev1.ListSavingsGoalsRequest) (*financev1.ListSavingsGoalsResponse, error) {
	if req.GetGroup() != financev1.SavingsGroup_SAVINGS_GROUP_UNSPECIFIED {
		return s.listGoalsGroup(ctx, a, req)
	}
	goals, err := s.goalsOf(ctx, s.pool, a, req.GetIncludeArchived() != 0)
	if err != nil {
		return nil, err
	}
	today, err := s.workspaceToday(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	return &financev1.ListSavingsGoalsResponse{Goals: goals, Allocated: allocatedTotals(goals), Today: formatDate(today)}, nil
}

// allocatedTotals is what the active goals hold, per currency.
func allocatedTotals(goals []*financev1.SavingsGoal) []*financev1.Money {
	m := map[string]int64{}
	for _, g := range goals {
		if !g.GetArchived() {
			m[g.GetCurrency()] += g.GetAllocatedMinor()
		}
	}
	return moneyList(m)
}

func (s *Store) goalResponse(ctx context.Context, a Actor, id string) (*financev1.SavingsGoal, error) {
	var out *financev1.SavingsGoal
	err := s.tx(ctx, func(tx pgx.Tx) error {
		g, err := loadGoal(ctx, tx, a, id, false)
		if err != nil {
			return err
		}
		views, err := s.goalViews(ctx, tx, a, []goalRow{g}, g.ID)
		if err != nil {
			return err
		}
		out = views[0]
		return nil
	})
	return out, err
}

// GetSavingsGoal returns one goal.
func (s *Store) GetSavingsGoal(ctx context.Context, a Actor, req *financev1.GetSavingsGoalRequest) (*financev1.GetSavingsGoalResponse, error) {
	g, err := s.goalResponse(ctx, a, req.GetGoalId())
	if err != nil {
		return nil, err
	}
	return &financev1.GetSavingsGoalResponse{Goal: g}, nil
}

// ---- writing a goal ----

type goalFields struct {
	Name, Note      string
	Target, Monthly int64
	ReminderDay     int
	Start           time.Time
	TargetDate      *time.Time
}

// checkGoalFields validates what create and update share.
func checkGoalFields(name, note string, target, monthly int64, reminderDay int32) (goalFields, error) {
	f := goalFields{Name: strings.TrimSpace(name), Target: target, Monthly: monthly, ReminderDay: int(reminderDay)}
	if f.Name == "" || utf8.RuneCountInString(f.Name) > 100 {
		return f, invalid("the name must have 1 to 100 characters")
	}
	var err error
	if f.Note, err = cleanNote(note); err != nil {
		return f, err
	}
	if target <= 0 {
		return f, invalid("the target must be above zero")
	}
	if monthly < 0 {
		return f, invalid("the monthly amount cannot be negative")
	}
	if reminderDay < 0 || reminderDay > 28 {
		return f, invalid("the reminder day is 1 to 28")
	}
	return f, nil
}

func parseOptionalDate(v string) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(dateLayout, v)
	if err != nil {
		return nil, invalid("dates are YYYY-MM-DD")
	}
	return &t, nil
}

// checkGrants validates the grants of a goal: members of the workspace, never the owner.
func (s *Store) checkGrants(ctx context.Context, tx pgx.Tx, a Actor, ownerID string, grants []*financev1.AccessGrant) error {
	for _, g := range grants {
		if g.GetUserId() == ownerID {
			return invalid("the owner of the goal has access already")
		}
		if ok, err := s.isMember(ctx, a.WorkspaceID, g.GetUserId()); err != nil {
			return err
		} else if !ok {
			return invalid("a member you share the goal with is not in the workspace")
		}
	}
	return nil
}

func writeGoalGrants(ctx context.Context, tx pgx.Tx, goalID, grantedBy string, grants []*financev1.AccessGrant) error {
	if _, err := tx.Exec(ctx, `DELETE FROM finance_savings_goal_access WHERE goal_id = $1::uuid`, goalID); err != nil {
		return err
	}
	for _, g := range grants {
		lvl := "view"
		if g.GetLevel() == financev1.AccessLevel_ACCESS_LEVEL_WRITE {
			lvl = "write"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO finance_savings_goal_access (goal_id, user_id, level, granted_by) VALUES ($1::uuid, $2::uuid, $3, $4::uuid)
			ON CONFLICT (goal_id, user_id) DO UPDATE SET level = EXCLUDED.level`, goalID, g.GetUserId(), lvl, grantedBy); err != nil {
			return err
		}
	}
	return nil
}

// CreateSavingsGoal creates a goal. It posts nothing: the goal starts with no allocation.
func (s *Store) CreateSavingsGoal(ctx context.Context, a Actor, req *financev1.CreateSavingsGoalRequest) (*financev1.CreateSavingsGoalResponse, error) {
	f, err := checkGoalFields(req.GetName(), req.GetNote(), req.GetTargetMinor(), req.GetMonthlyMinor(), req.GetReminderDay())
	if err != nil {
		return nil, err
	}
	vis := visibilityName(req.GetVisibility())
	switch {
	case !a.Family():
		vis = "private" // a personal workspace has one member: nothing to choose
	case vis == "":
		vis = "private"
	}
	if vis == "shared" && !a.Manager() {
		return nil, apperrorDenied("only an owner or an admin creates a shared goal")
	}
	start, _, err := s.txDate(ctx, s.pool, a.WorkspaceID, req.GetStartDate())
	if err != nil {
		return nil, err
	}
	f.Start = start
	if f.TargetDate, err = parseOptionalDate(req.GetTargetDate()); err != nil {
		return nil, err
	}
	if f.TargetDate != nil && f.TargetDate.Before(start) {
		return nil, invalid("the target date cannot be before the start date")
	}
	hash := hashReq(req, func(r *financev1.CreateSavingsGoalRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "CreateSavingsGoal", hash, func(tx pgx.Tx) (Result, error) {
		cur := req.GetCurrency()
		if cur == "" {
			cur = currencyTx(ctx, tx, a.WorkspaceID)
		}
		if !ledger.Known(cur) {
			return nil, invalid("unknown currency")
		}
		if err := s.checkGrants(ctx, tx, a, a.UserID, req.GetGrants()); err != nil {
			return nil, err
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_savings_goals (workspace_id, name, note, currency, target_minor, start_date, target_date,
			monthly_minor, reminder_day, visibility, owner_user_id, created_by) VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, 0), NULLIF($9, 0), $10, $11, $11)
			RETURNING id::text`, a.WorkspaceID, f.Name, f.Note, cur, f.Target, f.Start, f.TargetDate, f.Monthly, f.ReminderDay, vis, a.UserID).Scan(&id); err != nil {
			return nil, err
		}
		if vis == "restricted" {
			if err := writeGoalGrants(ctx, tx, id, a.UserID, req.GetGrants()); err != nil {
				return nil, err
			}
		}
		return Result{"goal": id}, nil
	})
	if err != nil {
		return nil, err
	}
	g, err := s.goalResponse(ctx, a, res["goal"])
	if err != nil {
		return nil, err
	}
	return &financev1.CreateSavingsGoalResponse{Goal: g, Replayed: replayed}, nil
}

// syncCompletion sets completed_at when the goal holds its target and clears it when it does not hold it any more (a
// withdrawal, or a higher target). The goal row is locked by the caller.
func syncCompletion(ctx context.Context, tx pgx.Tx, goalID string, target int64) error {
	_, err := tx.Exec(ctx, `UPDATE finance_savings_goals g SET
		completed_at = CASE WHEN h.held >= $2 THEN COALESCE(g.completed_at, now()) END, updated_at = now()
		FROM (SELECT COALESCE(sum(`+allocSQL+`), 0)::bigint AS held FROM finance_savings_entries x WHERE x.goal_id = $1::uuid) h
		WHERE g.id = $1::uuid AND ((h.held >= $2) <> (g.completed_at IS NOT NULL))`, goalID, target)
	return err
}

// UpdateSavingsGoal changes the name, note, target, deadline, planned monthly amount and reminder day. The currency and
// the start date never change (they would rewrite the history of the goal).
func (s *Store) UpdateSavingsGoal(ctx context.Context, a Actor, req *financev1.UpdateSavingsGoalRequest) (*financev1.UpdateSavingsGoalResponse, error) {
	f, err := checkGoalFields(req.GetName(), req.GetNote(), req.GetTargetMinor(), req.GetMonthlyMinor(), req.GetReminderDay())
	if err != nil {
		return nil, err
	}
	if f.TargetDate, err = parseOptionalDate(req.GetTargetDate()); err != nil {
		return nil, err
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		g, err := loadGoal(ctx, tx, a, req.GetGoalId(), true)
		if err != nil {
			return err
		}
		if !g.CanWrite {
			return apperrorDenied("you cannot edit this goal")
		}
		if g.Archived {
			return precondition(ReasonArchived, "the goal is archived")
		}
		if g.Version != req.GetExpectedVersion() {
			return stale(g.Version)
		}
		if f.TargetDate != nil && f.TargetDate.Before(g.Start) {
			return invalid("the target date cannot be before the start date")
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_savings_goals SET name = $2, note = $3, target_minor = $4, target_date = $5, monthly_minor = NULLIF($6, 0),
			reminder_day = NULLIF($7, 0), version = version + 1, updated_at = now() WHERE id = $1::uuid`,
			g.ID, f.Name, f.Note, f.Target, f.TargetDate, f.Monthly, f.ReminderDay); err != nil {
			return err
		}
		return syncCompletion(ctx, tx, g.ID, f.Target)
	})
	if err != nil {
		return nil, err
	}
	g, err := s.goalResponse(ctx, a, req.GetGoalId())
	if err != nil {
		return nil, err
	}
	return &financev1.UpdateSavingsGoalResponse{Goal: g}, nil
}

// SetSavingsGoalAccess sets the visibility and the grants of a goal.
func (s *Store) SetSavingsGoalAccess(ctx context.Context, a Actor, req *financev1.SetSavingsGoalAccessRequest) (*financev1.SetSavingsGoalAccessResponse, error) {
	vis := visibilityName(req.GetVisibility())
	if vis == "" {
		return nil, invalid("choose shared, private or restricted")
	}
	if !a.Family() && vis != "private" {
		return nil, precondition("personal_workspace", "a personal workspace has no one to share a goal with")
	}
	err := s.tx(ctx, func(tx pgx.Tx) error {
		g, err := loadGoal(ctx, tx, a, req.GetGoalId(), true)
		if err != nil {
			return err
		}
		if !g.CanManage {
			return apperrorDenied("you cannot change who uses this goal")
		}
		if g.Version != req.GetExpectedVersion() {
			return stale(g.Version)
		}
		if vis == "shared" && g.Visibility != "shared" && !a.Manager() {
			return apperrorDenied("only an owner or an admin shares a goal with everybody")
		}
		if err := s.checkGrants(ctx, tx, a, g.OwnerID, req.GetGrants()); err != nil {
			return err
		}
		// only a restricted goal has grants: private is the owner alone, shared is everybody
		grants := req.GetGrants()
		if vis != "restricted" {
			grants = nil
		}
		if err := writeGoalGrants(ctx, tx, g.ID, a.UserID, grants); err != nil {
			return err
		}
		// a goal whose owner left and that stops being shared passes to the one who manages it: a non-shared goal has an owner
		_, err = tx.Exec(ctx, `UPDATE finance_savings_goals SET visibility = $2, version = version + 1, updated_at = now(),
			owner_user_id = CASE WHEN $2 <> 'shared' AND NOT $4::bool THEN $3::uuid ELSE owner_user_id END WHERE id = $1::uuid`,
			g.ID, vis, a.UserID, g.OwnerActive)
		return err
	})
	if err != nil {
		return nil, err
	}
	g, err := s.goalResponse(ctx, a, req.GetGoalId())
	if err != nil {
		return nil, err
	}
	return &financev1.SetSavingsGoalAccessResponse{Goal: g}, nil
}

// ArchiveSavingsGoal archives a goal that holds nothing: the history stays, the goal leaves the list. Idempotent by state.
func (s *Store) ArchiveSavingsGoal(ctx context.Context, a Actor, req *financev1.ArchiveSavingsGoalRequest) (*financev1.ArchiveSavingsGoalResponse, error) {
	applied := true
	err := s.tx(ctx, func(tx pgx.Tx) error {
		g, err := loadGoal(ctx, tx, a, req.GetGoalId(), true)
		if err != nil {
			return err
		}
		if !g.CanManage {
			return apperrorDenied("you cannot archive this goal")
		}
		if g.Archived {
			applied = false
			return nil
		}
		var held int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(`+allocSQL+`), 0)::bigint FROM finance_savings_entries x WHERE x.goal_id = $1::uuid`, g.ID).Scan(&held); err != nil {
			return err
		}
		if held > 0 {
			return precondition(ReasonHasAllocation, "withdraw the savings of the goal first")
		}
		_, err = tx.Exec(ctx, `UPDATE finance_savings_goals SET archived_at = now(), version = version + 1, updated_at = now() WHERE id = $1::uuid`, g.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	g, err := s.goalResponse(ctx, a, req.GetGoalId())
	if err != nil {
		return nil, err
	}
	return &financev1.ArchiveSavingsGoalResponse{Goal: g, AlreadyApplied: !applied}, nil
}

// RestoreSavingsGoal restores an archived goal. Idempotent by state.
func (s *Store) RestoreSavingsGoal(ctx context.Context, a Actor, req *financev1.RestoreSavingsGoalRequest) (*financev1.RestoreSavingsGoalResponse, error) {
	applied := true
	err := s.tx(ctx, func(tx pgx.Tx) error {
		g, err := loadGoal(ctx, tx, a, req.GetGoalId(), true)
		if err != nil {
			return err
		}
		if !g.CanManage {
			return apperrorDenied("you cannot restore this goal")
		}
		if !g.Archived {
			applied = false
			return nil
		}
		// a non-shared goal needs an owner: the one who restores it takes it when its owner left
		_, err = tx.Exec(ctx, `UPDATE finance_savings_goals SET archived_at = NULL, version = version + 1, updated_at = now(),
			owner_user_id = CASE WHEN visibility <> 'shared' AND NOT $3::bool THEN $2::uuid ELSE owner_user_id END WHERE id = $1::uuid`, g.ID, a.UserID, g.OwnerActive)
		return err
	})
	if err != nil {
		return nil, err
	}
	g, err := s.goalResponse(ctx, a, req.GetGoalId())
	if err != nil {
		return nil, err
	}
	return &financev1.RestoreSavingsGoalResponse{Goal: g, AlreadyApplied: !applied}, nil
}

// ---- allocating ----

// savingsMove is a contribution or a withdrawal.
type savingsMove struct {
	Kind, GoalID, AccountID, Note string
	Amount                        int64
	Date                          time.Time
}

// checkSavingsMove validates a request of AddSavingsContribution and WithdrawSavings.
func (s *Store) checkSavingsMove(ctx context.Context, a Actor, kind, goalID, accountID string, amount int64, occurredOn, note string) (savingsMove, error) {
	m := savingsMove{Kind: kind, GoalID: goalID, AccountID: accountID, Amount: amount}
	if amount <= 0 {
		return m, invalid("the amount must be above zero")
	}
	if accountID == "" {
		return m, invalid("choose the account")
	}
	var err error
	if m.Note, err = cleanNote(note); err != nil {
		return m, err
	}
	date, today, err := s.txDate(ctx, s.pool, a.WorkspaceID, occurredOn)
	if err != nil {
		return m, err
	}
	if date.After(today) {
		return m, invalid("an allocation cannot be dated in the future")
	}
	m.Date = date
	return m, nil
}

// applySavingsMove is the one place an allocation changes. The goal row is locked first, so the allocations of a goal
// change one at a time. A contribution then locks the account (as the writes of the ledger do) and reads its balance and
// what ALL the goals hold on it in a statement of its own after the lock: two goals can never allocate the same money
// twice, however the requests interleave. A withdrawal needs no account lock (it only lowers what is held) and no access
// to the account: whoever can write the goal can release what it holds.
func (s *Store) applySavingsMove(ctx context.Context, a Actor, key, rpc string, hash []byte, m savingsMove) (*financev1.SavingsGoal, *financev1.SavingsEntry, bool, error) {
	res, replayed, err := s.Idempotent(ctx, a, key, rpc, hash, func(tx pgx.Tx) (Result, error) {
		g, err := loadGoal(ctx, tx, a, m.GoalID, true)
		if err != nil {
			return nil, err
		}
		if !g.CanWrite {
			return nil, apperrorDenied("you cannot change the savings of this goal")
		}
		if m.Kind == "contribution" {
			if g.Archived {
				return nil, precondition(ReasonArchived, "the goal is archived")
			}
			if g.UsedAt != nil {
				return nil, precondition(ReasonUsed, "the goal is used: reopen it to set money aside again")
			}
			accts, err := lockWritable(ctx, tx, a, m.AccountID)
			if err != nil {
				return nil, err
			}
			acc := accts[m.AccountID]
			if acc.Class != "asset" {
				return nil, invalid("savings are set aside from an asset account, not from a credit card")
			}
			if acc.Currency != g.Currency {
				return nil, precondition(ReasonCurrencyMismatch, "the account is in "+acc.Currency+" and the goal in "+g.Currency)
			}
			if available := acc.balance() - acc.Allocated; m.Amount > available {
				return nil, precondition(ReasonOverAvailable, fmt.Sprintf("only %d of the account %s is not set aside for a goal already", max(available, 0), acc.Name)).
					WithReason(ReasonOverAvailable, "available_minor", fmt.Sprint(max(available, 0)))
			}
		} else {
			var held int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(`+allocSQL+`), 0)::bigint FROM finance_savings_entries x
				WHERE x.goal_id = $1::uuid AND x.account_id::text = $2`, g.ID, m.AccountID).Scan(&held); err != nil {
				return nil, err
			}
			if m.Amount > held {
				return nil, precondition(ReasonOverAllocation, fmt.Sprintf("the goal holds only %d on this account", held)).
					WithReason(ReasonOverAllocation, "held_minor", fmt.Sprint(held))
			}
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_savings_entries (workspace_id, goal_id, account_id, kind, amount_minor, currency, occurred_on, note, created_by)
			VALUES ($1, $2::uuid, $3::uuid, $4, $5, $6, $7, $8, $9::uuid) RETURNING id::text`,
			a.WorkspaceID, g.ID, m.AccountID, m.Kind, m.Amount, g.Currency, m.Date, m.Note, a.UserID).Scan(&id); err != nil {
			return nil, err
		}
		if err := syncCompletion(ctx, tx, g.ID, g.Target); err != nil {
			return nil, err
		}
		return Result{"goal": g.ID, "entry": id}, nil
	})
	if err != nil {
		return nil, nil, false, err
	}
	goal, err := s.goalResponse(ctx, a, res["goal"])
	if err != nil {
		return nil, nil, false, err
	}
	rows, err := s.pool.Query(ctx, entrySQL()+` AND x.id::text = $4`, a.WorkspaceID, a.UserID, a.Manager(), res["entry"])
	if err != nil {
		return nil, nil, false, wrapDB(err)
	}
	list, err := scanSavingsEntries(rows)
	rows.Close()
	if err != nil || len(list) == 0 {
		return nil, nil, false, wrapDB(err)
	}
	return goal, list[0], replayed, nil
}

// AddSavingsContribution allocates money of an account to a goal. No money moves and no ledger entry is posted.
func (s *Store) AddSavingsContribution(ctx context.Context, a Actor, req *financev1.AddSavingsContributionRequest) (*financev1.AddSavingsContributionResponse, error) {
	m, err := s.checkSavingsMove(ctx, a, "contribution", req.GetGoalId(), req.GetAccountId(), req.GetAmountMinor(), req.GetOccurredOn(), req.GetNote())
	if err != nil {
		return nil, err
	}
	hash := hashReq(req, func(r *financev1.AddSavingsContributionRequest) { r.IdempotencyKey = "" })
	g, e, replayed, err := s.applySavingsMove(ctx, a, req.GetIdempotencyKey(), "AddSavingsContribution", hash, m)
	if err != nil {
		return nil, err
	}
	return &financev1.AddSavingsContributionResponse{Goal: g, Entry: e, Replayed: replayed}, nil
}

// WithdrawSavings releases money a goal holds on an account. No money moves and no ledger entry is posted.
func (s *Store) WithdrawSavings(ctx context.Context, a Actor, req *financev1.WithdrawSavingsRequest) (*financev1.WithdrawSavingsResponse, error) {
	m, err := s.checkSavingsMove(ctx, a, "withdrawal", req.GetGoalId(), req.GetAccountId(), req.GetAmountMinor(), req.GetOccurredOn(), req.GetNote())
	if err != nil {
		return nil, err
	}
	hash := hashReq(req, func(r *financev1.WithdrawSavingsRequest) { r.IdempotencyKey = "" })
	g, e, replayed, err := s.applySavingsMove(ctx, a, req.GetIdempotencyKey(), "WithdrawSavings", hash, m)
	if err != nil {
		return nil, err
	}
	return &financev1.WithdrawSavingsResponse{Goal: g, Entry: e, Replayed: replayed}, nil
}

func scanSavingsEntries(rows pgx.Rows) ([]*financev1.SavingsEntry, error) {
	var out []*financev1.SavingsEntry
	for rows.Next() {
		var e financev1.SavingsEntry
		var masked bool
		var kind string
		var date, created time.Time
		if err := rows.Scan(&e.Id, &e.GoalId, &e.AccountId, &masked, &kind, &e.AmountMinor, &e.Currency, &date, &e.Note, &e.CreatedBy, &created, &e.TransactionId, &e.DebtPaymentId, &e.Closing); err != nil {
			return nil, err
		}
		e.AccountMasked = masked
		e.Kind = financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_CONTRIBUTION
		switch kind {
		case "withdrawal":
			e.Kind = financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_WITHDRAWAL
		case "use":
			e.Kind = financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_USE
		case "unuse":
			e.Kind = financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_UNUSE
		}
		e.OccurredOn = formatDate(date)
		e.CreatedAt = timestamppb.New(created)
		out = append(out, &e)
	}
	return out, rows.Err()
}

// entrySQL reads the entries of the goals the caller can see ($1 workspace, $2 user, $3 manager); the caller adds its filters.
// account_masked: the caller cannot see the account (the id is still given: whoever writes the goal releases through it).
func entrySQL() string {
	return `SELECT x.id::text, x.goal_id::text, x.account_id::text, NOT ` + canViewSQL("ac") + `, x.kind, x.amount_minor, x.currency, x.occurred_on, x.note,
	x.created_by::text, x.created_at, COALESCE(x.transaction_id::text, ''), COALESCE(x.debt_payment_id::text, ''), x.closing FROM finance_savings_entries x JOIN finance_savings_goals g ON g.id = x.goal_id
	JOIN finance_accounts ac ON ac.id = x.account_id WHERE x.workspace_id = $1 AND ` + goalCanViewSQL("g")
}

// ListSavingsEntries lists the entries of a goal or an account (or every goal the caller sees), newest first.
func (s *Store) ListSavingsEntries(ctx context.Context, a Actor, req *financev1.ListSavingsEntriesRequest) (*financev1.ListSavingsEntriesResponse, error) {
	size, err := pagination.Size(req.GetPageSize())
	if err != nil {
		return nil, invalid(err.Error())
	}
	var out *financev1.ListSavingsEntriesResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = s.savingsEntries(ctx, tx, a, req.GetGoalId(), req.GetAccountId(), size, req.GetPageToken())
		return err
	})
	return out, err
}

func (s *Store) savingsEntries(ctx context.Context, q querier, a Actor, goalID, accountID string, size int, token string) (*financev1.ListSavingsEntriesResponse, error) {
	sql := entrySQL() + ` AND ($4 = '' OR x.goal_id::text = $4) AND ($5 = '' OR x.account_id::text = $5)`
	args := []any{a.WorkspaceID, a.UserID, a.Manager(), goalID, accountID}
	if token != "" {
		p, err := pagination.Decode(token, 3)
		if err != nil {
			return nil, invalid("bad page token")
		}
		sql += ` AND (x.occurred_on, x.created_at, x.id) < ($6::date, ` + microsToTime("$7") + `, $8::uuid)`
		args = append(args, p[0], p[1], p[2])
	}
	rows, err := q.Query(ctx, sql+` ORDER BY x.occurred_on DESC, x.created_at DESC, x.id DESC LIMIT `+itoa(size+1), args...)
	if err != nil {
		return nil, wrapDB(err)
	}
	list, err := scanSavingsEntries(rows)
	rows.Close()
	if err != nil {
		return nil, wrapDB(err)
	}
	out := &financev1.ListSavingsEntriesResponse{}
	if len(list) > size {
		list = list[:size]
		last := list[len(list)-1]
		out.NextPageToken = pagination.Encode(last.GetOccurredOn(), micros(last.GetCreatedAt().AsTime()), last.GetId())
	}
	out.Entries = list
	return out, nil
}

// ---- report ----

// GetSavingsReport returns the analytics of the savings the caller can see over the last `months` months ending at `month`.
// The monthly figures are in the workspace currency (goals of other currencies are counted in the totals only); the
// income of a month is the one of the dashboard, so the savings rate is the same figure everywhere.
func (s *Store) GetSavingsReport(ctx context.Context, a Actor, req *financev1.GetSavingsReportRequest) (*financev1.GetSavingsReportResponse, error) {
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
	start := end.AddDate(0, -(n - 1), 0)
	stop := end.AddDate(0, 1, 0)
	goals, err := s.goalsOf(ctx, s.pool, a, false)
	if err != nil {
		return nil, err
	}
	rep := &financev1.SavingsReport{Currency: cur, Allocated: allocatedTotals(goals)}
	for _, g := range goals {
		switch g.GetPace() {
		case financev1.SavingsPace_SAVINGS_PACE_COMPLETED:
			rep.GoalsCompleted++
		case financev1.SavingsPace_SAVINGS_PACE_BEHIND:
			rep.GoalsBehind++
			rep.GoalsActive++
		case financev1.SavingsPace_SAVINGS_PACE_OVERDUE:
			rep.GoalsOverdue++
			rep.GoalsActive++
		default:
			if g.GetPace() == financev1.SavingsPace_SAVINGS_PACE_ON_TRACK {
				rep.GoalsOnTrack++
			}
			rep.GoalsActive++
		}
		if g.GetUnderfunded() {
			rep.GoalsUnderfunded++
		}
	}
	idx := map[time.Time]int{}
	for m := start; m.Before(stop); m = m.AddDate(0, 1, 0) {
		idx[m] = len(rep.Months)
		rep.Months = append(rep.Months, &financev1.SavingsMonth{Month: m.Format("2006-01")})
	}
	rows, err := s.pool.Query(ctx, `SELECT date_trunc('month', x.occurred_on)::date, x.kind, sum(x.amount_minor)::bigint
		FROM finance_savings_entries x JOIN finance_savings_goals g ON g.id = x.goal_id
		WHERE x.workspace_id = $1 AND `+goalCanViewSQL("g")+` AND x.currency = $4 AND x.occurred_on >= $5 AND x.occurred_on < $6 GROUP BY 1, 2`,
		a.WorkspaceID, a.UserID, a.Manager(), cur, start, stop)
	if err != nil {
		return nil, wrapDB(err)
	}
	for rows.Next() {
		var m time.Time
		var kind string
		var v int64
		if err := rows.Scan(&m, &kind, &v); err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		p := rep.Months[idx[m]]
		switch kind {
		case "contribution":
			p.ContributedMinor += v
		case "unuse":
			p.WithdrawnMinor -= v // a voided use takes back what it took out
		default:
			p.WithdrawnMinor += v
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	fl, err := flows(ctx, s.pool, a, false, start, stop)
	if err != nil {
		return nil, wrapDB(err)
	}
	for k, v := range fl {
		if k.Income && k.Currency == cur {
			rep.Months[idx[k.Month]].IncomeMinor += v
		}
	}
	for _, p := range rep.Months {
		p.NetMinor = p.ContributedMinor - p.WithdrawnMinor
	}
	recent, err := s.savingsEntries(ctx, s.pool, a, "", "", 10, "")
	if err != nil {
		return nil, err
	}
	rep.Recent = recent.Entries
	return &financev1.GetSavingsReportResponse{Report: rep}, nil
}

// dashboardSavings is the savings block of the dashboard: what the goals the caller sees hold, and how many are underfunded.
func (s *Store) dashboardSavings(ctx context.Context, a Actor) ([]*financev1.Money, int32, error) {
	goals, err := s.goalsOf(ctx, s.pool, a, false)
	if err != nil {
		return nil, 0, err
	}
	var under int32
	for _, g := range goals {
		if g.GetUnderfunded() {
			under++
		}
	}
	return allocatedTotals(goals), under, nil
}
