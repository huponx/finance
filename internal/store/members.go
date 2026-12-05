package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/workspaceclient"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Who belongs to a workspace is not in this database (the workspace service owns it): the SQL of the access rules
// takes the member list as a uuid[] parameter. A query writes the token `@members` where it needs the array; db turns
// it into the next placeholder and appends the list as the last argument. The workspace is the FIRST argument of such
// a query (the convention of every query of accounts and goals: $1 = workspace id), so the list is read with one
// Directory.Members call (the client caches it for a few seconds).

// membersToken is the placeholder of the member list in a SQL text.
const membersToken = "@members"

// maxMembers bounds the list that goes into one statement (a workspace has far fewer).
const maxMembers = 500

// db is the pool, or a transaction of it, with the expansion of @members.
type db struct {
	*pgxpool.Pool
	dir func() workspaceclient.Directory
}

func newDB(pool *pgxpool.Pool, dir func() workspaceclient.Directory) *db {
	return &db{Pool: pool, dir: dir}
}

// memberIDs returns the user ids of the members of a workspace.
func memberIDs(ctx context.Context, dir workspaceclient.Directory, workspaceID string) ([]string, error) {
	if dir == nil {
		return nil, apperror.Internal("the workspace directory is not configured")
	}
	list, err := dir.Members(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	if len(list) > maxMembers {
		return nil, apperror.FailedPrecondition("the workspace has too many members")
	}
	ids := make([]string, 0, len(list))
	for _, m := range list {
		ids = append(ids, m.UserID)
	}
	return ids, nil
}

func expand(ctx context.Context, dir workspaceclient.Directory, sql string, args []any) (string, []any, error) {
	if !strings.Contains(sql, membersToken) {
		return sql, args, nil
	}
	if len(args) == 0 {
		return "", nil, apperror.Internal("a query with @members needs the workspace as its first argument")
	}
	ws, ok := args[0].(string)
	if _, err := uuid.Parse(ws); !ok || err != nil {
		return "", nil, apperror.Internal("a query with @members needs the workspace as its first argument")
	}
	ids, err := memberIDs(ctx, dir, ws)
	if err != nil {
		return "", nil, err
	}
	sql = strings.ReplaceAll(sql, membersToken, fmt.Sprintf("$%d::uuid[]", len(args)+1))
	return sql, append(args[:len(args):len(args)], ids), nil
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

func (d *db) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	sql, args, err := expand(ctx, d.dir(), sql, args)
	if err != nil {
		return nil, err
	}
	return d.Pool.Query(ctx, sql, args...)
}

func (d *db) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	sql, args, err := expand(ctx, d.dir(), sql, args)
	if err != nil {
		return errRow{err}
	}
	return d.Pool.QueryRow(ctx, sql, args...)
}

func (d *db) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	sql, args, err := expand(ctx, d.dir(), sql, args)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	return d.Pool.Exec(ctx, sql, args...)
}

func (d *db) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &dbTx{Tx: tx, dir: d.dir}, nil
}

// dbTx is a transaction with the expansion of @members.
type dbTx struct {
	pgx.Tx
	dir func() workspaceclient.Directory
}

func (t *dbTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	sql, args, err := expand(ctx, t.dir(), sql, args)
	if err != nil {
		return nil, err
	}
	return t.Tx.Query(ctx, sql, args...)
}

func (t *dbTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	sql, args, err := expand(ctx, t.dir(), sql, args)
	if err != nil {
		return errRow{err}
	}
	return t.Tx.QueryRow(ctx, sql, args...)
}

func (t *dbTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	sql, args, err := expand(ctx, t.dir(), sql, args)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	return t.Tx.Exec(ctx, sql, args...)
}

func (t *dbTx) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := t.Tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &dbTx{Tx: tx, dir: t.dir}, nil
}
