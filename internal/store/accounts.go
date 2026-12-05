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
	"google.golang.org/protobuf/proto"
)

func hashReq[T proto.Message](m T, clear func(T)) []byte {
	c := proto.Clone(m).(T)
	clear(c)
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	return Hash(b)
}

// ListAccounts lists the accounts the caller can access, with balances computed from the ledger and the totals per
// currency: assets, and what is owed on the cards.
func (s *Store) ListAccounts(ctx context.Context, a Actor, req *financev1.ListAccountsRequest) (*financev1.ListAccountsResponse, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+acctCols+`, `+accessCols()+`, `+netCreditSQL("a")+`, `+openingSQL("a")+`, `+savingsAllocatedSQL("a")+`
		FROM finance_accounts a WHERE a.workspace_id = $1 ORDER BY a.class, a.created_at, a.id`, a.WorkspaceID, a.UserID, a.Manager())
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	out := &financev1.ListAccountsResponse{}
	assets, liabs := map[string]int64{}, map[string]int64{}
	for rows.Next() {
		r, err := scanAcct(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		if !r.CanView || (r.effectiveArchived() && req.GetIncludeArchived() == 0) {
			continue
		}
		out.Accounts = append(out.Accounts, r.proto())
		if !r.effectiveArchived() {
			if r.Class == "liability" && r.balance() >= 0 {
				liabs[r.Currency] += r.balance()
			} else if r.Class == "liability" {
				// a card paid beyond its debt is money the bank owes the owner: a credit balance, counted as an asset
				assets[r.Currency] += -r.balance()
			} else {
				assets[r.Currency] += r.balance()
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	out.Assets, out.Liabilities = moneyList(assets), moneyList(liabs)
	return out, nil
}

// GetAccount returns one account.
func (s *Store) GetAccount(ctx context.Context, a Actor, req *financev1.GetAccountRequest) (*financev1.GetAccountResponse, error) {
	var out *financev1.GetAccountResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadAccount(ctx, tx, a, req.GetAccountId(), false)
		if err != nil {
			return err
		}
		out = &financev1.GetAccountResponse{Account: r.proto()}
		return nil
	})
	return out, err
}

// CreateAccount creates an account and posts its opening balance (not an income) in the same transaction.
func (s *Store) CreateAccount(ctx context.Context, a Actor, req *financev1.CreateAccountRequest) (*financev1.CreateAccountResponse, error) {
	name := strings.TrimSpace(req.GetName())
	if name == "" || utf8.RuneCountInString(name) > 100 {
		return nil, invalid("the name must have 1 to 100 characters")
	}
	typ := accountTypeName(req.GetType())
	if typ == "" {
		return nil, invalid("choose the type of the account")
	}
	class := "asset"
	if typ == "credit_card" {
		class = "liability"
	}
	if req.GetOpeningBalanceMinor() < 0 {
		return nil, invalid("the opening balance cannot be negative (a card: the amount owed)")
	}
	if req.GetCreditLimitMinor() < 0 || (req.GetCreditLimitMinor() > 0 && typ != "credit_card") {
		return nil, invalid("a credit limit belongs to a credit card")
	}
	dueDay, err := paymentDue(typ, req.GetPaymentDueDay())
	if err != nil {
		return nil, err
	}
	stmtDay, stmtOffset, err := statementRule(typ, req.GetStatementDay(), req.GetStatementOffsetDays(), dueDay)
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
		return nil, apperrorDenied("only an owner or an admin creates a shared account")
	}
	// the day the account starts to be used: its opening entry is dated with it (no date: the moment of creation, as before)
	var openedOn *time.Time
	openingDate := s.now().UTC()
	if v := req.GetOpenedOn(); v != "" {
		d, err := s.parseDate(v)
		if err != nil {
			return nil, err
		}
		if _, today, err := s.txDate(ctx, s.pool, a.WorkspaceID, ""); err != nil {
			return nil, err
		} else if d.After(today) {
			return nil, invalid("the start date cannot be in the future").WithReason(ReasonStartDateFuture)
		}
		openedOn, openingDate = &d, d
	}
	hash := hashReq(req, func(r *financev1.CreateAccountRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "CreateAccount", hash, func(tx pgx.Tx) (Result, error) {
		cur := req.GetCurrency()
		if cur == "" {
			cur = currencyTx(ctx, tx, a.WorkspaceID)
		}
		if !ledger.Known(cur) {
			return nil, invalid("unknown currency")
		}
		for _, g := range req.GetGrants() {
			if g.GetUserId() == a.UserID {
				return nil, invalid("you own the account already")
			}
			if ok, err := s.isMember(ctx, a.WorkspaceID, g.GetUserId()); err != nil {
				return nil, err
			} else if !ok {
				return nil, invalid("a member you share the account with is not in the workspace")
			}
		}
		var limit any
		if typ == "credit_card" {
			limit = req.GetCreditLimitMinor()
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_accounts (workspace_id, name, type, class, currency, credit_limit_minor, visibility,
			owner_user_id, include_in_overview, created_by, opened_on, payment_due_day, payment_due_next_business_day, statement_day, statement_offset_days)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $8, $10, $11, $12, $13, $14) RETURNING id::text`,
			a.WorkspaceID, name, typ, class, cur, limit, vis, a.UserID, req.GetIncludeInOverview() && vis != "shared", openedOn, dueDay, req.GetPaymentDueNextBusinessDay() && dueDay != nil, stmtDay, stmtOffset).Scan(&id); err != nil {
			return nil, err
		}
		if vis == "restricted" {
			if err := writeGrants(ctx, tx, id, a.UserID, req.GetGrants()); err != nil {
				return nil, err
			}
		}
		acc := acct{ID: id, Name: name, Class: class, Currency: cur}
		if req.GetOpeningBalanceMinor() > 0 {
			if _, err := post(ctx, tx, a, acc, ledger.EvOpening, req.GetOpeningBalanceMinor(), openingDate, link{}, ""); err != nil {
				return nil, err
			}
		}
		if err := useSubject(ctx, tx, a, "account", id); err != nil {
			return nil, err
		}
		return Result{"account": id}, nil
	})
	if err != nil {
		return nil, err
	}
	got, err := s.GetAccount(ctx, a, &financev1.GetAccountRequest{AccountId: res["account"]})
	if err != nil {
		return nil, err
	}
	return &financev1.CreateAccountResponse{Account: got.Account, Replayed: replayed}, nil
}

func writeGrants(ctx context.Context, tx pgx.Tx, accountID, grantedBy string, grants []*financev1.AccessGrant) error {
	if _, err := tx.Exec(ctx, `DELETE FROM finance_account_access WHERE account_id = $1::uuid`, accountID); err != nil {
		return err
	}
	for _, g := range grants {
		lvl := "view"
		if g.GetLevel() == financev1.AccessLevel_ACCESS_LEVEL_WRITE {
			lvl = "write"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO finance_account_access (account_id, user_id, level, granted_by) VALUES ($1::uuid, $2::uuid, $3, $4::uuid)
			ON CONFLICT (account_id, user_id) DO UPDATE SET level = EXCLUDED.level`, accountID, g.GetUserId(), lvl, grantedBy); err != nil {
			return err
		}
	}
	return nil
}

// paymentDue checks the payment due day of a new or changed account: 1..31 on a credit card, 0 (none) anywhere. It returns the
// value to store (nil: none).
func paymentDue(typ string, day int32) (any, error) {
	if day == 0 {
		return nil, nil
	}
	if day < 0 || day > 31 {
		return nil, invalid("the payment due day is a day of the month, 1 to 31")
	}
	if typ != "credit_card" {
		return nil, invalid("a payment due day belongs to a credit card")
	}
	return int16(day), nil
}

// statementRule checks the statement day of a new or changed card: none (0), or 1..31 with an offset of -7..7 days, and only on a
// card that has a payment due day. It returns the day to store (nil: none) and the offset (0 without a day).
func statementRule(typ string, day, offset int32, dueDay any) (any, int16, error) {
	if day == 0 {
		return nil, 0, nil
	}
	if day < 0 || day > 31 {
		return nil, 0, invalid("the statement day is a day of the month, 1 to 31")
	}
	if offset < -7 || offset > 7 {
		return nil, 0, invalid("the statement can close at most 7 days earlier or later than its day")
	}
	if typ != "credit_card" {
		return nil, 0, invalid("a statement day belongs to a credit card")
	}
	if dueDay == nil {
		return nil, 0, invalid("a statement day needs the payment due day of the card")
	}
	return int16(day), int16(offset), nil
}

// UpdateAccount changes the name, the credit limit and the type. A type of the same class is a label. A change between a
// credit card and an asset flips the side the account is posted on, so it needs an unused account: its opening balance is
// posted again on the new side.
func (s *Store) UpdateAccount(ctx context.Context, a Actor, req *financev1.UpdateAccountRequest) (*financev1.UpdateAccountResponse, error) {
	name := strings.TrimSpace(req.GetName())
	if name == "" || utf8.RuneCountInString(name) > 100 {
		return nil, invalid("the name must have 1 to 100 characters")
	}
	if req.GetCreditLimitMinor() < 0 {
		return nil, invalid("the credit limit cannot be negative")
	}
	newType := ""
	if req.GetType() != financev1.AccountType_ACCOUNT_TYPE_UNSPECIFIED {
		if newType = accountTypeName(req.GetType()); newType == "" {
			return nil, invalid("choose the type of the account")
		}
	}
	var out *financev1.UpdateAccountResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadAccount(ctx, tx, a, req.GetAccountId(), true)
		if err != nil {
			return err
		}
		if !r.CanManage {
			return apperrorDenied("you cannot edit this account")
		}
		if r.Version != req.GetExpectedVersion() {
			return stale(r.Version)
		}
		typ := r.Type
		if newType != "" {
			typ = newType
		}
		class := "asset"
		if typ == "credit_card" {
			class = "liability"
		}
		var limit any
		if typ == "credit_card" {
			limit = req.GetCreditLimitMinor()
		}
		if class != r.Class {
			if err := s.reclassify(ctx, tx, a, r, class); err != nil {
				return err
			}
		}
		// the payment due day: absent keeps it, 0 clears it, and it stays on a card only
		day, nextBD := r.DueDay, r.DueNextBD
		if req.PaymentDueDay != nil {
			day = int(req.GetPaymentDueDay())
		}
		if req.PaymentDueNextBusinessDay != nil {
			nextBD = req.GetPaymentDueNextBusinessDay()
		}
		if typ != "credit_card" {
			if req.PaymentDueDay != nil && day != 0 {
				return invalid("a payment due day belongs to a credit card")
			}
			day, nextBD = 0, false
		}
		dueDay, err := paymentDue(typ, int32(day))
		if err != nil {
			return err
		}
		if dueDay == nil {
			nextBD = false
		}
		// the statement day: absent keeps it, 0 clears it; it goes with the payment due day (without one there is no statement)
		stmt, off := r.StmtDay, r.StmtOffset
		if req.StatementDay != nil {
			stmt = int(req.GetStatementDay())
		}
		if req.StatementOffsetDays != nil {
			off = int(req.GetStatementOffsetDays())
		}
		if dueDay == nil || typ != "credit_card" {
			stmt, off = 0, 0
		}
		stmtDay, stmtOffset, err := statementRule(typ, int32(stmt), int32(off), dueDay)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_accounts SET name = $2, type = $3, class = $4, credit_limit_minor = $5, payment_due_day = $6,
			payment_due_next_business_day = $7, statement_day = $8, statement_offset_days = $9, version = version + 1 WHERE id = $1::uuid`,
			r.ID, name, typ, class, limit, dueDay, nextBD, stmtDay, stmtOffset); err != nil {
			return err
		}
		got, err := loadAccount(ctx, tx, a, r.ID, false)
		if err != nil {
			return err
		}
		out = &financev1.UpdateAccountResponse{Account: got.proto()}
		return nil
	})
	return out, err
}

// reclassify moves an unused account to the other class: its opening balance entry is deleted and posted again, with
// the same amount and date, on the side of the new class. The caller updates the row of the account.
func (s *Store) reclassify(ctx context.Context, tx pgx.Tx, a Actor, r acct, class string) error {
	if unused, err := accountUnused(ctx, tx, r.ID); err != nil {
		return err
	} else if !unused {
		return precondition("type_class_change", "a credit card and another type cannot be exchanged once the account is used")
	}
	var amount int64
	var date time.Time
	err := tx.QueryRow(ctx, `SELECT amount_minor, occurred_on FROM finance_ledger_entries WHERE account_id = $1::uuid AND entry_type = 'opening_balance'`, r.ID).Scan(&amount, &date)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := dropOpening(ctx, tx, r.ID); err != nil {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // no opening balance: nothing to post again
	}
	r.Class = class
	_, err = post(ctx, tx, a, r, ledger.EvOpening, amount, date, link{}, "")
	return err
}

// dropOpening deletes the opening balance entry of an unused account: the one deletion of the ledger the trigger lets
// through, in this transaction only (V65).
func dropOpening(ctx context.Context, tx pgx.Tx, id string) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('finance.account_unused', 'on', true)`); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM finance_ledger_entries WHERE account_id = $1::uuid AND entry_type = 'opening_balance'`, id)
	return err
}

// accountUnused reports whether nothing happened on the account except its opening balance: no other ledger entry (and
// the opening one not reversed), no transaction, debt, payment, savings contribution or installment plan.
func accountUnused(ctx context.Context, tx pgx.Tx, id string) (bool, error) {
	var used bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM finance_ledger_entries e WHERE e.account_id = $1::uuid
			AND (e.entry_type <> 'opening_balance' OR e.reverses_entry_id IS NOT NULL
				OR EXISTS (SELECT 1 FROM finance_ledger_entries r WHERE r.reverses_entry_id = e.id)))
		OR EXISTS (SELECT 1 FROM finance_transactions WHERE account_id = $1::uuid OR from_account_id = $1::uuid OR to_account_id = $1::uuid OR fee_account_id = $1::uuid)
		OR EXISTS (SELECT 1 FROM finance_debts WHERE account_id = $1::uuid)
		OR EXISTS (SELECT 1 FROM finance_debt_payments WHERE account_id = $1::uuid)
		OR EXISTS (SELECT 1 FROM finance_savings_entries WHERE account_id = $1::uuid)`, id).Scan(&used); err != nil {
		return false, err
	}
	if used {
		return false, nil
	}
	has, err := accountHasPlans(ctx, tx, id, false)
	return !has, err
}

// SetAccountAccess sets the visibility, the include-in-overview switch and the grants of an account.
func (s *Store) SetAccountAccess(ctx context.Context, a Actor, req *financev1.SetAccountAccessRequest) (*financev1.SetAccountAccessResponse, error) {
	vis := visibilityName(req.GetVisibility())
	if vis == "" {
		return nil, invalid("choose shared, private or restricted")
	}
	if !a.Family() && vis != "private" {
		return nil, precondition("personal_workspace", "a personal workspace has no one to share an account with")
	}
	var out *financev1.SetAccountAccessResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadAccount(ctx, tx, a, req.GetAccountId(), true)
		if err != nil {
			return err
		}
		if !r.CanManage {
			return apperrorDenied("you cannot change who uses this account")
		}
		if r.Version != req.GetExpectedVersion() {
			return stale(r.Version)
		}
		// Sharing with everybody is a choice of an admin or the owner of the workspace.
		if vis == "shared" && r.Visibility != "shared" && !a.Manager() {
			return apperrorDenied("only an owner or an admin shares an account with everybody")
		}
		for _, g := range req.GetGrants() {
			if g.GetUserId() == r.OwnerID {
				return invalid("the owner of the account has access already")
			}
			if ok, err := s.isMember(ctx, a.WorkspaceID, g.GetUserId()); err != nil {
				return err
			} else if !ok {
				return invalid("a member you share the account with is not in the workspace")
			}
		}
		// only a restricted account has grants: private is the owner alone, shared is everybody
		grants := req.GetGrants()
		if vis != "restricted" {
			grants = nil
		}
		if err := writeGrants(ctx, tx, r.ID, a.UserID, grants); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_accounts SET visibility = $2, include_in_overview = $3, version = version + 1 WHERE id = $1::uuid`,
			r.ID, vis, req.GetIncludeInOverview() && vis != "shared"); err != nil {
			return err
		}
		got, err := loadAccount(ctx, tx, a, r.ID, false)
		if err != nil {
			return err
		}
		out = &financev1.SetAccountAccessResponse{Account: got.proto()}
		return nil
	})
	return out, err
}

// ListAccountAccess lists who may use an account (for those who manage it).
func (s *Store) ListAccountAccess(ctx context.Context, a Actor, req *financev1.ListAccountAccessRequest) (*financev1.ListAccountAccessResponse, error) {
	var out *financev1.ListAccountAccessResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadAccount(ctx, tx, a, req.GetAccountId(), false)
		if err != nil {
			return err
		}
		if !r.CanManage {
			return apperrorDenied("you cannot see who uses this account")
		}
		out = &financev1.ListAccountAccessResponse{Visibility: visibilityEnum(r.Visibility), IncludeInOverview: r.IncludeOverview}
		rows, err := tx.Query(ctx, `SELECT g.user_id::text, g.level FROM finance_account_access g
			WHERE g.account_id = $2::uuid AND g.user_id = ANY(@members)
			AND EXISTS (SELECT 1 FROM finance_accounts a WHERE a.id = g.account_id AND a.workspace_id = $1) ORDER BY g.user_id`, a.WorkspaceID, r.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var uid, lvl string
			if err := rows.Scan(&uid, &lvl); err != nil {
				return err
			}
			l := financev1.AccessLevel_ACCESS_LEVEL_VIEW
			if lvl == "write" {
				l = financev1.AccessLevel_ACCESS_LEVEL_WRITE
			}
			out.Grants = append(out.Grants, &financev1.AccessGrant{UserId: uid, Level: l})
		}
		return rows.Err()
	})
	return out, err
}

// AdjustAccountBalance posts an adjustment so that the account reads the real balance. The reason is required, a
// difference of zero is refused, and nothing already posted is edited.
func (s *Store) AdjustAccountBalance(ctx context.Context, a Actor, req *financev1.AdjustAccountBalanceRequest) (*financev1.AdjustAccountBalanceResponse, error) {
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" || utf8.RuneCountInString(reason) > 200 {
		return nil, invalid("the reason is required (1 to 200 characters)")
	}
	date, err := s.parseDate(req.GetOccurredOn())
	if err != nil {
		return nil, err
	}
	hash := hashReq(req, func(r *financev1.AdjustAccountBalanceRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "AdjustAccountBalance", hash, func(tx pgx.Tx) (Result, error) {
		r, err := loadAccount(ctx, tx, a, req.GetAccountId(), true)
		if err != nil {
			return nil, err
		}
		if err := r.requireWritable(); err != nil {
			return nil, err
		}
		if r.Class == "liability" && req.GetRealBalanceMinor() < 0 {
			return nil, invalid("the amount owed cannot be negative")
		}
		diff := req.GetRealBalanceMinor() - r.balance()
		if diff == 0 {
			return nil, invalid("the balance is already that amount")
		}
		ev, amount := ledger.EvAdjustRaise, diff
		if diff < 0 {
			ev, amount = ledger.EvAdjustLower, -diff
		}
		id, err := post(ctx, tx, a, r, ev, amount, date, link{}, reason)
		if err != nil {
			return nil, err
		}
		if err := useSubject(ctx, tx, a, "account", r.ID); err != nil {
			return nil, err
		}
		return Result{"account": r.ID, "entry": id}, nil
	})
	if err != nil {
		return nil, err
	}
	var out *financev1.AdjustAccountBalanceResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadAccount(ctx, tx, a, res["account"], false)
		if err != nil {
			return err
		}
		e, err := entryByID(ctx, tx, res["entry"])
		if err != nil {
			return err
		}
		out = &financev1.AdjustAccountBalanceResponse{Account: r.proto(), Entry: e, Replayed: replayed}
		return nil
	})
	return out, err
}

// ArchiveAccount archives an account with a zero balance: its history stays, it leaves every picker. Idempotent by state.
func (s *Store) ArchiveAccount(ctx context.Context, a Actor, req *financev1.ArchiveAccountRequest) (*financev1.ArchiveAccountResponse, error) {
	var out *financev1.ArchiveAccountResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadAccount(ctx, tx, a, req.GetAccountId(), true)
		if err != nil {
			return err
		}
		if !r.CanManage {
			return apperrorDenied("you cannot archive this account")
		}
		if r.Archived {
			out = &financev1.ArchiveAccountResponse{Account: r.proto(), AlreadyApplied: true}
			return nil
		}
		if r.Allocated > 0 {
			return precondition(ReasonHasAllocation, "savings goals hold money on this account: withdraw the savings first")
		}
		if r.balance() != 0 {
			return precondition(ReasonBalanceNotZero, "transfer the remaining balance first")
		}
		if has, err := accountHasPlans(ctx, tx, r.ID, true); err != nil {
			return err
		} else if has {
			return precondition(ReasonHasInstallment, "the account has installment plans: settle or cancel them first")
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM finance_debts d WHERE d.account_id = $1::uuid AND d.voided_at IS NULL
			AND d.principal_minor + COALESCE((SELECT sum(delta_minor) FROM finance_debt_adjustments x WHERE x.debt_id = d.id), 0)
			  - COALESCE((SELECT sum(p.principal_minor) FROM finance_debt_payments p WHERE p.debt_id = d.id AND p.voided_at IS NULL), 0) > 0`, r.ID).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return precondition(ReasonAccountInUse, "the account has open debts")
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_accounts SET archived_at = now(), version = version + 1 WHERE id = $1::uuid`, r.ID); err != nil {
			return err
		}
		got, err := loadAccount(ctx, tx, a, r.ID, false)
		if err != nil {
			return err
		}
		out = &financev1.ArchiveAccountResponse{Account: got.proto()}
		return nil
	})
	return out, err
}

// RestoreAccount restores an archived account. Idempotent by state.
func (s *Store) RestoreAccount(ctx context.Context, a Actor, req *financev1.RestoreAccountRequest) (*financev1.RestoreAccountResponse, error) {
	var out *financev1.RestoreAccountResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadAccount(ctx, tx, a, req.GetAccountId(), true)
		if err != nil {
			return err
		}
		if !r.CanManage {
			return apperrorDenied("you cannot restore this account")
		}
		if !r.Archived {
			out = &financev1.RestoreAccountResponse{Account: r.proto(), AlreadyApplied: true}
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_accounts SET archived_at = NULL, version = version + 1 WHERE id = $1::uuid`, r.ID); err != nil {
			return err
		}
		got, err := loadAccount(ctx, tx, a, r.ID, false)
		if err != nil {
			return err
		}
		out = &financev1.RestoreAccountResponse{Account: got.proto()}
		return nil
	})
	return out, err
}

// DeleteAccount deletes an account with nothing on it but its opening balance, which goes with it; any other account is
// archived instead.
func (s *Store) DeleteAccount(ctx context.Context, a Actor, req *financev1.DeleteAccountRequest) (*financev1.DeleteAccountResponse, error) {
	err := s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadAccount(ctx, tx, a, req.GetAccountId(), true)
		if err != nil {
			return err
		}
		if !r.CanManage {
			return apperrorDenied("you cannot delete this account")
		}
		if unused, err := accountUnused(ctx, tx, r.ID); err != nil {
			return err
		} else if !unused {
			return precondition(ReasonAccountInUse, "the account has history: archive it instead")
		}
		if err := dropOpening(ctx, tx, r.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM finance_user_usage WHERE workspace_id = $1 AND kind = 'account' AND subject_id = $2::uuid`, a.WorkspaceID, r.ID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM finance_accounts WHERE id = $1::uuid`, r.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &financev1.DeleteAccountResponse{}, nil
}

// accountHasPlans reports whether a plan stands on the account: as its card or as the account its merchant charges.
func accountHasPlans(ctx context.Context, tx pgx.Tx, id string, activeOnly bool) (bool, error) {
	var has bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM finance_installment_plans WHERE (account_id = $1::uuid OR charge_account_id = $1::uuid
		OR fee_transaction_id IN (SELECT id FROM finance_transactions WHERE account_id = $1::uuid)) AND ($2 = false OR status = 'active'))`, id, activeOnly).Scan(&has)
	return has, err
}

// GetAccountSummary returns the income, expense, net, transfers and adjustments of an account in a month. Transfers are
// never income or expense; a reversal nets out the entry it reverses.
func (s *Store) GetAccountSummary(ctx context.Context, a Actor, req *financev1.GetAccountSummaryRequest) (*financev1.GetAccountSummaryResponse, error) {
	m, err := monthStart(req.GetMonth())
	if err != nil {
		return nil, err
	}
	var out *financev1.GetAccountSummaryResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadAccount(ctx, tx, a, req.GetAccountId(), false)
		if err != nil {
			return err
		}
		var income, expense, refund, tin, tout, adj int64
		err = tx.QueryRow(ctx, `SELECT
			COALESCE(sum(CASE WHEN entry_type = 'income' THEN CASE WHEN direction = 'credit' THEN amount_minor ELSE -amount_minor END END), 0),
			COALESCE(sum(CASE WHEN entry_type = 'expense' THEN CASE WHEN direction = 'debit' THEN amount_minor ELSE -amount_minor END END), 0),
			COALESCE(sum(CASE WHEN entry_type = 'refund' THEN CASE WHEN direction = 'credit' THEN amount_minor ELSE -amount_minor END END), 0),
			COALESCE(sum(CASE WHEN entry_type = 'transfer_in' THEN CASE WHEN direction = 'credit' THEN amount_minor ELSE -amount_minor END END), 0),
			COALESCE(sum(CASE WHEN entry_type = 'transfer_out' THEN CASE WHEN direction = 'debit' THEN amount_minor ELSE -amount_minor END END), 0),
			COALESCE(sum(CASE WHEN entry_type = 'adjustment' THEN CASE WHEN direction = 'credit' THEN amount_minor ELSE -amount_minor END END), 0)
			FROM finance_ledger_entries WHERE account_id = $1::uuid AND occurred_on >= $2 AND occurred_on < $3`,
			r.ID, m, m.AddDate(0, 1, 0)).Scan(&income, &expense, &refund, &tin, &tout, &adj)
		if err != nil {
			return err
		}
		expense -= refund // a refund is a negative expense, never income
		out = &financev1.GetAccountSummaryResponse{Account: r.proto(), IncomeMinor: income, ExpenseMinor: expense,
			NetMinor: income - expense, TransfersInMinor: tin, TransfersOutMinor: tout, AdjustmentsMinor: adj}
		return nil
	})
	return out, err
}

func entryByID(ctx context.Context, tx pgx.Tx, id string) (*financev1.LedgerEntry, error) {
	rows, err := tx.Query(ctx, entrySelect+` WHERE e.id = $1::uuid`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list, err := scanEntries(rows)
	if err != nil || len(list) == 0 {
		return nil, notFound("entry")
	}
	return list[0], nil
}

const entrySelect = `SELECT e.id::text, e.account_id::text, e.entry_type, e.direction, e.amount_minor, e.currency, e.occurred_on,
	COALESCE(e.transaction_id::text, ''), COALESCE(e.debt_id::text, ''), COALESCE(e.reverses_entry_id::text, ''), e.reason,
	EXISTS (SELECT 1 FROM finance_ledger_entries r WHERE r.reverses_entry_id = e.id), e.posted_by::text, e.posted_at
	FROM finance_ledger_entries e`

// ListAccountEntries lists the ledger history of one account, newest first. Entries that were reversed and the
// reversals themselves are hidden unless include_voided.
func (s *Store) ListAccountEntries(ctx context.Context, a Actor, req *financev1.ListAccountEntriesRequest) (*financev1.ListAccountEntriesResponse, error) {
	size, err := pagination.Size(req.GetPageSize())
	if err != nil {
		return nil, invalid(err.Error())
	}
	var out *financev1.ListAccountEntriesResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadAccount(ctx, tx, a, req.GetAccountId(), false)
		if err != nil {
			return err
		}
		q := entrySelect + ` WHERE e.account_id = $1::uuid`
		args := []any{r.ID}
		if req.GetIncludeVoided() == 0 {
			q += ` AND e.reverses_entry_id IS NULL AND NOT EXISTS (SELECT 1 FROM finance_ledger_entries x WHERE x.reverses_entry_id = e.id)`
		}
		if tok := req.GetPageToken(); tok != "" {
			p, err := pagination.Decode(tok, 3)
			if err != nil {
				return invalid("bad page token")
			}
			q += ` AND (e.occurred_on, e.posted_at, e.id) < ($2::date, ` + microsToTime("$3") + `, $4::uuid)`
			args = append(args, p[0], p[1], p[2])
		}
		q += ` ORDER BY e.occurred_on DESC, e.posted_at DESC, e.id DESC LIMIT ` + itoa(size+1)
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		list, err := scanEntries(rows)
		if err != nil {
			return err
		}
		out = &financev1.ListAccountEntriesResponse{}
		if len(list) > size {
			list = list[:size]
			last := list[len(list)-1]
			out.NextPageToken = pagination.Encode(last.GetOccurredOn(), micros(last.GetPostedAt().AsTime()), last.GetId())
		}
		out.Entries = list
		return nil
	})
	return out, err
}
