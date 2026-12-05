// Package store is the PostgreSQL access of the finance service. The schema lives in the db-migration repository
// (finance_* tables, V54). Every business operation, its splits and all its ledger entries are written in ONE database
// transaction; balances are never stored, they are sums of finance_ledger_entries.
//
// The store reads no table of another service: who belongs to a workspace comes from the workspace service (the
// Directory, see members.go) and names of users from identity (the Users directory).
// It returns the protobuf messages of finance.v1 directly and apperror errors (gRPC codes with reasons).
package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/huponx/finance/internal/ledger"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/calendarclient"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/workspaceclient"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
)

// Limits and grace periods.
const (
	MaxSplits = 20
	// UndoGrace is how long a voided transaction, debt or payment can be reposted.
	UndoGrace = 10 * time.Minute
	// IdempotencyTTL is how long an idempotency key is kept.
	IdempotencyTTL = 7 * 24 * time.Hour
)

// Reasons a client may want to recognize.
const (
	ReasonStale         = "stale_version"
	ReasonKeyReused     = "idempotency_key_reused"
	ReasonUndoExpired   = "undo_expired"
	ReasonNameTaken     = "name_taken"
	ReasonAccountInUse  = "account_in_use"
	ReasonCategoryInUse = "category_in_use"
	// ReasonSystemCategory: what a workspace cannot do to a system category (shared by every workspace).
	ReasonSystemCategory    = "system_category"
	ReasonBalanceNotZero    = "balance_not_zero"
	ReasonOverBudget        = "allocation_exceeds_budget"
	ReasonRefundTooLarge    = "refund_exceeds_purchase"
	ReasonOverpay           = "payment_exceeds_outstanding"
	ReasonArchived          = "archived"
	ReasonCurrencyMismatch  = "currency_mismatch"
	ReasonSplitsMismatch    = "splits_mismatch"
	ReasonHasRefunds        = "has_refunds"
	ReasonHasPayments       = "has_payments"
	ReasonPastMonth         = "past_month"
	ReasonLinkedTransaction = "linked_transaction"
	ReasonDetail            = "detail"
	ReasonStartDateFuture   = "start_date_future"
)

// Actor is the caller inside a workspace: who, with which role. The service fills it from the token and the
// membership check.
type Actor struct {
	WorkspaceID string
	UserID      string
	Role        workspaceclient.Role
	Kind        workspaceclient.Kind
}

// Manager reports whether the caller is the owner or an admin of the workspace.
func (a Actor) Manager() bool {
	return a.Role == workspaceclient.Owner || a.Role == workspaceclient.Admin
}

// Family reports whether the workspace is a family.
func (a Actor) Family() bool { return a.Kind == workspaceclient.Family }

// Store wraps the pool.
type Store struct {
	// pool expands @members (members.go); raw is the plain pool.
	pool *db
	raw  *pgxpool.Pool
	now  func() time.Time
	// dir tells who belongs to a workspace, users resolves names (both RPC clients of other services).
	dir   workspaceclient.Directory
	users identityclient.Directory
	// calendar gives the days off of a country (installments that move to a working day); nil: weekends only
	calendar calendarclient.Source
}

// New connects and pings.
func New(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	return NewFromPool(pool), nil
}

// NewFromPool wraps an existing pool (tests).
func NewFromPool(pool *pgxpool.Pool) *Store {
	s := &Store{raw: pool, now: time.Now}
	s.pool = newDB(pool, func() workspaceclient.Directory { return s.dir })
	return s
}

// SetDirectory sets the workspace service as seen by the store (who belongs to a workspace, its name).
func (s *Store) SetDirectory(d workspaceclient.Directory) { s.dir = d }

// SetUsers sets the identity service as seen by the store (names of users).
func (s *Store) SetUsers(u identityclient.Directory) { s.users = u }

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Ping is the readiness check.
func (s *Store) Ping(ctx context.Context) error { return s.raw.Ping(ctx) }

// Close releases the pool.
func (s *Store) Close() { s.raw.Close() }

// Pool returns the pool (tests and the reconciliation check).
func (s *Store) Pool() *pgxpool.Pool { return s.raw }

// tx runs fn in a database transaction.
func (s *Store) tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	err := pgx.BeginFunc(ctx, s.pool, fn)
	return wrapDB(err)
}

// wrapDB turns the errors of the database that mean something to a client into apperror errors.
func wrapDB(err error) error {
	if err == nil {
		return nil
	}
	var ae *apperror.Error
	if errors.As(err, &ae) {
		return err
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return apperror.AlreadyExists("already exists").WithReason(ReasonNameTaken)
		case "23503":
			return apperror.FailedPrecondition("it is still referenced")
		case "23514":
			return apperror.InvalidArgument(pe.Message)
		case "23P01":
			return apperror.FailedPrecondition("the budget periods overlap")
		case "40001", "40P01":
			return apperror.Wrap(codes.Aborted, "conflicting update, retry", err)
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return apperror.NotFound("not found")
	}
	return err
}

func notFound(what string) *apperror.Error { return apperror.NotFound(what + " not found") }

func invalid(msg string) *apperror.Error { return apperror.InvalidArgument(msg) }

// invalidDetail is invalid for an input the form could not check itself: the reason "detail" carries the message, so the web
// shows it instead of the generic sentence of the code.
func invalidDetail(msg string) *apperror.Error {
	return apperror.InvalidArgument(msg).WithReason(ReasonDetail, "message", msg)
}

// invalidReason is invalid with a reason of its own that the web translates; msg is the English text (the fallback) and kv
// the parameters the translation fills in.
func invalidReason(reason, msg string, kv ...string) *apperror.Error {
	return apperror.InvalidArgument(msg).WithReason(reason, kv...)
}

func precondition(reason, msg string) *apperror.Error {
	return apperror.FailedPrecondition(msg).WithReason(reason)
}

// stale is the error of an update whose expected_version is not the current one.
func stale(current int64) *apperror.Error {
	return apperror.Wrap(codes.Aborted, "changed by someone else", errors.New("stale version")).
		WithReason(ReasonStale, "current_version", fmt.Sprint(current))
}

// ---- idempotency ----

// Result is what an idempotent create keeps to answer a replay: the ids it made.
type Result map[string]string

// Idempotent runs a creating write at most once per (workspace, user, key). The key is recorded in the same database
// transaction as the write, so it exists if and only if the write committed. A replay with the same request answers
// with the stored result and writes nothing; the same key with another request is refused; two concurrent requests with
// the same key serialize on the primary key and only one writes. fn gets the transaction and returns the ids to keep.
func (s *Store) Idempotent(ctx context.Context, a Actor, key, rpc string, requestHash []byte,
	fn func(tx pgx.Tx) (Result, error)) (res Result, replayed bool, err error) {
	if key == "" {
		return nil, false, invalid("idempotency_key is required")
	}
	if len(key) != 36 {
		return nil, false, invalid("idempotency_key must be a UUID")
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO finance_idempotency_keys (workspace_id, user_id, key, rpc, request_hash)
			VALUES ($1, $2, $3::uuid, $4, $5) ON CONFLICT DO NOTHING`, a.WorkspaceID, a.UserID, key, rpc, requestHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var oldRPC string
			var oldHash []byte
			var raw []byte
			if err := tx.QueryRow(ctx, `SELECT rpc, request_hash, result FROM finance_idempotency_keys
				WHERE workspace_id = $1 AND user_id = $2 AND key = $3::uuid`, a.WorkspaceID, a.UserID, key).Scan(&oldRPC, &oldHash, &raw); err != nil {
				return err
			}
			if oldRPC != rpc || string(oldHash) != string(requestHash) {
				return precondition(ReasonKeyReused, "idempotency key reused with a different request")
			}
			res = Result{}
			_ = json.Unmarshal(raw, &res)
			replayed = true
			return nil
		}
		out, err := fn(tx)
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(out)
		if _, err := tx.Exec(ctx, `UPDATE finance_idempotency_keys SET result = $4 WHERE workspace_id = $1 AND user_id = $2 AND key = $3::uuid`,
			a.WorkspaceID, a.UserID, key, raw); err != nil {
			return err
		}
		res = out
		return nil
	})
	return res, replayed, err
}

// Hash is the request hash an idempotent call stores: the SHA-256 of the canonical bytes of the request.
func Hash(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

// PurgeIdempotencyKeys deletes the keys older than IdempotencyTTL and returns how many.
func (s *Store) PurgeIdempotencyKeys(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM finance_idempotency_keys WHERE created_at < now() - make_interval(secs => $1)`, IdempotencyTTL.Seconds())
	return tag.RowsAffected(), wrapDB(err)
}

// ---- per-user usage (quick add preferences) ----

// useSubject records that the user used an account, a category or a payer: the quick add orders its choices by it. It
// is per user, never workspace-level: one member's habits must not reorder another's.
func useSubject(ctx context.Context, tx pgx.Tx, a Actor, kind, subjectID string) error {
	_, err := tx.Exec(ctx, `INSERT INTO finance_user_usage (workspace_id, user_id, kind, subject_id) VALUES ($1, $2, $3, $4::uuid)
		ON CONFLICT (workspace_id, user_id, kind, subject_id) DO UPDATE SET last_used_at = now(), use_count = finance_user_usage.use_count + 1`,
		a.WorkspaceID, a.UserID, kind, subjectID)
	return err
}

// ---- workspace ----

// systemCategories are the categories every workspace starts with. The key is stable (the web translates by it and the
// server finds a category by it); the name is the default and the fallback, in English.
var systemCategories = []struct{ Key, Kind, Name string }{
	{"food", "expense", "Food"}, {"transport", "expense", "Transport"}, {"home", "expense", "Home"},
	{"bills", "expense", "Bills"}, {"health", "expense", "Health"}, {"education", "expense", "Education"},
	{"fun", "expense", "Fun"}, {CatTransferFee, "expense", "Transfer fee"}, {CatLoanInterest, "expense", "Loan interest"},
	{CatLoanFee, "expense", "Loan fee"}, {"other", "expense", "Other"},
	{"salary", "income", "Salary"}, {CatInterestReceived, "income", "Interest received"},
	{CatFeesReceived, "income", "Fees received"}, {"other_income", "income", "Other income"},
}

// SystemKeys lists the keys of the system categories.
func SystemKeys() []string {
	out := make([]string, len(systemCategories))
	for i, c := range systemCategories {
		out[i] = c.Key
	}
	return out
}

// System keys of the categories the debts and the transfer fee use.
const (
	CatTransferFee      = "transfer_fee"
	CatLoanInterest     = "loan_interest"
	CatLoanFee          = "loan_fee"
	CatInterestReceived = "interest_received"
	CatFeesReceived     = "fees_received"
)

// EnsureWorkspace creates the settings of a workspace on its first use. Safe under concurrency: the insert is ON CONFLICT
// DO NOTHING. The categories every workspace starts with are the shared system categories (V71): no copy is made.
//
// The workspace must still exist (an uncached ask of the workspace service): the cache of memberships can keep a user of a
// deleted workspace "in" it for a few seconds, and a page that is still open would otherwise bring the settings of the
// deleted workspace back after its data was removed (no foreign key stops that any more).
func (s *Store) EnsureWorkspace(ctx context.Context, workspaceID string) error {
	if s.dir != nil {
		if _, err := s.dir.Info(ctx, workspaceID); err != nil {
			return err
		}
	}
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO finance_settings (workspace_id) VALUES ($1) ON CONFLICT DO NOTHING`, workspaceID); err != nil {
			return err
		}
		// the system categories are shared by every workspace: there is nothing to copy
		return nil
	})
}

// Currency returns the default currency of the workspace.
func (s *Store) Currency(ctx context.Context, workspaceID string) (string, error) {
	var c string
	err := s.pool.QueryRow(ctx, `SELECT currency FROM finance_settings WHERE workspace_id = $1`, workspaceID).Scan(&c)
	if errors.Is(err, pgx.ErrNoRows) {
		return "VND", nil
	}
	return c, wrapDB(err)
}

func currencyTx(ctx context.Context, tx pgx.Tx, workspaceID string) string {
	var c string
	if err := tx.QueryRow(ctx, `SELECT currency FROM finance_settings WHERE workspace_id = $1`, workspaceID).Scan(&c); err != nil {
		return "VND"
	}
	return c
}

// SetCurrency changes the default currency of the workspace (accounts keep their own).
func (s *Store) SetCurrency(ctx context.Context, workspaceID, currency string) error {
	if !ledger.Known(currency) {
		return invalid("unknown currency")
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO finance_settings (workspace_id, currency) VALUES ($1, $2)
		ON CONFLICT (workspace_id) DO UPDATE SET currency = EXCLUDED.currency`, workspaceID, currency)
	return wrapDB(err)
}

// isMember reports whether the user belongs to the workspace.
func (s *Store) isMember(ctx context.Context, workspaceID, userID string) (bool, error) {
	if s.dir == nil {
		return false, apperror.Internal("the workspace directory is not configured")
	}
	ok, _, err := s.dir.IsMember(ctx, workspaceID, userID)
	return ok, err
}

// ---- dates ----

const dateLayout = "2006-01-02"

// parseDate reads YYYY-MM-DD; empty is today (UTC).
func (s *Store) parseDate(v string) (time.Time, error) {
	if v == "" {
		t := s.now().UTC()
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), nil
	}
	t, err := time.Parse(dateLayout, v)
	if err != nil {
		return time.Time{}, invalid("dates are YYYY-MM-DD")
	}
	return t, nil
}

// DefaultTimezone is the time zone of a workspace that has not chosen one (the old global default).
const DefaultTimezone = "Asia/Ho_Chi_Minh"

// location loads a time zone by its IANA name, the default one when the name is empty or unknown.
func location(name string) *time.Location {
	if name != "" {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		}
	}
	loc, err := time.LoadLocation(DefaultTimezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// localDate is the calendar date of t in the zone, as a date (UTC midnight of that day).
func localDate(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// workspaceToday is today in the time zone of the workspace, as a date (UTC midnight). It decides whether a new
// transaction is planned and what an empty date means.
func (s *Store) workspaceToday(ctx context.Context, q querier, workspaceID string) (time.Time, error) {
	var tz string
	err := q.QueryRow(ctx, `SELECT timezone FROM finance_settings WHERE workspace_id = $1`, workspaceID).Scan(&tz)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, wrapDB(err)
	}
	return localDate(s.now(), location(tz)), nil
}

// txDate reads the date of a new transaction (empty: today of the workspace) and returns it with today.
func (s *Store) txDate(ctx context.Context, q querier, workspaceID, v string) (date, today time.Time, err error) {
	today, err = s.workspaceToday(ctx, q, workspaceID)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if v == "" {
		return today, today, nil
	}
	date, err = s.parseDate(v)
	return date, today, err
}

// Timezone returns the time zone of the workspace.
func (s *Store) Timezone(ctx context.Context, workspaceID string) (string, error) {
	var tz string
	err := s.pool.QueryRow(ctx, `SELECT timezone FROM finance_settings WHERE workspace_id = $1`, workspaceID).Scan(&tz)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultTimezone, nil
	}
	return tz, wrapDB(err)
}

// SetTimezone changes the time zone of the workspace (an IANA name).
func (s *Store) SetTimezone(ctx context.Context, workspaceID, tz string) error {
	if _, err := time.LoadLocation(tz); err != nil || tz == "Local" || tz == "" {
		return invalid("unknown time zone")
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO finance_settings (workspace_id, timezone) VALUES ($1, $2)
		ON CONFLICT (workspace_id) DO UPDATE SET timezone = EXCLUDED.timezone`, workspaceID, tz)
	return wrapDB(err)
}

// monthStart reads YYYY-MM or YYYY-MM-DD and returns the first day of the month.
func monthStart(v string) (time.Time, error) {
	for _, layout := range []string{"2006-01", dateLayout} {
		if t, err := time.Parse(layout, v); err == nil {
			return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC), nil
		}
	}
	return time.Time{}, invalid("a month is YYYY-MM")
}

func (s *Store) currentMonth() time.Time {
	t := s.now().UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func formatDate(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(dateLayout)
}

func apperrorDenied(msg string) *apperror.Error { return apperror.PermissionDenied(msg) }

// graceExpired reports whether the row was voided longer ago than UndoGrace, by the clock of the database (the one that
// stamped voided_at), so a skew between the service and the database cannot extend or shorten the grace period.
func graceExpired(ctx context.Context, tx pgx.Tx, table, id string) (bool, error) {
	var expired bool
	err := tx.QueryRow(ctx, `SELECT voided_at < now() - make_interval(secs => $2) FROM `+table+` WHERE id = $1::uuid`, id, UndoGrace.Seconds()).Scan(&expired)
	return expired, err
}
