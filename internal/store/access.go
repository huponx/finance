package store

import (
	"context"
	"fmt"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// Query parameter convention of every query that touches accounts: $1 = workspace id, $2 = user id, $3 = the user is
// the owner or an admin of the workspace.

// ownerActiveSQL: the owner of a non-shared account still belongs to the workspace. A member who left takes the
// access to their private accounts with them: the accounts are then treated as archived and hidden. The members are
// the @members of the query (members.go): the query must have the workspace as its first argument.
func ownerActiveSQL(a string) string {
	return fmt.Sprintf(`(%[1]s.visibility = 'shared' OR COALESCE(%[1]s.owner_user_id = ANY(@members), false))`, a)
}

// canViewSQL: shared, or owned by the caller, or granted to the caller. Being the owner or an admin of the
// workspace opens nothing private.
func canViewSQL(a string) string { return canViewFor(a, "$2") }

// canViewFor is canViewSQL for the user the SQL expression names (a member of a query, not only the caller $2).
func canViewFor(a, user string) string {
	return fmt.Sprintf(`(%[1]s.visibility = 'shared' OR %[1]s.owner_user_id = %[2]s OR EXISTS
		(SELECT 1 FROM finance_account_access g WHERE g.account_id = %[1]s.id AND g.user_id = %[2]s))`, a, user)
}

func canWriteSQL(a string) string {
	return fmt.Sprintf(`(%[1]s.visibility = 'shared' OR %[1]s.owner_user_id = $2 OR EXISTS
		(SELECT 1 FROM finance_account_access g WHERE g.account_id = %[1]s.id AND g.user_id = $2 AND g.level = 'write'))`, a)
}

// canManageSQL: the owner of the account; the owner or an admin of the workspace for a shared account, and for a
// restricted one whose owner left.
func canManageSQL(a string) string {
	return fmt.Sprintf(`(%[1]s.owner_user_id = $2 OR (%[1]s.visibility = 'shared' AND $3::bool)
		OR (%[1]s.visibility = 'restricted' AND $3::bool AND NOT %[2]s))`, a, ownerActiveSQL(a))
}

// overviewSQL is the family overview scope: the shared accounts and the private or restricted ones whose owner opted
// in. A personal workspace has one member, so every account of it is in scope.
func overviewSQL(a string, family bool) string {
	if !family {
		return "TRUE"
	}
	return fmt.Sprintf(`(%[1]s.visibility = 'shared' OR (%[1]s.include_in_overview AND %[2]s))`, a, ownerActiveSQL(a))
}

// netCreditSQL is credits - debits of the entries of the account (asset balance; a card owes the negative of it).
func netCreditSQL(a string) string {
	return fmt.Sprintf(`COALESCE((SELECT sum(CASE WHEN e.direction = 'credit' THEN e.amount_minor ELSE -e.amount_minor END)
		FROM finance_ledger_entries e WHERE e.account_id = %s.id), 0)::bigint`, a)
}

type acct struct {
	ID, Name, Type, Class, Currency, Visibility, OwnerID string
	CreditLimit                                          int64
	IncludeOverview, Archived, OwnerActive               bool
	Version                                              int64
	CanView, CanWrite, CanManage                         bool
	NetCredit, Opening                                   int64
	// DueDay is the payment due day of a card (0 = none); DueNextBD moves a due date on a day off to the next working day.
	DueDay    int
	DueNextBD bool
	// StmtDay is the day the statement of a card closes (0 = none) and StmtOffset how many days the bank closes it earlier (-) or later (+).
	StmtDay, StmtOffset int
	// Allocated is what the savings goals claim on the account (an asset only; see savings.go).
	Allocated int64
}

// Archived in effect: archived, or its owner left and it is not shared.
func (a acct) effectiveArchived() bool { return a.Archived || !a.OwnerActive }

const acctCols = `a.id::text, a.name, a.type, a.class, a.currency, COALESCE(a.credit_limit_minor, 0), a.visibility,
	COALESCE(a.owner_user_id::text, ''), a.include_in_overview, a.archived_at IS NOT NULL, a.version,
	COALESCE(a.payment_due_day, 0), a.payment_due_next_business_day, COALESCE(a.statement_day, 0), a.statement_offset_days`

func accessCols() string {
	return ownerActiveSQL("a") + `, ` + canViewSQL("a") + `, ` + canWriteSQL("a") + `, ` + canManageSQL("a")
}

func openingSQL(a string) string {
	return fmt.Sprintf(`COALESCE((SELECT e.amount_minor FROM finance_ledger_entries e WHERE e.account_id = %s.id
		AND e.entry_type = 'opening_balance' LIMIT 1), 0)::bigint`, a)
}

// savingsAllocatedSQL is what the savings goals hold on the account: contributions - withdrawals - uses (see allocSQL).
func savingsAllocatedSQL(a string) string {
	return fmt.Sprintf(`COALESCE((SELECT sum(`+allocSQL+`)
		FROM finance_savings_entries x WHERE x.account_id = %s.id), 0)::bigint`, a)
}

func scanAcct(row pgx.Row) (acct, error) {
	var r acct
	err := row.Scan(&r.ID, &r.Name, &r.Type, &r.Class, &r.Currency, &r.CreditLimit, &r.Visibility, &r.OwnerID, &r.IncludeOverview,
		&r.Archived, &r.Version, &r.DueDay, &r.DueNextBD, &r.StmtDay, &r.StmtOffset, &r.OwnerActive, &r.CanView, &r.CanWrite, &r.CanManage, &r.NetCredit, &r.Opening, &r.Allocated)
	return r, err
}

// loadAccount reads one account of the workspace as the caller; NotFound when the caller cannot view it. With lock the
// row is locked FOR UPDATE (accounts are locked in id order by the callers that lock several).
func loadAccount(ctx context.Context, tx pgx.Tx, a Actor, id string, lock bool) (acct, error) {
	// Lock in a statement of its own and read the balance in the next one: the balance is a sum over other rows, and under
	// READ COMMITTED a sum in the statement that waited for the lock would still be the one of the old snapshot.
	if lock {
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM finance_accounts WHERE workspace_id = $1 AND id::text = $2 FOR UPDATE`, a.WorkspaceID, id).Scan(&locked); err != nil {
			return acct{}, notFoundOr(err, "account")
		}
	}
	q := `SELECT ` + acctCols + `, ` + accessCols() + `, ` + netCreditSQL("a") + `, ` + openingSQL("a") + `, ` + savingsAllocatedSQL("a") + `
		FROM finance_accounts a WHERE a.workspace_id = $1 AND a.id::text = $4`
	r, err := scanAcct(tx.QueryRow(ctx, q, a.WorkspaceID, a.UserID, a.Manager(), id))
	if err != nil {
		return acct{}, notFoundOr(err, "account")
	}
	if !r.CanView {
		return acct{}, notFound("account")
	}
	return r, nil
}

// loadAccountsLocked locks several accounts in id order (no deadlock between concurrent transfers) and returns them by id.
func loadAccountsLocked(ctx context.Context, tx pgx.Tx, a Actor, ids ...string) (map[string]acct, error) {
	uniq := map[string]bool{}
	var list []string
	for _, id := range ids {
		if id != "" && !uniq[id] {
			uniq[id] = true
			list = append(list, id)
		}
	}
	// sort ascending
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j] < list[j-1]; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
	out := map[string]acct{}
	for _, id := range list {
		r, err := loadAccount(ctx, tx, a, id, true)
		if err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, nil
}

func notFoundOr(err error, what string) error {
	if err == pgx.ErrNoRows {
		return notFound(what)
	}
	return err
}

func (r acct) balance() int64 {
	if r.Class == "liability" {
		return -r.NetCredit
	}
	return r.NetCredit
}

func (r acct) proto() *financev1.Account {
	acc := &financev1.Account{
		Id: r.ID, Name: r.Name, Type: accountTypeEnum(r.Type), Liability: r.Class == "liability", Currency: r.Currency,
		BalanceMinor: r.balance(), OpeningBalanceMinor: r.Opening, CreditLimitMinor: r.CreditLimit,
		Visibility: visibilityEnum(r.Visibility), IncludeInOverview: r.IncludeOverview, OwnerUserId: r.OwnerID,
		Archived: r.effectiveArchived(), CanWrite: r.CanWrite && !r.effectiveArchived(), CanManage: r.CanManage, Version: r.Version,
	}
	if r.Class == "asset" {
		// a claim of the goals on the balance: it changes no balance. A negative available balance is an underfunded goal.
		acc.AllocatedMinor, acc.AvailableMinor = r.Allocated, r.balance()-r.Allocated
	} else {
		acc.PaymentDueDay, acc.PaymentDueNextBusinessDay = int32(r.DueDay), r.DueNextBD
		acc.StatementDay, acc.StatementOffsetDays = int32(r.StmtDay), int32(r.StmtOffset)
	}
	return acc
}

// requireWritable checks the caller may post to the account and that it is active.
func (r acct) requireWritable() error {
	if !r.CanWrite {
		return apperrorDenied("you have no write access to the account " + r.Name)
	}
	if r.effectiveArchived() {
		return precondition(ReasonArchived, "the account "+r.Name+" is archived")
	}
	return nil
}

func accountTypeEnum(t string) financev1.AccountType {
	switch t {
	case "cash":
		return financev1.AccountType_ACCOUNT_TYPE_CASH
	case "bank":
		return financev1.AccountType_ACCOUNT_TYPE_BANK
	case "ewallet":
		return financev1.AccountType_ACCOUNT_TYPE_EWALLET
	case "savings":
		return financev1.AccountType_ACCOUNT_TYPE_SAVINGS
	case "other":
		return financev1.AccountType_ACCOUNT_TYPE_OTHER
	case "credit_card":
		return financev1.AccountType_ACCOUNT_TYPE_CREDIT_CARD
	}
	return financev1.AccountType_ACCOUNT_TYPE_UNSPECIFIED
}

func accountTypeName(t financev1.AccountType) string {
	switch t {
	case financev1.AccountType_ACCOUNT_TYPE_CASH:
		return "cash"
	case financev1.AccountType_ACCOUNT_TYPE_BANK:
		return "bank"
	case financev1.AccountType_ACCOUNT_TYPE_EWALLET:
		return "ewallet"
	case financev1.AccountType_ACCOUNT_TYPE_SAVINGS:
		return "savings"
	case financev1.AccountType_ACCOUNT_TYPE_OTHER:
		return "other"
	case financev1.AccountType_ACCOUNT_TYPE_CREDIT_CARD:
		return "credit_card"
	}
	return ""
}

func visibilityEnum(v string) financev1.AccountVisibility {
	switch v {
	case "shared":
		return financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED
	case "private":
		return financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE
	case "restricted":
		return financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED
	}
	return financev1.AccountVisibility_ACCOUNT_VISIBILITY_UNSPECIFIED
}

func visibilityName(v financev1.AccountVisibility) string {
	switch v {
	case financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED:
		return "shared"
	case financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE:
		return "private"
	case financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED:
		return "restricted"
	}
	return ""
}
