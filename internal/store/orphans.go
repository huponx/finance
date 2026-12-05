package store

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/huponx/gocommon/workspaceclient"
	"github.com/jackc/pgx/v5"
)

// A workspace that was deleted can leave rows behind (there is no foreign key to stop that: a page that was open
// when the workspace was deleted, a delete that stopped half way while finance was down). The sweep asks the workspace
// service which of the workspaces finance holds rows for still exist and removes the data of the others, with the
// same code as a delete of a workspace (ResetWorkspace with remove).

// workspaceTables lists the finance tables that have a workspace_id (read from the schema, so a new table is
// covered without a second list; TestRemoveWorkspaceLeavesNothing checks that ResetWorkspace deletes from all of them).
func (s *Store) workspaceTables(ctx context.Context) ([]string, error) {
	rows, err := s.raw.Query(ctx, `SELECT c.table_name FROM information_schema.columns c
		JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name AND t.table_type = 'BASE TABLE'
		WHERE c.table_schema = current_schema() AND c.column_name = 'workspace_id' AND c.data_type = 'uuid'
		AND c.table_name LIKE 'finance\_%' ORDER BY 1`)
	if err != nil {
		return nil, wrapDB(err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// WorkspaceIDs (paged; the sweep itself reads a snapshot, see snapshotWorkspaceIDs) returns up to limit distinct workspace ids (uuid text, ascending) after the id `after` ("" for the first
// page) that any finance table holds rows for. Each table gives its own first `limit` ids after `after` (an index scan
// that stops after that many distinct ids when workspace_id leads an index), and the union is cut to `limit`.
func (s *Store) WorkspaceIDs(ctx context.Context, after string, limit int) ([]string, error) {
	tables, err := s.workspaceTables(ctx)
	if err != nil {
		return nil, err
	}
	if len(tables) == 0 {
		return nil, nil
	}
	parts := make([]string, 0, len(tables))
	for _, t := range tables {
		parts = append(parts, fmt.Sprintf(`(SELECT DISTINCT workspace_id FROM %s WHERE workspace_id IS NOT NULL
			AND ($1 = '' OR workspace_id > $1::uuid) ORDER BY workspace_id LIMIT $2)`, pgx.Identifier{t}.Sanitize()))
	}
	rows, err := s.raw.Query(ctx, `SELECT workspace_id::text FROM (`+strings.Join(parts, " UNION ")+`) u ORDER BY workspace_id LIMIT $2`, after, limit)
	if err != nil {
		return nil, wrapDB(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return ids, wrapDB(err)
}

// snapshotWorkspaceIDs returns every workspace id any finance table holds rows for, ascending, in ONE query: each table
// is read once per run (some child tables have no index that starts with workspace_id, so a query per page would scan
// them again and again). The number of workspaces is small next to the number of rows.
func (s *Store) snapshotWorkspaceIDs(ctx context.Context) ([]string, error) {
	tables, err := s.workspaceTables(ctx)
	if err != nil || len(tables) == 0 {
		return nil, err
	}
	parts := make([]string, 0, len(tables))
	for _, t := range tables {
		parts = append(parts, fmt.Sprintf(`SELECT DISTINCT workspace_id FROM %s WHERE workspace_id IS NOT NULL`, pgx.Identifier{t}.Sanitize()))
	}
	rows, err := s.raw.Query(ctx, `SELECT workspace_id::text FROM (`+strings.Join(parts, " UNION ")+`) u ORDER BY 1`)
	if err != nil {
		return nil, wrapDB(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return ids, wrapDB(err)
}

// SweepOrphans removes, through remove, the data of the workspaces the workspace service no longer knows (see
// workspaceclient.Sweeper for the safeguards; at most maxRemovals per run). It does nothing when no directory is set.
func (s *Store) SweepOrphans(ctx context.Context, remove func(ctx context.Context, workspaceID string) error, maxRemovals int) (workspaceclient.SweepResult, error) {
	if s.dir == nil {
		return workspaceclient.SweepResult{}, nil
	}
	ids, err := s.snapshotWorkspaceIDs(ctx)
	if err != nil {
		return workspaceclient.SweepResult{}, err
	}
	list := func(_ context.Context, after string, limit int) ([]string, error) {
		i := sort.SearchStrings(ids, after)
		for i < len(ids) && ids[i] <= after {
			i++
		}
		return ids[i:min(i+limit, len(ids))], nil
	}
	return workspaceclient.Sweeper{Dir: s.dir, List: list, Remove: remove, MaxRemovals: maxRemovals}.Run(ctx)
}
