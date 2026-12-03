package store

import (
	"context"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/huponx/finance/internal/ledger"
	"github.com/huponx/gocommon/pagination"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// txRow is a row of finance_transactions.
type txRow struct {
	ID, Type, Currency, Note, PaidBy, CreatedBy                string
	Amount, Fee, Version                                       int64
	Date                                                       time.Time
	AccountID, FromID, ToID, FeeAccountID, RefundOf, PaymentID string
	VoidedAt                                                   *time.Time
	CreatedAt                                                  time.Time
	Status                                                     string
	CompletedAt                                                *time.Time
}

// The statuses of finance_transactions: a planned transaction is stored with no ledger entries.
const (
	statusPosted  = "posted"
	statusPlanned = "planned"
)

// planned reports whether the transaction is planned.
func (r txRow) planned() bool { return r.Status == statusPlanned }

const txRowCols = `t.id::text, t.type, t.amount_minor, t.currency, t.occurred_on, t.note, t.paid_by::text, t.created_by::text,
	COALESCE(t.account_id::text, ''), COALESCE(t.from_account_id::text, ''), COALESCE(t.to_account_id::text, ''), t.fee_minor,
	COALESCE(t.fee_account_id::text, ''), COALESCE(t.refund_of_transaction_id::text, ''), COALESCE(t.debt_payment_id::text, ''),
	t.version, t.voided_at, t.created_at, t.status, t.completed_at`

func scanTxRow(row pgx.Row, extra ...any) (txRow, error) {
	var r txRow
	dst := []any{&r.ID, &r.Type, &r.Amount, &r.Currency, &r.Date, &r.Note, &r.PaidBy, &r.CreatedBy, &r.AccountID, &r.FromID, &r.ToID, &r.Fee,
		&r.FeeAccountID, &r.RefundOf, &r.PaymentID, &r.Version, &r.VoidedAt, &r.CreatedAt, &r.Status, &r.CompletedAt}
	err := row.Scan(append(dst, extra...)...)
	return r, err
}

func loadTxRow(ctx context.Context, tx pgx.Tx, workspaceID, id string, lock bool) (txRow, error) {
	q := `SELECT ` + txRowCols + ` FROM finance_transactions t WHERE t.workspace_id = $1 AND t.id::text = $2`
	if lock {
		q += ` FOR UPDATE`
	}
	r, err := scanTxRow(tx.QueryRow(ctx, q, workspaceID, id))
	if err != nil {
		return txRow{}, notFoundOr(err, "transaction")
	}
	return r, nil
}

func typeName(t financev1.TransactionType) string {
	switch t {
	case financev1.TransactionType_TRANSACTION_TYPE_INCOME:
		return "income"
	case financev1.TransactionType_TRANSACTION_TYPE_EXPENSE:
		return "expense"
	case financev1.TransactionType_TRANSACTION_TYPE_TRANSFER:
		return "transfer"
	case financev1.TransactionType_TRANSACTION_TYPE_REFUND:
		return "refund"
	}
	return ""
}

func typeEnum(t string) financev1.TransactionType {
	switch t {
	case "income":
		return financev1.TransactionType_TRANSACTION_TYPE_INCOME
	case "expense":
		return financev1.TransactionType_TRANSACTION_TYPE_EXPENSE
	case "transfer":
		return financev1.TransactionType_TRANSACTION_TYPE_TRANSFER
	case "refund":
		return financev1.TransactionType_TRANSACTION_TYPE_REFUND
	}
	return financev1.TransactionType_TRANSACTION_TYPE_UNSPECIFIED
}

func statusEnum(s string) financev1.TransactionStatus {
	switch s {
	case statusPosted:
		return financev1.TransactionStatus_TRANSACTION_STATUS_POSTED
	case statusPlanned:
		return financev1.TransactionStatus_TRANSACTION_STATUS_PLANNED
	}
	return financev1.TransactionStatus_TRANSACTION_STATUS_UNSPECIFIED
}

func statusName(s financev1.TransactionStatus) string {
	switch s {
	case financev1.TransactionStatus_TRANSACTION_STATUS_POSTED:
		return statusPosted
	case financev1.TransactionStatus_TRANSACTION_STATUS_PLANNED:
		return statusPlanned
	}
	return ""
}

// ---- splits ----

type splitRow struct {
	CategoryID string
	Amount     int64
	Note       string
}

// resolveSplits validates the splits of a transaction of the given amount: one to MaxSplits, each above zero, a category
// once, adding up exactly to the amount, every category of the workspace, of the kind, and (for a new split) not
// archived. One split without an amount takes the whole amount.
func resolveSplits(ctx context.Context, tx pgx.Tx, workspaceID string, in []*financev1.Split, total int64, kind string, mustBeActive bool) ([]splitRow, error) {
	if len(in) == 0 {
		return nil, invalid("choose at least one category")
	}
	if len(in) > MaxSplits {
		return nil, invalid("a transaction has at most 20 categories")
	}
	out := make([]splitRow, 0, len(in))
	seen := map[string]bool{}
	var sum int64
	for _, sp := range in {
		amount := sp.GetAmountMinor()
		if len(in) == 1 && amount == 0 {
			amount = total
		}
		if amount <= 0 {
			return nil, invalid("the amount of a category must be above zero")
		}
		if sp.GetCategoryId() == "" {
			return nil, invalid("a category is required")
		}
		if seen[sp.GetCategoryId()] {
			return nil, invalid("a category can appear once")
		}
		seen[sp.GetCategoryId()] = true
		if utf8.RuneCountInString(sp.GetNote()) > 200 {
			return nil, invalid("a category note has at most 200 characters")
		}
		sum += amount
		out = append(out, splitRow{CategoryID: sp.GetCategoryId(), Amount: amount, Note: sp.GetNote()})
	}
	if sum != total {
		return nil, invalid("the categories must add up to the amount").WithReason(ReasonSplitsMismatch)
	}
	for _, sr := range out {
		c, err := loadCategory(ctx, tx, workspaceID, sr.CategoryID, false)
		if err != nil {
			return nil, invalid("a category does not exist")
		}
		if kindName(c.Kind) != kind {
			return nil, invalid("the category " + c.Name + " is not an " + kind + " category")
		}
		if mustBeActive && c.Archived {
			return nil, precondition(ReasonArchived, "the category "+c.Name+" is archived")
		}
	}
	return out, nil
}

func insertSplits(ctx context.Context, tx pgx.Tx, workspaceID, txID, txType string, splits []splitRow) error {
	for _, sp := range splits {
		if _, err := tx.Exec(ctx, `INSERT INTO finance_transaction_splits (transaction_id, workspace_id, transaction_type, category_id, amount_minor, note)
			VALUES ($1::uuid, $2, $3, $4::uuid, $5, $6)`, txID, workspaceID, txType, sp.CategoryID, sp.Amount, sp.Note); err != nil {
			return err
		}
	}
	return nil
}

func loadSplits(ctx context.Context, q querier, ids []string) (map[string][]*financev1.Split, error) {
	out := map[string][]*financev1.Split{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT transaction_id::text, category_id::text, amount_minor, note FROM finance_transaction_splits
		WHERE transaction_id = ANY($1::uuid[]) ORDER BY amount_minor DESC, category_id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var sp financev1.Split
		if err := rows.Scan(&id, &sp.CategoryId, &sp.AmountMinor, &sp.Note); err != nil {
			return nil, err
		}
		out[id] = append(out[id], &sp)
	}
	return out, rows.Err()
}

func items2payments(n int, id func(int) string) []string {
	var out []string
	for i := 0; i < n; i++ {
		if p := id(i); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// loadPaymentCounterparties returns the counterparty of the debt of each debt payment.
func loadPaymentCounterparties(ctx context.Context, q querier, paymentIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(paymentIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT p.id::text, d.counterparty FROM finance_debt_payments p JOIN finance_debts d ON d.id = p.debt_id AND d.workspace_id = p.workspace_id
		WHERE p.id = ANY($1::uuid[])`, paymentIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

func splitsOf(rows []splitRow) []*financev1.Split {
	out := make([]*financev1.Split, 0, len(rows))
	for _, r := range rows {
		out = append(out, &financev1.Split{CategoryId: r.CategoryID, AmountMinor: r.Amount, Note: r.Note})
	}
	return out
}

func sameSplits(a []splitRow, b []*financev1.Split) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]splitRow{}
	for _, r := range a {
		m[r.CategoryID] = r
	}
	for _, sp := range b {
		r, ok := m[sp.GetCategoryId()]
		if !ok || r.Amount != sp.GetAmountMinor() {
			return false
		}
	}
	return true
}

// ---- reading ----

const txVisibleSQL = `LEFT JOIN finance_accounts af ON af.id = t.account_id
	LEFT JOIN finance_accounts ff ON ff.id = t.from_account_id
	LEFT JOIN finance_accounts ft ON ft.id = t.to_account_id`

// txSelect lists the transactions the caller can see: those of an account the caller can view, and a transfer of which
// the caller sees at least one side (the other side is masked). Parameters: $1 workspace, $2 user.
func txSelect() string {
	return `SELECT ` + txRowCols + `,
		COALESCE(` + canViewSQL("ff") + `, false), COALESCE(` + canViewSQL("ft") + `, false),
		COALESCE((SELECT sum(r.amount_minor) FROM finance_transactions r WHERE r.refund_of_transaction_id = t.id AND r.voided_at IS NULL), 0)::bigint
		FROM finance_transactions t ` + txVisibleSQL + `
		WHERE t.workspace_id = $1 AND (
			(af.id IS NOT NULL AND ` + canViewSQL("af") + `)
			OR (t.type = 'transfer' AND (COALESCE(` + canViewSQL("ff") + `, false) OR COALESCE(` + canViewSQL("ft") + `, false))))`
}

func txProto(r txRow, splits []*financev1.Split, canFrom, canTo bool, refunded int64) *financev1.Transaction {
	t := &financev1.Transaction{
		Id: r.ID, Type: typeEnum(r.Type), AmountMinor: r.Amount, Currency: r.Currency, OccurredOn: formatDate(r.Date), Note: r.Note, PaidBy: r.PaidBy,
		CreatedBy: r.CreatedBy, AccountId: r.AccountID, FeeMinor: r.Fee, FeeAccountId: r.FeeAccountID, RefundOfTransactionId: r.RefundOf,
		RefundedMinor: refunded, Splits: splits, Voided: r.VoidedAt != nil, CreatedAt: timestamppb.New(r.CreatedAt), Version: r.Version,
		DebtPaymentId: r.PaymentID,
	}
	t.Status = statusEnum(r.Status)
	if r.VoidedAt != nil {
		t.VoidedAt = timestamppb.New(*r.VoidedAt)
	}
	if r.CompletedAt != nil {
		t.CompletedAt = timestamppb.New(*r.CompletedAt)
	}
	if r.Type == "transfer" {
		if canFrom {
			t.FromAccountId = r.FromID
		} else {
			t.MaskedFrom = true
		}
		if canTo {
			t.ToAccountId = r.ToID
		} else {
			t.MaskedTo = true
		}
		if !canFrom {
			t.FeeAccountId = ""
		}
	}
	return t
}

func scanTxs(ctx context.Context, q querier, rows pgx.Rows) ([]*financev1.Transaction, error) {
	type item struct {
		r              txRow
		canFrom, canTo bool
		refunded       int64
	}
	var items []item
	for rows.Next() {
		var it item
		r, err := scanTxRow(rows, &it.canFrom, &it.canTo, &it.refunded)
		if err != nil {
			rows.Close()
			return nil, err
		}
		it.r = r
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.r.ID
	}
	splits, err := loadSplits(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	counterparties, err := loadPaymentCounterparties(ctx, q, items2payments(len(items), func(i int) string { return items[i].r.PaymentID }))
	if err != nil {
		return nil, err
	}
	out := make([]*financev1.Transaction, 0, len(items))
	for _, it := range items {
		t := txProto(it.r, splits[it.r.ID], it.canFrom, it.canTo, it.refunded)
		t.DebtCounterparty = counterparties[it.r.PaymentID]
		out = append(out, t)
	}
	if err := attachSources(ctx, q, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) getTx(ctx context.Context, q querier, a Actor, id string) (*financev1.Transaction, error) {
	rows, err := q.Query(ctx, txSelect()+` AND t.id::text = $3`, a.WorkspaceID, a.UserID, id)
	if err != nil {
		return nil, err
	}
	list, err := scanTxs(ctx, q, rows)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, notFound("transaction")
	}
	if err := s.attachTxUses(ctx, q, a, list); err != nil {
		return nil, err
	}
	return list[0], nil
}

// GetTransaction returns one transaction the caller can see.
func (s *Store) GetTransaction(ctx context.Context, a Actor, req *financev1.GetTransactionRequest) (*financev1.GetTransactionResponse, error) {
	t, err := s.getTx(ctx, s.pool, a, req.GetTransactionId())
	if err != nil {
		return nil, wrapDB(err)
	}
	return &financev1.GetTransactionResponse{Transaction: t}, nil
}

// ListTransactions lists the transactions the caller can see, newest first (the planned ones: nearest due date first).
func (s *Store) ListTransactions(ctx context.Context, a Actor, req *financev1.ListTransactionsRequest) (*financev1.ListTransactionsResponse, error) {
	size, err := pagination.Size(req.GetPageSize())
	if err != nil {
		return nil, invalid(err.Error())
	}
	q := txSelect()
	args := []any{a.WorkspaceID, a.UserID}
	add := func(v any) string {
		args = append(args, v)
		return "$" + itoa(len(args))
	}
	switch {
	case req.GetMonth() != "":
		m, err := monthStart(req.GetMonth())
		if err != nil {
			return nil, err
		}
		q += ` AND t.occurred_on >= ` + add(m) + ` AND t.occurred_on < ` + add(m.AddDate(0, 1, 0))
	default:
		if req.GetFrom() != "" {
			d, err := s.parseDate(req.GetFrom())
			if err != nil {
				return nil, err
			}
			q += ` AND t.occurred_on >= ` + add(d)
		}
		if req.GetTo() != "" {
			d, err := s.parseDate(req.GetTo())
			if err != nil {
				return nil, err
			}
			q += ` AND t.occurred_on <= ` + add(d)
		}
	}
	if tn := typeName(req.GetType()); tn != "" {
		q += ` AND t.type = ` + add(tn)
	}
	if req.GetAccountId() != "" {
		p := add(req.GetAccountId())
		q += ` AND (t.account_id::text = ` + p + ` OR t.from_account_id::text = ` + p + ` OR t.to_account_id::text = ` + p + `)`
	}
	if sn := statusName(req.GetStatus()); sn != "" {
		q += ` AND t.status = ` + add(sn)
	}
	if req.GetCategoryId() != "" {
		q += ` AND EXISTS (SELECT 1 FROM finance_transaction_splits s WHERE s.transaction_id = t.id AND s.category_id::text = ` + add(req.GetCategoryId()) + `)`
	}
	if req.GetMemberId() != "" {
		q += ` AND t.paid_by::text = ` + add(req.GetMemberId())
	}
	if text := strings.TrimSpace(req.GetQuery()); text != "" {
		q += ` AND t.note ILIKE ` + add("%"+escapeLike(text)+"%")
	}
	if req.GetIncludeVoided() == 0 {
		q += ` AND t.voided_at IS NULL`
	}
	// the planned ones are listed by the nearest due date first, everything else newest first
	planned := req.GetStatus() == financev1.TransactionStatus_TRANSACTION_STATUS_PLANNED
	cmp := "<"
	if planned {
		cmp = ">"
	}
	if tok := req.GetPageToken(); tok != "" {
		p, err := pagination.Decode(tok, 3)
		if err != nil {
			return nil, invalid("bad page token")
		}
		q += ` AND (t.occurred_on, t.created_at, t.id) ` + cmp + ` (` + add(p[0]) + `::date, ` + microsToTime(add(p[1])) + `, ` + add(p[2]) + `::uuid)`
	}
	// a day has no time: within it the one entered last is first (the id only breaks a tie)
	if planned {
		q += ` ORDER BY t.occurred_on, t.created_at, t.id LIMIT ` + itoa(size+1)
	} else {
		q += ` ORDER BY t.occurred_on DESC, t.created_at DESC, t.id DESC LIMIT ` + itoa(size+1)
	}
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, wrapDB(err)
	}
	list, err := scanTxs(ctx, s.pool, rows)
	if err != nil {
		return nil, wrapDB(err)
	}
	if err := s.attachTxUses(ctx, s.pool, a, list); err != nil {
		return nil, wrapDB(err)
	}
	out := &financev1.ListTransactionsResponse{}
	if len(list) > size {
		list = list[:size]
		last := list[len(list)-1]
		out.NextPageToken = pagination.Encode(last.GetOccurredOn(), micros(last.GetCreatedAt().AsTime()), last.GetId())
	}
	out.Transactions = list
	return out, nil
}

// micros is a time as whole microseconds, the precision of a timestamptz, so a page token compares exactly.
func micros(t time.Time) string { return strconv.FormatInt(t.UnixMicro(), 10) }

// microsToTime is the SQL that turns the placeholder of a `micros` back into a timestamptz.
func microsToTime(placeholder string) string {
	return `(TIMESTAMPTZ 'epoch' + ` + placeholder + `::bigint * INTERVAL '1 microsecond')`
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// ---- writing ----

func (s *Store) resolvePayer(ctx context.Context, tx pgx.Tx, a Actor, paidBy string) (string, error) {
	if paidBy == "" || paidBy == a.UserID {
		return a.UserID, nil
	}
	ok, err := isMember(ctx, tx, a.WorkspaceID, paidBy)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", invalid("the payer is not a member of the workspace")
	}
	return paidBy, nil
}

func cleanNote(note string) (string, error) {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > 500 {
		return "", invalid("the note has at most 500 characters")
	}
	return note, nil
}

// postTxEntries writes the ledger entries of a transaction: the posting matrix decides every side. A transfer is two
// entries (and the entry of its fee) written together.
func postTxEntries(ctx context.Context, tx pgx.Tx, a Actor, r txRow, accts map[string]acct) error {
	l := link{TransactionID: r.ID}
	switch r.Type {
	case "income":
		_, err := post(ctx, tx, a, accts[r.AccountID], ledger.EvIncome, r.Amount, r.Date, l, "")
		return err
	case "expense":
		_, err := post(ctx, tx, a, accts[r.AccountID], ledger.EvExpense, r.Amount, r.Date, l, "")
		return err
	case "refund":
		_, err := post(ctx, tx, a, accts[r.AccountID], ledger.EvRefund, r.Amount, r.Date, l, "")
		return err
	case "transfer":
		if _, err := post(ctx, tx, a, accts[r.FromID], ledger.EvTransferOut, r.Amount, r.Date, l, ""); err != nil {
			return err
		}
		if _, err := post(ctx, tx, a, accts[r.ToID], ledger.EvTransferIn, r.Amount, r.Date, l, ""); err != nil {
			return err
		}
		if r.Fee > 0 {
			if _, err := post(ctx, tx, a, accts[r.FeeAccountID], ledger.EvExpense, r.Fee, r.Date, l, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// CreateTransaction records an income or an expense with its splits; the whole write, the ledger entry included, is one
// database transaction and happens once per idempotency key.
func (s *Store) CreateTransaction(ctx context.Context, a Actor, req *financev1.CreateTransactionRequest) (*financev1.CreateTransactionResponse, error) {
	typ := typeName(req.GetType())
	if typ != "income" && typ != "expense" {
		return nil, invalid("a transaction is an income or an expense")
	}
	if req.GetAmountMinor() <= 0 {
		return nil, invalid("the amount must be above zero")
	}
	date, today, err := s.txDate(ctx, s.pool, a.WorkspaceID, req.GetOccurredOn())
	if err != nil {
		return nil, err
	}
	status := statusFor(date, today)
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	if su := req.GetSavingsUse(); su != nil && (typ != "expense" || status != statusPosted) {
		return nil, invalid("only an expense that is not planned uses the money of a goal")
	}
	if err := validSource(req.GetSource()); err != nil {
		return nil, err
	}
	if req.GetSource() != nil && (status != statusPosted || req.GetSavingsUse() != nil) {
		return nil, invalid("a transaction with a source is posted and uses no savings goal")
	}
	hash := hashReq(req, func(r *financev1.CreateTransactionRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "CreateTransaction", hash, func(tx pgx.Tx) (Result, error) {
		// a goal is locked before any account, like every savings write
		var goal goalRow
		if su := req.GetSavingsUse(); su != nil {
			var err error
			if goal, err = s.lockGoalFor(ctx, tx, a, su); err != nil {
				return nil, err
			}
		}
		acc, err := loadAccount(ctx, tx, a, req.GetAccountId(), true)
		if err != nil {
			return nil, err
		}
		if err := acc.requireWritable(); err != nil {
			return nil, err
		}
		ev := ledger.EvExpense
		if typ == "income" {
			ev = ledger.EvIncome
		}
		if _, _, err := ledger.Side(ledger.Class(acc.Class), ev); err != nil {
			return nil, invalid("a credit card takes purchases, not income: record a transfer to repay it")
		}
		payer, err := s.resolvePayer(ctx, tx, a, req.GetPaidBy())
		if err != nil {
			return nil, err
		}
		splits, err := resolveSplits(ctx, tx, a.WorkspaceID, req.GetSplits(), req.GetAmountMinor(), typ, true)
		if err != nil {
			return nil, err
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_transactions (workspace_id, type, amount_minor, currency, occurred_on, note, paid_by, created_by, account_id, status)
			VALUES ($1, $2, $3, $4, $5, $6, $7::uuid, $8::uuid, $9::uuid, $10) RETURNING id::text`,
			a.WorkspaceID, typ, req.GetAmountMinor(), acc.Currency, date, note, payer, a.UserID, acc.ID, status).Scan(&id); err != nil {
			return nil, err
		}
		if err := insertSplits(ctx, tx, a.WorkspaceID, id, typ, splits); err != nil {
			return nil, err
		}
		if err := insertSource(ctx, tx, a.WorkspaceID, id, a.UserID, req.GetSource()); err != nil {
			return nil, err
		}
		if status == statusPlanned {
			// planned: no ledger entries until it is completed
			return Result{"transaction": id}, nil
		}
		row := txRow{ID: id, Type: typ, Amount: req.GetAmountMinor(), Date: date, AccountID: acc.ID}
		if err := postTxEntries(ctx, tx, a, row, map[string]acct{acc.ID: acc}); err != nil {
			return nil, err
		}
		if err := s.recordUsage(ctx, tx, a, payer, []string{acc.ID}, splits); err != nil {
			return nil, err
		}
		if su := req.GetSavingsUse(); su != nil {
			if err := s.applyUseInput(ctx, tx, a, goal, su, txSource(id)); err != nil {
				return nil, err
			}
		}
		return Result{"transaction": id}, nil
	})
	if err != nil {
		return nil, err
	}
	t, err := s.getTx(ctx, s.pool, a, res["transaction"])
	if err != nil {
		return nil, wrapDB(err)
	}
	return &financev1.CreateTransactionResponse{Transaction: t, Replayed: replayed}, nil
}

func (s *Store) recordUsage(ctx context.Context, tx pgx.Tx, a Actor, payer string, accountIDs []string, splits []splitRow) error {
	for _, id := range accountIDs {
		if err := useSubject(ctx, tx, a, "account", id); err != nil {
			return err
		}
	}
	for _, sp := range splits {
		if err := useSubject(ctx, tx, a, "category", sp.CategoryID); err != nil {
			return err
		}
	}
	return useSubject(ctx, tx, a, "payer", payer)
}

// statusFor is planned for a date after today of the workspace, posted otherwise.
func statusFor(date, today time.Time) string {
	if date.After(today) {
		return statusPlanned
	}
	return statusPosted
}

// mayChange reports whether the caller may edit, void or undo a transaction: the creator, or an owner or an admin.
func mayChange(a Actor, r txRow) bool { return r.CreatedBy == a.UserID || a.Manager() }

func accountIDsOf(r txRow) []string {
	ids := []string{r.AccountID, r.FromID, r.ToID, r.FeeAccountID}
	var out []string
	for _, id := range ids {
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

// lockWritable locks the accounts of a transaction (in id order) and checks the caller may write on all of them.
func lockWritable(ctx context.Context, tx pgx.Tx, a Actor, ids ...string) (map[string]acct, error) {
	accts, err := loadAccountsLocked(ctx, tx, a, ids...)
	if err != nil {
		return nil, err
	}
	for _, acc := range accts {
		if err := acc.requireWritable(); err != nil {
			return nil, err
		}
	}
	return accts, nil
}

func hasRefunds(ctx context.Context, tx pgx.Tx, id string) (bool, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM finance_transactions WHERE refund_of_transaction_id = $1::uuid AND voided_at IS NULL`, id).Scan(&n)
	return n > 0, err
}

// UpdateTransaction changes an income or an expense. A change of the amount, the date or the account reverses the old
// entries and posts new ones; a change of the note, the payer or the categories posts nothing. expected_version guards
// against a stale or repeated update.
func (s *Store) UpdateTransaction(ctx context.Context, a Actor, req *financev1.UpdateTransactionRequest) (*financev1.UpdateTransactionResponse, error) {
	if req.GetAmountMinor() <= 0 {
		return nil, invalid("the amount must be above zero")
	}
	date, err := s.parseDate(req.GetOccurredOn())
	if err != nil {
		return nil, err
	}
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadTxRow(ctx, tx, a.WorkspaceID, req.GetTransactionId(), true)
		if err != nil {
			return err
		}
		if _, err := s.getTx(ctx, tx, a, r.ID); err != nil {
			return err
		}
		if r.Version != req.GetExpectedVersion() {
			return stale(r.Version)
		}
		if r.VoidedAt != nil {
			return precondition("voided", "the transaction is voided: undo it first")
		}
		if r.Type != "income" && r.Type != "expense" {
			return precondition("wrong_kind", "this kind of transaction has its own edit")
		}
		if r.PaymentID != "" {
			return precondition(ReasonLinkedTransaction, "this is the interest or fee of a debt payment: change the payment")
		}
		if !mayChange(a, r) {
			return apperrorDenied("only its creator, an owner or an admin edits a transaction")
		}
		newAccount := req.GetAccountId()
		if newAccount == "" {
			newAccount = r.AccountID
		}
		if newAccount != r.AccountID || req.GetAmountMinor() != r.Amount {
			if err := guardUsesTx(ctx, tx, txSource(r.ID)); err != nil {
				return err
			}
		}
		accts, err := lockWritable(ctx, tx, a, r.AccountID, newAccount)
		if err != nil {
			return err
		}
		na := accts[newAccount]
		if na.Currency != r.Currency {
			return precondition(ReasonCurrencyMismatch, "the account has another currency")
		}
		if r.Type == "income" && ledger.Class(na.Class) != ledger.Asset {
			return invalid("a credit card takes purchases, not income")
		}
		payer, err := s.resolvePayer(ctx, tx, a, req.GetPaidBy())
		if err != nil {
			return err
		}
		if err := s.checkPlannedDate(ctx, tx, a, r, date); err != nil {
			return err
		}
		// a planned transaction has no entries to change
		money := !r.planned() && (newAccount != r.AccountID || req.GetAmountMinor() != r.Amount || !date.Equal(r.Date))
		if money {
			if err := guardInstallmentTx(ctx, tx, r, 0, ""); err != nil {
				return err
			}
			if err := guardSourceTx(ctx, tx, r.ID); err != nil {
				return err
			}
		}
		splits, err := resolveSplits(ctx, tx, a.WorkspaceID, req.GetSplits(), req.GetAmountMinor(), r.Type, false)
		if err != nil {
			return err
		}
		old, err := loadSplits(ctx, tx, []string{r.ID})
		if err != nil {
			return err
		}
		changedSplits := !sameSplits(splits, old[r.ID])
		if r.Type == "expense" && (money || changedSplits) {
			if refunded, err := hasRefunds(ctx, tx, r.ID); err != nil {
				return err
			} else if refunded {
				return precondition(ReasonHasRefunds, "the purchase has refunds: void them first")
			}
		}
		// a category archived since is kept; a newly chosen one must be active
		for _, sp := range splits {
			prev := false
			for _, o := range old[r.ID] {
				if o.GetCategoryId() == sp.CategoryID {
					prev = true
				}
			}
			if !prev {
				if _, err := resolveSplits(ctx, tx, a.WorkspaceID, []*financev1.Split{{CategoryId: sp.CategoryID, AmountMinor: sp.Amount}}, sp.Amount, r.Type, true); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM finance_transaction_splits WHERE transaction_id = $1::uuid`, r.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_transactions SET amount_minor = $2, occurred_on = $3, note = $4, paid_by = $5::uuid, account_id = $6::uuid,
			version = version + 1, updated_at = now(),
			due_notified_at = CASE WHEN occurred_on <> $3 THEN NULL ELSE due_notified_at END,
			overdue_notified_at = CASE WHEN occurred_on <> $3 THEN NULL ELSE overdue_notified_at END WHERE id = $1::uuid`, r.ID, req.GetAmountMinor(), date, note, payer, newAccount); err != nil {
			return err
		}
		if err := insertSplits(ctx, tx, a.WorkspaceID, r.ID, r.Type, splits); err != nil {
			return err
		}
		if money {
			if _, err := reverseLinked(ctx, tx, a, "transaction_id", r.ID); err != nil {
				return err
			}
			nr := r
			nr.Amount, nr.Date, nr.AccountID = req.GetAmountMinor(), date, newAccount
			if err := postTxEntries(ctx, tx, a, nr, accts); err != nil {
				return err
			}
		}
		return s.recordUsage(ctx, tx, a, payer, []string{newAccount}, splits)
	})
	if err != nil {
		return nil, err
	}
	t, err := s.getTx(ctx, s.pool, a, req.GetTransactionId())
	if err != nil {
		return nil, wrapDB(err)
	}
	return &financev1.UpdateTransactionResponse{Transaction: t}, nil
}

// checkPlannedDate refuses to move a posted transaction to a future date: it would post to the ledger ahead of its day.
// Delete it and create a planned one instead. A planned transaction may take any date.
func (s *Store) checkPlannedDate(ctx context.Context, tx pgx.Tx, a Actor, r txRow, date time.Time) error {
	if r.planned() || date.Equal(r.Date) {
		return nil
	}
	today, err := s.workspaceToday(ctx, tx, a.WorkspaceID)
	if err != nil {
		return err
	}
	if date.After(today) {
		return invalid("a posted transaction cannot be dated in the future: delete it and plan a new one")
	}
	return nil
}

// voidTx voids a transaction (reversal entries, voided_at). Idempotent by state: it reports whether it was already void.
func (s *Store) voidTx(ctx context.Context, a Actor, id string, wantTransfer bool) (*financev1.Transaction, bool, error) {
	var already bool
	err := s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadTxRow(ctx, tx, a.WorkspaceID, id, true)
		if err != nil {
			return err
		}
		if _, err := s.getTx(ctx, tx, a, r.ID); err != nil {
			return err
		}
		if (r.Type == "transfer") != wantTransfer {
			return precondition("wrong_kind", "use the call of this kind of transaction")
		}
		if r.VoidedAt != nil {
			already = true
			return nil
		}
		if r.PaymentID != "" {
			return precondition(ReasonLinkedTransaction, "this is the interest or fee of a debt payment: void the payment")
		}
		if !mayChange(a, r) {
			return apperrorDenied("only its creator, an owner or an admin removes a transaction")
		}
		if err := guardInstallmentTx(ctx, tx, r, 0, ""); err != nil {
			return err
		}
		if _, err := lockWritable(ctx, tx, a, accountIDsOf(r)...); err != nil {
			return err
		}
		if r.Type == "expense" {
			if refunded, err := hasRefunds(ctx, tx, r.ID); err != nil {
				return err
			} else if refunded {
				return precondition(ReasonHasRefunds, "the purchase has refunds: void them first")
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_transactions SET voided_at = now(), version = version + 1, updated_at = now() WHERE id = $1::uuid`, r.ID); err != nil {
			return err
		}
		if err := markSource(ctx, tx, a.WorkspaceID, r.ID, a.UserID, false); err != nil {
			return err
		}
		if err := s.releaseUsesTx(ctx, tx, a, txSource(r.ID)); err != nil {
			return err
		}
		if r.planned() {
			return nil // no entries to reverse
		}
		_, err = reverseLinked(ctx, tx, a, "transaction_id", r.ID)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	t, err := s.getTx(ctx, s.pool, a, id)
	return t, already, wrapDB(err)
}

// undoTx reposts a voided transaction inside the grace period, if everything it needs is still valid.
func (s *Store) undoTx(ctx context.Context, a Actor, id string, wantTransfer bool) (*financev1.Transaction, bool, error) {
	var already bool
	err := s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadTxRow(ctx, tx, a.WorkspaceID, id, true)
		if err != nil {
			return err
		}
		if _, err := s.getTx(ctx, tx, a, r.ID); err != nil {
			return err
		}
		if (r.Type == "transfer") != wantTransfer {
			return precondition("wrong_kind", "use the call of this kind of transaction")
		}
		if r.VoidedAt == nil {
			already = true
			return nil
		}
		if expired, err := graceExpired(ctx, tx, "finance_transactions", r.ID); err != nil {
			return err
		} else if expired {
			return precondition(ReasonUndoExpired, "it is too late to undo: record it again")
		}
		if r.PaymentID != "" {
			return precondition(ReasonLinkedTransaction, "undo the payment instead")
		}
		if !mayChange(a, r) {
			return apperrorDenied("only its creator, an owner or an admin restores a transaction")
		}
		accts, err := lockWritable(ctx, tx, a, accountIDsOf(r)...)
		if err != nil {
			return err
		}
		if r.Type == "refund" {
			if err := checkRefundRoom(ctx, tx, r.RefundOf, r.ID, r.Amount, nil); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_transactions SET voided_at = NULL, version = version + 1, updated_at = now() WHERE id = $1::uuid`, r.ID); err != nil {
			return err
		}
		if err := markSource(ctx, tx, a.WorkspaceID, r.ID, a.UserID, true); err != nil {
			return err
		}
		if r.planned() {
			return nil // it never had entries
		}
		return postTxEntries(ctx, tx, a, r, accts)
	})
	if err != nil {
		return nil, false, err
	}
	t, err := s.getTx(ctx, s.pool, a, id)
	return t, already, wrapDB(err)
}

// DeleteTransaction voids an income, an expense or a refund (idempotent by state).
func (s *Store) DeleteTransaction(ctx context.Context, a Actor, req *financev1.DeleteTransactionRequest) (*financev1.DeleteTransactionResponse, error) {
	t, already, err := s.voidTx(ctx, a, req.GetTransactionId(), false)
	if err != nil {
		return nil, err
	}
	return &financev1.DeleteTransactionResponse{Transaction: t, AlreadyApplied: already}, nil
}

// UndoDeleteTransaction reposts a voided transaction within the grace period.
func (s *Store) UndoDeleteTransaction(ctx context.Context, a Actor, req *financev1.UndoDeleteTransactionRequest) (*financev1.UndoDeleteTransactionResponse, error) {
	t, already, err := s.undoTx(ctx, a, req.GetTransactionId(), false)
	if err != nil {
		return nil, err
	}
	return &financev1.UndoDeleteTransactionResponse{Transaction: t, AlreadyApplied: already}, nil
}

// ---- refunds ----

// checkRefundRoom checks a refund of `amount` (with `splits` per category, or nil to skip the per-category check) fits
// in what is left of the purchase, not counting the refund `except` (the one being reposted).
func checkRefundRoom(ctx context.Context, tx pgx.Tx, purchaseID, except string, amount int64, splits []splitRow) error {
	var total, refunded int64
	if err := tx.QueryRow(ctx, `SELECT p.amount_minor, COALESCE((SELECT sum(r.amount_minor) FROM finance_transactions r
		WHERE r.refund_of_transaction_id = p.id AND r.voided_at IS NULL AND r.id::text <> $2), 0)::bigint
		FROM finance_transactions p WHERE p.id = $1::uuid`, purchaseID, except).Scan(&total, &refunded); err != nil {
		return err
	}
	if refunded+amount > total {
		return precondition(ReasonRefundTooLarge, "the refund is more than what is left of the purchase: "+itoa64(total-refunded)+" can still be refunded").
			WithReason(ReasonRefundTooLarge, "left", itoa64(total-refunded))
	}
	if splits == nil {
		return nil
	}
	for _, sp := range splits {
		var orig, done int64
		err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT amount_minor FROM finance_transaction_splits WHERE transaction_id = $1::uuid AND category_id::text = $2), 0)::bigint,
			COALESCE((SELECT sum(s.amount_minor) FROM finance_transaction_splits s JOIN finance_transactions r ON r.id = s.transaction_id
				WHERE r.refund_of_transaction_id = $1::uuid AND r.voided_at IS NULL AND r.id::text <> $3 AND s.category_id::text = $2), 0)::bigint`,
			purchaseID, sp.CategoryID, except).Scan(&orig, &done)
		if err != nil {
			return err
		}
		if orig == 0 {
			return invalid("a refund can only name the categories of the purchase")
		}
		if done+sp.Amount > orig {
			return precondition(ReasonRefundTooLarge, "the refund is more than what is left of that category: "+itoa64(orig-done)+" can still be refunded").
				WithReason(ReasonRefundTooLarge, "left", itoa64(orig-done))
		}
	}
	return nil
}

func itoa64(n int64) string { return itoa(int(n)) }

// CreateRefund records a refund linked to an expense. It is never an income: expense is reported net of refunds. It is
// capped by what is left of the purchase and of each of its categories.
func (s *Store) CreateRefund(ctx context.Context, a Actor, req *financev1.CreateRefundRequest) (*financev1.CreateRefundResponse, error) {
	if req.GetAmountMinor() <= 0 {
		return nil, invalid("the amount must be above zero")
	}
	date, _, err := s.txDate(ctx, s.pool, a.WorkspaceID, req.GetOccurredOn())
	if err != nil {
		return nil, err
	}
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	hash := hashReq(req, func(r *financev1.CreateRefundRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "CreateRefund", hash, func(tx pgx.Tx) (Result, error) {
		orig, err := loadTxRow(ctx, tx, a.WorkspaceID, req.GetRefundOfTransactionId(), true)
		if err != nil {
			return nil, err
		}
		if _, err := s.getTx(ctx, tx, a, orig.ID); err != nil {
			return nil, err
		}
		if orig.Type != "expense" || orig.VoidedAt != nil || orig.planned() {
			return nil, precondition("not_refundable", "only a posted expense that is not voided can be refunded")
		}
		if err := guardSourceTx(ctx, tx, orig.ID); err != nil {
			return nil, err
		}
		target := req.GetAccountId()
		if target == "" {
			target = orig.AccountID
		}
		accts, err := lockWritable(ctx, tx, a, target)
		if err != nil {
			return nil, err
		}
		acc := accts[target]
		if acc.Currency != orig.Currency {
			return nil, precondition(ReasonCurrencyMismatch, "refund to an account in "+orig.Currency)
		}
		splits, err := resolveSplits(ctx, tx, a.WorkspaceID, req.GetSplits(), req.GetAmountMinor(), "expense", false)
		if err != nil {
			return nil, err
		}
		if err := checkRefundRoom(ctx, tx, orig.ID, "", req.GetAmountMinor(), splits); err != nil {
			return nil, err
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_transactions (workspace_id, type, amount_minor, currency, occurred_on, note, paid_by, created_by, account_id, refund_of_transaction_id)
			VALUES ($1, 'refund', $2, $3, $4, $5, $6::uuid, $7::uuid, $8::uuid, $9::uuid) RETURNING id::text`,
			a.WorkspaceID, req.GetAmountMinor(), acc.Currency, date, note, orig.PaidBy, a.UserID, acc.ID, orig.ID).Scan(&id); err != nil {
			return nil, err
		}
		if err := insertSplits(ctx, tx, a.WorkspaceID, id, "refund", splits); err != nil {
			return nil, err
		}
		row := txRow{ID: id, Type: "refund", Amount: req.GetAmountMinor(), Date: date, AccountID: acc.ID}
		if err := postTxEntries(ctx, tx, a, row, accts); err != nil {
			return nil, err
		}
		return Result{"transaction": id}, nil
	})
	if err != nil {
		return nil, err
	}
	t, err := s.getTx(ctx, s.pool, a, res["transaction"])
	if err != nil {
		return nil, wrapDB(err)
	}
	return &financev1.CreateRefundResponse{Transaction: t, Replayed: replayed}, nil
}

// ListRefunds lists the refunds of one purchase.
func (s *Store) ListRefunds(ctx context.Context, a Actor, req *financev1.ListRefundsRequest) (*financev1.ListRefundsResponse, error) {
	rows, err := s.pool.Query(ctx, txSelect()+` AND t.refund_of_transaction_id::text = $3 AND t.voided_at IS NULL ORDER BY t.occurred_on, t.id`,
		a.WorkspaceID, a.UserID, req.GetTransactionId())
	if err != nil {
		return nil, wrapDB(err)
	}
	list, err := scanTxs(ctx, s.pool, rows)
	if err != nil {
		return nil, wrapDB(err)
	}
	return &financev1.ListRefundsResponse{Refunds: list}, nil
}

// ---- transfers ----

// feeSplits validates the fee of a transfer: expense categories adding up to the fee.
func feeSplits(ctx context.Context, tx pgx.Tx, workspaceID string, f *financev1.TransferFee, mustBeActive bool) ([]splitRow, error) {
	if f.GetAmountMinor() < 0 {
		return nil, invalid("the fee cannot be negative")
	}
	if f.GetAmountMinor() == 0 {
		if len(f.GetSplits()) > 0 {
			return nil, invalid("a fee of zero has no categories")
		}
		return nil, nil
	}
	in := f.GetSplits()
	if len(in) == 0 {
		// the default category of a fee
		id, _, err := categoryBySystemKey(ctx, tx, workspaceID, "expense", CatTransferFee)
		if err != nil {
			return nil, err
		}
		in = []*financev1.Split{{CategoryId: id, AmountMinor: f.GetAmountMinor()}}
	}
	return resolveSplits(ctx, tx, workspaceID, in, f.GetAmountMinor(), "expense", mustBeActive)
}

// CreateTransfer moves money between two accounts of the workspace (same currency, both writable). It is never an
// income or an expense; its fee is an expense in its own category. Both legs and the fee entry are written together.
func (s *Store) CreateTransfer(ctx context.Context, a Actor, req *financev1.CreateTransferRequest) (*financev1.CreateTransferResponse, error) {
	if req.GetAmountMinor() <= 0 {
		return nil, invalid("the amount must be above zero")
	}
	if req.GetFromAccountId() == "" || req.GetToAccountId() == "" || req.GetFromAccountId() == req.GetToAccountId() {
		return nil, invalid("choose two different accounts")
	}
	date, today, err := s.txDate(ctx, s.pool, a.WorkspaceID, req.GetOccurredOn())
	if err != nil {
		return nil, err
	}
	status := statusFor(date, today)
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	if req.GetSavingsUse() != nil && status != statusPosted {
		return nil, invalid("only a transfer that is not planned uses the money of a goal")
	}
	hash := hashReq(req, func(r *financev1.CreateTransferRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "CreateTransfer", hash, func(tx pgx.Tx) (Result, error) {
		var goal goalRow
		if su := req.GetSavingsUse(); su != nil {
			var err error
			if goal, err = s.lockGoalFor(ctx, tx, a, su); err != nil {
				return nil, err
			}
		}
		feeAcct := req.GetFee().GetAccountId()
		if feeAcct == "" {
			feeAcct = req.GetFromAccountId()
		}
		ids := []string{req.GetFromAccountId(), req.GetToAccountId()}
		if req.GetFee().GetAmountMinor() > 0 {
			ids = append(ids, feeAcct)
		}
		accts, err := lockWritable(ctx, tx, a, ids...)
		if err != nil {
			return nil, err
		}
		from, to := accts[req.GetFromAccountId()], accts[req.GetToAccountId()]
		if from.Currency != to.Currency {
			return nil, precondition(ReasonCurrencyMismatch, "a transfer needs two accounts in the same currency")
		}
		if req.GetFee().GetAmountMinor() > 0 && accts[feeAcct].Currency != from.Currency {
			return nil, precondition(ReasonCurrencyMismatch, "the fee account has another currency")
		}
		fee, err := feeSplits(ctx, tx, a.WorkspaceID, req.GetFee(), true)
		if err != nil {
			return nil, err
		}
		payer, err := s.resolvePayer(ctx, tx, a, req.GetPaidBy())
		if err != nil {
			return nil, err
		}
		var feeID any
		if req.GetFee().GetAmountMinor() > 0 {
			feeID = feeAcct
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_transactions (workspace_id, type, amount_minor, currency, occurred_on, note, paid_by, created_by,
			from_account_id, to_account_id, fee_minor, fee_account_id, status) VALUES ($1, 'transfer', $2, $3, $4, $5, $6::uuid, $7::uuid, $8::uuid, $9::uuid, $10, $11::uuid, $12) RETURNING id::text`,
			a.WorkspaceID, req.GetAmountMinor(), from.Currency, date, note, payer, a.UserID, from.ID, to.ID, req.GetFee().GetAmountMinor(), feeID, status).Scan(&id); err != nil {
			return nil, err
		}
		if err := insertSplits(ctx, tx, a.WorkspaceID, id, "transfer", fee); err != nil {
			return nil, err
		}
		if status == statusPlanned {
			return Result{"transaction": id}, nil // no entries until it is completed
		}
		row := txRow{ID: id, Type: "transfer", Amount: req.GetAmountMinor(), Date: date, FromID: from.ID, ToID: to.ID, Fee: req.GetFee().GetAmountMinor()}
		if feeID != nil {
			row.FeeAccountID = feeAcct
		}
		if err := postTxEntries(ctx, tx, a, row, accts); err != nil {
			return nil, err
		}
		if err := s.recordUsage(ctx, tx, a, payer, []string{from.ID, to.ID}, fee); err != nil {
			return nil, err
		}
		if su := req.GetSavingsUse(); su != nil {
			if err := s.applyUseInput(ctx, tx, a, goal, su, txSource(id)); err != nil {
				return nil, err
			}
		}
		return Result{"transaction": id}, nil
	})
	if err != nil {
		return nil, err
	}
	t, err := s.getTx(ctx, s.pool, a, res["transaction"])
	if err != nil {
		return nil, wrapDB(err)
	}
	return &financev1.CreateTransferResponse{Transaction: t, Replayed: replayed}, nil
}

// UpdateTransfer changes a transfer. A change of an account, the amount, the date or the fee reverses the old entries and
// posts new ones; the note alone posts nothing.
func (s *Store) UpdateTransfer(ctx context.Context, a Actor, req *financev1.UpdateTransferRequest) (*financev1.UpdateTransferResponse, error) {
	if req.GetAmountMinor() <= 0 {
		return nil, invalid("the amount must be above zero")
	}
	if req.GetFromAccountId() == "" || req.GetToAccountId() == "" || req.GetFromAccountId() == req.GetToAccountId() {
		return nil, invalid("choose two different accounts")
	}
	date, err := s.parseDate(req.GetOccurredOn())
	if err != nil {
		return nil, err
	}
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		r, err := loadTxRow(ctx, tx, a.WorkspaceID, req.GetTransactionId(), true)
		if err != nil {
			return err
		}
		if _, err := s.getTx(ctx, tx, a, r.ID); err != nil {
			return err
		}
		if r.Version != req.GetExpectedVersion() {
			return stale(r.Version)
		}
		if r.Type != "transfer" {
			return precondition("wrong_kind", "this is not a transfer")
		}
		if r.VoidedAt != nil {
			return precondition("voided", "the transfer is voided: undo it first")
		}
		if !mayChange(a, r) {
			return apperrorDenied("only its creator, an owner or an admin edits a transfer")
		}
		feeAcct := req.GetFee().GetAccountId()
		if feeAcct == "" {
			feeAcct = req.GetFromAccountId()
		}
		ids := []string{r.FromID, r.ToID, req.GetFromAccountId(), req.GetToAccountId()}
		if r.Fee > 0 {
			ids = append(ids, r.FeeAccountID)
		}
		if req.GetFee().GetAmountMinor() > 0 {
			ids = append(ids, feeAcct)
		}
		accts, err := lockWritable(ctx, tx, a, ids...)
		if err != nil {
			return err
		}
		from, to := accts[req.GetFromAccountId()], accts[req.GetToAccountId()]
		if from.Currency != to.Currency || from.Currency != r.Currency {
			return precondition(ReasonCurrencyMismatch, "a transfer needs two accounts in its currency")
		}
		if req.GetFee().GetAmountMinor() > 0 && accts[feeAcct].Currency != r.Currency {
			return precondition(ReasonCurrencyMismatch, "the fee account has another currency")
		}
		fee, err := feeSplits(ctx, tx, a.WorkspaceID, req.GetFee(), false)
		if err != nil {
			return err
		}
		newFeeAcct := ""
		if req.GetFee().GetAmountMinor() > 0 {
			newFeeAcct = feeAcct
		}
		if err := s.checkPlannedDate(ctx, tx, a, r, date); err != nil {
			return err
		}
		if err := guardInstallmentTx(ctx, tx, r, req.GetAmountMinor(), to.ID); err != nil {
			return err
		}
		if from.ID != r.FromID || req.GetAmountMinor() != r.Amount {
			if err := guardUsesTx(ctx, tx, txSource(r.ID)); err != nil {
				return err
			}
		}
		money := !r.planned() && (from.ID != r.FromID || to.ID != r.ToID || req.GetAmountMinor() != r.Amount || !date.Equal(r.Date) ||
			req.GetFee().GetAmountMinor() != r.Fee || newFeeAcct != r.FeeAccountID)
		if _, err := tx.Exec(ctx, `DELETE FROM finance_transaction_splits WHERE transaction_id = $1::uuid`, r.ID); err != nil {
			return err
		}
		var feeID any
		if newFeeAcct != "" {
			feeID = newFeeAcct
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_transactions SET amount_minor = $2, occurred_on = $3, note = $4, from_account_id = $5::uuid, to_account_id = $6::uuid,
			fee_minor = $7, fee_account_id = $8::uuid, version = version + 1, updated_at = now(),
			due_notified_at = CASE WHEN occurred_on <> $3 THEN NULL ELSE due_notified_at END,
			overdue_notified_at = CASE WHEN occurred_on <> $3 THEN NULL ELSE overdue_notified_at END WHERE id = $1::uuid`,
			r.ID, req.GetAmountMinor(), date, note, from.ID, to.ID, req.GetFee().GetAmountMinor(), feeID); err != nil {
			return err
		}
		if err := insertSplits(ctx, tx, a.WorkspaceID, r.ID, "transfer", fee); err != nil {
			return err
		}
		if money {
			if _, err := reverseLinked(ctx, tx, a, "transaction_id", r.ID); err != nil {
				return err
			}
			nr := r
			nr.Amount, nr.Date, nr.FromID, nr.ToID, nr.Fee, nr.FeeAccountID = req.GetAmountMinor(), date, from.ID, to.ID, req.GetFee().GetAmountMinor(), newFeeAcct
			if err := postTxEntries(ctx, tx, a, nr, accts); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	t, err := s.getTx(ctx, s.pool, a, req.GetTransactionId())
	if err != nil {
		return nil, wrapDB(err)
	}
	return &financev1.UpdateTransferResponse{Transaction: t}, nil
}

// DeleteTransfer voids a transfer (idempotent by state).
func (s *Store) DeleteTransfer(ctx context.Context, a Actor, req *financev1.DeleteTransferRequest) (*financev1.DeleteTransferResponse, error) {
	t, already, err := s.voidTx(ctx, a, req.GetTransactionId(), true)
	if err != nil {
		return nil, err
	}
	return &financev1.DeleteTransferResponse{Transaction: t, AlreadyApplied: already}, nil
}

// UndoDeleteTransfer reposts a voided transfer within the grace period.
func (s *Store) UndoDeleteTransfer(ctx context.Context, a Actor, req *financev1.UndoDeleteTransferRequest) (*financev1.UndoDeleteTransferResponse, error) {
	t, already, err := s.undoTx(ctx, a, req.GetTransactionId(), true)
	if err != nil {
		return nil, err
	}
	return &financev1.UndoDeleteTransferResponse{Transaction: t, AlreadyApplied: already}, nil
}

var _ = sort.Strings

// ---- planned transactions ----

// rescaleSplits scales the splits of a planned transaction to a new total (proportionally, the rest going to the
// biggest first); a category that would get nothing is dropped.
func rescaleSplits(old []*financev1.Split, total int64) []splitRow {
	var sum int64
	for _, sp := range old {
		sum += sp.GetAmountMinor()
	}
	out := make([]splitRow, len(old))
	var given int64
	for i, sp := range old {
		out[i] = splitRow{CategoryID: sp.GetCategoryId(), Note: sp.GetNote()}
		if sum > 0 {
			out[i].Amount = int64(new(big.Int).Div(new(big.Int).Mul(big.NewInt(sp.GetAmountMinor()), big.NewInt(total)), big.NewInt(sum)).Int64())
		}
		given += out[i].Amount
	}
	// old is ordered biggest first (loadSplits)
	for i := 0; given < total && len(out) > 0; i = (i + 1) % len(out) {
		out[i].Amount++
		given++
	}
	kept := out[:0]
	for _, sp := range out {
		if sp.Amount > 0 {
			kept = append(kept, sp)
		}
	}
	return kept
}

// CompleteTransaction posts a planned transaction: it takes the confirmed amount, account(s), date and note, becomes
// posted and writes its ledger entries, all in one database transaction and once per idempotency key. A transaction
// that is already posted is reported as already applied. The date cannot be after today of the workspace.
func (s *Store) CompleteTransaction(ctx context.Context, a Actor, req *financev1.CompleteTransactionRequest) (*financev1.CompleteTransactionResponse, error) {
	if req.GetAmountMinor() <= 0 {
		return nil, invalid("the amount must be above zero")
	}
	date, today, err := s.txDate(ctx, s.pool, a.WorkspaceID, req.GetOccurredOn())
	if err != nil {
		return nil, err
	}
	if date.After(today) {
		return nil, invalid("a transaction is completed on or before today")
	}
	note, err := cleanNote(req.GetNote())
	if err != nil {
		return nil, err
	}
	hash := hashReq(req, func(r *financev1.CompleteTransactionRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "CompleteTransaction", hash, func(tx pgx.Tx) (Result, error) {
		r, err := loadTxRow(ctx, tx, a.WorkspaceID, req.GetTransactionId(), true)
		if err != nil {
			return nil, err
		}
		if _, err := s.getTx(ctx, tx, a, r.ID); err != nil {
			return nil, err
		}
		if !r.planned() {
			return Result{"transaction": r.ID, "already": "1"}, nil
		}
		if r.Version != req.GetExpectedVersion() {
			return nil, stale(r.Version)
		}
		if r.VoidedAt != nil {
			return nil, precondition("voided", "the transaction is voided: undo it first")
		}
		if !mayChange(a, r) {
			return nil, apperrorDenied("only its creator, an owner or an admin completes a transaction")
		}
		nr := r
		nr.Amount, nr.Date, nr.Note, nr.Status = req.GetAmountMinor(), date, note, statusPosted
		ids := accountIDsOf(r)
		if r.Type == "transfer" {
			nr.FromID, nr.ToID = req.GetFromAccountId(), req.GetToAccountId()
			if nr.FromID == "" {
				nr.FromID = r.FromID
			}
			if nr.ToID == "" {
				nr.ToID = r.ToID
			}
			if nr.FromID == nr.ToID {
				return nil, invalid("choose two different accounts")
			}
			ids = append(ids, nr.FromID, nr.ToID)
		} else {
			nr.AccountID = req.GetAccountId()
			if nr.AccountID == "" {
				nr.AccountID = r.AccountID
			}
			ids = append(ids, nr.AccountID)
		}
		accts, err := lockWritable(ctx, tx, a, ids...)
		if err != nil {
			return nil, err
		}
		for _, id := range accountIDsOf(nr) {
			if accts[id].Currency != r.Currency {
				return nil, precondition(ReasonCurrencyMismatch, "the account has another currency")
			}
		}
		if r.Type == "income" && ledger.Class(accts[nr.AccountID].Class) != ledger.Asset {
			return nil, invalid("a credit card takes purchases, not income")
		}
		old, err := loadSplits(ctx, tx, []string{r.ID})
		if err != nil {
			return nil, err
		}
		splits := make([]splitRow, 0, len(old[r.ID]))
		for _, sp := range old[r.ID] {
			splits = append(splits, splitRow{CategoryID: sp.GetCategoryId(), Amount: sp.GetAmountMinor(), Note: sp.GetNote()})
		}
		if r.Type != "transfer" && req.GetAmountMinor() != r.Amount {
			splits = rescaleSplits(old[r.ID], req.GetAmountMinor())
			if _, err := tx.Exec(ctx, `DELETE FROM finance_transaction_splits WHERE transaction_id = $1::uuid`, r.ID); err != nil {
				return nil, err
			}
			if err := insertSplits(ctx, tx, a.WorkspaceID, r.ID, r.Type, splits); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_transactions SET status = 'posted', completed_at = now(), amount_minor = $2, occurred_on = $3, note = $4,
			account_id = NULLIF($5, '')::uuid, from_account_id = NULLIF($6, '')::uuid, to_account_id = NULLIF($7, '')::uuid,
			version = version + 1, updated_at = now() WHERE id = $1::uuid`,
			r.ID, nr.Amount, date, note, nr.AccountID, nr.FromID, nr.ToID); err != nil {
			return nil, err
		}
		if err := postTxEntries(ctx, tx, a, nr, accts); err != nil {
			return nil, err
		}
		return Result{"transaction": r.ID}, s.recordUsage(ctx, tx, a, r.PaidBy, accountIDsOf(nr), splits)
	})
	if err != nil {
		return nil, err
	}
	t, err := s.getTx(ctx, s.pool, a, res["transaction"])
	if err != nil {
		return nil, wrapDB(err)
	}
	return &financev1.CompleteTransactionResponse{Transaction: t, AlreadyApplied: replayed || res["already"] == "1"}, nil
}
