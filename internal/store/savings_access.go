package store

import (
	"context"
	"fmt"
	"time"

	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/workspaceclient"
	"github.com/jackc/pgx/v5"
)

// Who sees and uses a savings goal. The model is the one of the accounts (shared | private | restricted with per-user
// view|write grants) but it is independent of it: seeing a goal never reveals an account, and the access to an account
// never opens a goal. Query parameter convention as for accounts: $1 = workspace id, $2 = user id, $3 = the user is the
// owner or an admin of the workspace.
//
// A goal whose owner left the workspace is not hidden: its owner and the admins of the workspace see and manage it (the
// allocations in it are claims on money of the workspace, they must not become unreachable).

// goalCanViewFor: shared, owned by the user, granted to the user, or (manager) ownerless. user and manager are SQL
// expressions: a member of a query, or the caller ($2, $3::bool).
func goalCanViewFor(a, user, manager string) string {
	return fmt.Sprintf(`(%[1]s.visibility = 'shared' OR %[1]s.owner_user_id = %[2]s OR EXISTS
		(SELECT 1 FROM finance_savings_goal_access ga WHERE ga.goal_id = %[1]s.id AND ga.user_id = %[2]s)
		OR (%[3]s AND NOT %[4]s))`, a, user, manager, ownerActiveSQL(a))
}

func goalCanWriteFor(a, user, manager string) string {
	return fmt.Sprintf(`(%[1]s.visibility = 'shared' OR %[1]s.owner_user_id = %[2]s OR EXISTS
		(SELECT 1 FROM finance_savings_goal_access ga WHERE ga.goal_id = %[1]s.id AND ga.user_id = %[2]s AND ga.level = 'write')
		OR (%[3]s AND NOT %[4]s))`, a, user, manager, ownerActiveSQL(a))
}

func goalCanViewSQL(a string) string  { return goalCanViewFor(a, "$2", "$3::bool") }
func goalCanWriteSQL(a string) string { return goalCanWriteFor(a, "$2", "$3::bool") }

// goalCanManageSQL: the owner of the goal; the owner or an admin of the workspace for a shared goal and for one whose
// owner left.
func goalCanManageSQL(a string) string {
	return fmt.Sprintf(`(%[1]s.owner_user_id = $2 OR (%[1]s.visibility = 'shared' AND $3::bool) OR ($3::bool AND NOT %[2]s))`, a, ownerActiveSQL(a))
}

type goalRow struct {
	ID, Name, Note, Currency, Visibility, OwnerID string
	Target, Monthly                               int64
	ReminderDay                                   int
	Start                                         time.Time
	TargetDate                                    *time.Time
	CompletedAt, UsedAt, ArchivedAt               *time.Time
	Archived                                      bool
	Version                                       int64
	OwnerActive, CanView, CanWrite, CanManage     bool
}

const goalCols = `g.id::text, g.name, g.note, g.currency, g.target_minor, COALESCE(g.monthly_minor, 0), COALESCE(g.reminder_day, 0)::int,
	g.start_date, g.target_date, g.visibility, COALESCE(g.owner_user_id::text, ''), g.completed_at, g.used_at, g.archived_at, g.version`

func goalAccessCols() string {
	return ownerActiveSQL("g") + `, ` + goalCanViewSQL("g") + `, ` + goalCanWriteSQL("g") + `, ` + goalCanManageSQL("g")
}

func scanGoal(row pgx.Row) (goalRow, error) {
	var r goalRow
	err := row.Scan(&r.ID, &r.Name, &r.Note, &r.Currency, &r.Target, &r.Monthly, &r.ReminderDay, &r.Start, &r.TargetDate, &r.Visibility,
		&r.OwnerID, &r.CompletedAt, &r.UsedAt, &r.ArchivedAt, &r.Version, &r.OwnerActive, &r.CanView, &r.CanWrite, &r.CanManage)
	r.Archived = r.ArchivedAt != nil
	return r, err
}

// loadGoal reads one goal of the workspace as the caller; NotFound when the caller cannot see it. With lock the row is
// locked FOR UPDATE first, in a statement of its own (see loadAccount: a read in the statement that waited for the lock
// would still see the old snapshot of the allocations).
func loadGoal(ctx context.Context, tx pgx.Tx, a Actor, id string, lock bool) (goalRow, error) {
	if lock {
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM finance_savings_goals WHERE workspace_id = $1 AND id::text = $2 FOR UPDATE`, a.WorkspaceID, id).Scan(&locked); err != nil {
			return goalRow{}, notFoundOr(err, "goal")
		}
	}
	r, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalCols+`, `+goalAccessCols()+` FROM finance_savings_goals g WHERE g.workspace_id = $1 AND g.id::text = $4`,
		a.WorkspaceID, a.UserID, a.Manager(), id))
	if err != nil {
		return goalRow{}, notFoundOr(err, "goal")
	}
	if !r.CanView {
		return goalRow{}, notFound("goal")
	}
	return r, nil
}

// GoalAudience lists the members of the workspace who may be told about a goal: those who can see it, or only those
// who can contribute to it (write). Never beyond the visibility of the goal.
func (s *Store) GoalAudience(ctx context.Context, workspaceID, goalID string, write bool) ([]string, error) {
	if s.dir == nil {
		return nil, apperror.Internal("the workspace directory is not configured")
	}
	list, err := s.dir.Members(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	if len(list) > maxMembers {
		return nil, apperror.FailedPrecondition("the workspace has too many members")
	}
	ids := make([]string, 0, len(list))
	managers := make([]bool, 0, len(list))
	for _, m := range list {
		ids = append(ids, m.UserID)
		managers = append(managers, m.Role == workspaceclient.Owner || m.Role == workspaceclient.Admin)
	}
	view := goalCanViewFor("g", "m.user_id", "m.manager")
	if write {
		view = goalCanWriteFor("g", "m.user_id", "m.manager")
	}
	rows, err := s.pool.Query(ctx, `SELECT m.user_id::text FROM unnest($3::uuid[], $4::bool[]) AS m (user_id, manager)
		JOIN finance_savings_goals g ON g.id = $2::uuid AND g.workspace_id = $1
		WHERE `+view+` ORDER BY m.user_id`, workspaceID, goalID, ids, managers)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, wrapDB(err)
		}
		out = append(out, id)
	}
	return out, wrapDB(rows.Err())
}
