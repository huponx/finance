// Package notify tells the members of a workspace what happened in their finances: a budget at 80 % or exceeded, a debt that
// falls due, the access to an account that changed, the activity of another member. Finance only says what happened and
// to whom; courier (gocommon/notifyclient) chooses the channels, the language and the template and applies the preferences
// of each user.
//
// Every kind is first checked against the switch of the workspace (finance_settings: off = never sent). An alert that
// must not repeat is claimed in finance_notification_log before it is sent, so replicas and restarts send it once.
// Notifications are best effort: a failure is logged and never fails or delays the write that caused it.
package notify

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huponx/finance/internal/ledger"
	"github.com/huponx/finance/internal/store"
	"github.com/huponx/gocommon/notifyclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"go.uber.org/zap"
)

// Event types of the courier catalog (courier/internal/catalog/event_types.yaml).
const (
	TypeBudgetWarning  = "finance.budget_warning"
	TypeBudgetExceeded = "finance.budget_exceeded"
	TypeDebtDue        = "finance.debt_due"
	TypeAccountAccess  = "finance.account_access"
	TypeMemberActivity = "finance.member_activity"
	TypePlannedDue     = "finance.planned_due"
	TypeSavings        = "finance.savings_reminder"

	TypeDebtRateChanged = "finance.debt_rate_changed"
	TypeDebtPayment     = "finance.debt_payment"

	TypeInstallmentDue     = "finance.installment_due"
	TypeInstallmentOverdue = "finance.installment_overdue"
)

// Sender is what the notifier needs of courier: *notifyclient.Client, or a fake in tests.
type Sender interface {
	Notify(ctx context.Context, r notifyclient.Request) (notifyclient.Result, error)
}

const (
	defaultTimeout = 10 * time.Second
	maxInFlight    = 8
	// DueSoonDays is how many days before its due date a debt is announced.
	DueSoonDays = 3
	// Thresholds of a budget, in percent.
	warnAt     = 80
	exceededAt = 100
)

// Notifier sends the notifications of finance.
type Notifier struct {
	st      *store.Store
	sender  Sender
	log     *zap.Logger
	origin  string
	tz      *time.Location
	now     func() time.Time
	timeout time.Duration
	sem     chan struct{}
	wg      sync.WaitGroup
}

// Option changes the notifier.
type Option func(*Notifier)

// WithOrigin is the web origin the links of the notifications start with (https://money.example.com).
func WithOrigin(o string) Option { return func(n *Notifier) { n.origin = strings.TrimRight(o, "/") } }

// WithLocation is the time zone that decides what "today" is for a due date (workspaces have none).
func WithLocation(l *time.Location) Option {
	return func(n *Notifier) {
		if l != nil {
			n.tz = l
		}
	}
}

// WithClock replaces the clock (tests).
func WithClock(now func() time.Time) Option { return func(n *Notifier) { n.now = now } }

// WithTimeout is the time one send may take.
func WithTimeout(d time.Duration) Option { return func(n *Notifier) { n.timeout = d } }

// New builds the notifier. A nil logger logs nothing.
func New(st *store.Store, sender Sender, log *zap.Logger, opts ...Option) *Notifier {
	if log == nil {
		log = zap.NewNop()
	}
	n := &Notifier{st: st, sender: sender, log: log, tz: time.UTC, now: time.Now, timeout: defaultTimeout, sem: make(chan struct{}, maxInFlight)}
	for _, o := range opts {
		o(n)
	}
	return n
}

// Go runs fn after the commit of a write, in a tracked goroutine (Wait drains them), under its own timeout and detached
// from the request: the answer to the caller does not wait for courier.
func (n *Notifier) Go(ctx context.Context, fn func(context.Context)) {
	ctx = context.WithoutCancel(ctx)
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.sem <- struct{}{}
		defer func() { <-n.sem }()
		defer func() {
			if r := recover(); r != nil {
				n.log.Error("notification panicked", zap.Any("panic", r))
			}
		}()
		ctx, cancel := context.WithTimeout(ctx, n.timeout)
		defer cancel()
		fn(ctx)
	}()
}

// Wait blocks until every notification in flight is done (shutdown, tests).
func (n *Notifier) Wait() { n.wg.Wait() }

// enabled reads the switch of one kind for the workspace.
func (n *Notifier) enabled(ctx context.Context, workspaceID string, pick func(*financev1.NotificationSettings) bool) bool {
	s, err := n.st.NotifySettings(ctx, workspaceID)
	if err != nil {
		n.log.Warn("read notification settings", zap.String("workspace", workspaceID), zap.Error(err))
		return false
	}
	return pick(s)
}

// send claims the alert (when it has a log key) and hands it to courier. The idempotency key of courier is the log key,
// so a retry of the same alert is a no-op there too.
func (n *Notifier) send(ctx context.Context, workspaceID, logKey, period string, req notifyclient.Request) {
	if len(req.UserIDs) == 0 {
		return
	}
	if logKey != "" {
		first, err := n.st.ClaimNotification(ctx, workspaceID, logKey, period)
		if err != nil {
			n.log.Warn("claim notification", zap.String("workspace", workspaceID), zap.String("key", logKey), zap.Error(err))
			return
		}
		if !first {
			return
		}
		req.IdempotencyKey = "finance:" + workspaceID + ":" + logKey + ":" + period
	}
	if _, err := n.sender.Notify(ctx, req); err != nil {
		n.log.Warn("send notification", zap.String("workspace", workspaceID), zap.String("type", req.EventType), zap.String("key", logKey), zap.Error(err))
	}
}

func (n *Notifier) link(workspaceID, path string) string {
	return n.origin + "/w/" + workspaceID + path
}

// workspaceLabel is the name shown in a notification; a personal workspace has none.
func (n *Notifier) workspaceLabel(ctx context.Context, workspaceID string) string {
	name, err := n.st.WorkspaceName(ctx, workspaceID)
	if err != nil || name == "" {
		return "Finance"
	}
	return name
}

// Money formats an amount in minor units with its currency: 1,250,000 VND, 12.50 USD.
func Money(minor int64, currency string) string {
	exp, _ := ledger.Exponent(currency)
	neg := minor < 0
	if neg {
		minor = -minor
	}
	div := int64(1)
	for i := 0; i < exp; i++ {
		div *= 10
	}
	whole := strconv.FormatInt(minor/div, 10)
	var b strings.Builder
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	out := b.String()
	if exp > 0 {
		out += "." + fmt.Sprintf("%0*d", exp, minor%div)
	}
	if neg {
		out = "-" + out
	}
	return out + " " + currency
}

// ---- budgets ----

// Budget looks at the budgets of the current month after a write that can change the spending and alerts the whole
// workspace once per level (80 %, 100 %) and per month; a changed budget amount can alert again.
func (n *Notifier) Budget(ctx context.Context, a store.Actor) {
	if !n.enabled(ctx, a.WorkspaceID, func(s *financev1.NotificationSettings) bool { return s.GetBudget() }) {
		return
	}
	figures, err := n.st.CurrentBudgetFigures(ctx, a)
	if err != nil {
		n.log.Warn("budget figures", zap.String("workspace", a.WorkspaceID), zap.Error(err))
		return
	}
	period := n.now().UTC().Format("2006-01")
	for _, f := range figures {
		if f.Budget <= 0 {
			continue
		}
		var level int
		switch {
		case f.Spent*100 >= f.Budget*exceededAt:
			level = exceededAt
		case f.Spent*100 >= f.Budget*warnAt:
			level = warnAt
		default:
			continue
		}
		scope := "total"
		if f.CategoryID != "" {
			scope = f.CategoryID
		}
		// The levels below the one reached are claimed too: a jump from 70 % to 110 % sends "exceeded" only, and the
		// warning does not come afterwards.
		var claimed bool
		for _, l := range []int{warnAt, exceededAt} {
			if l > level {
				break
			}
			key := fmt.Sprintf("budget:%s:%d:%d", scope, l, f.Budget)
			first, err := n.st.ClaimNotification(ctx, a.WorkspaceID, key, period)
			if err != nil {
				n.log.Warn("claim notification", zap.String("workspace", a.WorkspaceID), zap.String("key", key), zap.Error(err))
				claimed = false
				break
			}
			if l == level {
				claimed = first
			}
		}
		if !claimed {
			continue
		}
		members, err := n.st.MemberIDs(ctx, a.WorkspaceID, "")
		if err != nil {
			n.log.Warn("members", zap.String("workspace", a.WorkspaceID), zap.Error(err))
			return
		}
		typ := TypeBudgetWarning
		if level == exceededAt {
			typ = TypeBudgetExceeded
		}
		scopeName := f.Category
		if f.CategoryID == "" {
			scopeName = "" // the whole workspace budget
		}
		key := fmt.Sprintf("budget:%s:%d:%d", scope, level, f.Budget)
		data := map[string]string{
			"workspace": n.workspaceLabel(ctx, a.WorkspaceID), "scope": scopeName,
			"spent": Money(f.Spent, f.Currency), "budget": Money(f.Budget, f.Currency),
			"percent": strconv.FormatInt(f.Spent*100/f.Budget, 10), "link": n.link(a.WorkspaceID, "/budgets"),
		}
		if scopeName != "" {
			// the name in each language (the template of a locale reads scope_<locale>, then scope)
			for loc, name := range f.Names {
				data["scope_"+loc] = name
			}
		}
		n.send(ctx, a.WorkspaceID, "", period, notifyclient.Request{
			EventType: typ, IdempotencyKey: "finance:" + a.WorkspaceID + ":" + key + ":" + period, UserIDs: members, Data: data,
		})
	}
}

// ---- debts due ----

// Debt states of a notification.
const (
	StateSoon    = "soon"
	StateToday   = "today"
	StateOverdue = "overdue"
)

// Today is the date (UTC midnight) of now in the configured time zone.
func (n *Notifier) Today() time.Time {
	t := n.now().In(n.tz)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// DebtDue announces the open debts that fall due within DueSoonDays, today, or are overdue, once per state and due date,
// to the members who can see the account of the debt. It is the hourly job.
func (n *Notifier) DebtDue(ctx context.Context) error {
	today := n.Today()
	debts, err := n.st.DueDebts(ctx, today, DueSoonDays)
	if err != nil {
		return err
	}
	labels := map[string]string{}
	for _, d := range debts {
		var state string
		switch days := int(d.DueOn.Sub(today).Hours() / 24); {
		case days < 0:
			state = StateOverdue
		case days == 0:
			state = StateToday
		default:
			state = StateSoon
		}
		due := d.DueOn.Format("2006-01-02")
		key := "debt:" + d.ID + ":" + state
		first, err := n.st.ClaimNotification(ctx, d.WorkspaceID, key, due)
		if err != nil {
			n.log.Warn("claim notification", zap.String("workspace", d.WorkspaceID), zap.String("key", key), zap.Error(err))
			continue
		}
		if !first {
			continue
		}
		viewers, err := n.st.AccountViewers(ctx, d.WorkspaceID, d.AccountID)
		if err != nil {
			n.log.Warn("debt viewers", zap.String("debt", d.ID), zap.Error(err))
			continue
		}
		if _, ok := labels[d.WorkspaceID]; !ok {
			labels[d.WorkspaceID] = n.workspaceLabel(ctx, d.WorkspaceID)
		}
		data := map[string]string{
			"workspace": labels[d.WorkspaceID], "counterparty": d.Counterparty, "amount": Money(d.Amount, d.Currency),
			"due_on": due, "state": state, "kind": d.Kind, "link": n.link(d.WorkspaceID, "/debts/"+d.ID),
		}
		if d.Period != "" {
			data["period"] = d.Period
		}
		n.send(ctx, d.WorkspaceID, "", due, notifyclient.Request{
			EventType: TypeDebtDue, IdempotencyKey: "finance:" + d.WorkspaceID + ":" + key + ":" + due, UserIDs: viewers, Data: data,
		})
	}
	return nil
}

// ---- planned transactions due ----

// plannedPage is how many candidates one query of the job reads.
const plannedPage = 200

// PlannedDue announces the planned transactions that are due (their day, in the time zone of the workspace) and, a day
// later while still planned, overdue: once each, to the members who can see an account of the transaction. It only
// notifies: it never completes a transaction and never touches the ledger. It is part of the reminder job.
//
// Each transaction is handled in its own database transaction (store.AnnouncePlannedDue): a send that fails rolls back, is
// logged, and the next transaction goes on; the failed one is tried again at the next run. Courier's idempotency key keeps a
// retry after a commit that failed from notifying twice.
func (n *Notifier) PlannedDue(ctx context.Context) error {
	now := n.now()
	labels := map[string]string{}
	after := ""
	for {
		ids, err := n.st.PlannedDueIDs(ctx, now, after, plannedPage)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_, err := n.st.AnnouncePlannedDue(ctx, now, id, func(ctx context.Context, p store.PlannedDue) error {
				if _, ok := labels[p.WorkspaceID]; !ok {
					labels[p.WorkspaceID] = n.workspaceLabel(ctx, p.WorkspaceID)
				}
				if len(p.Viewers) == 0 {
					return nil
				}
				sctx, cancel := context.WithTimeout(ctx, n.timeout)
				defer cancel()
				_, err := n.sender.Notify(sctx, notifyclient.Request{
					EventType: TypePlannedDue, UserIDs: p.Viewers,
					IdempotencyKey: "finance:" + p.WorkspaceID + ":planned:" + p.ID + ":" + p.State,
					Data: map[string]string{
						"workspace": labels[p.WorkspaceID], "type": p.Type, "amount": Money(p.Amount, p.Currency), "note": p.Note,
						"due_on": p.Date.Format("2006-01-02"), "state": p.State, "link": n.link(p.WorkspaceID, "/transactions"),
					},
				})
				return err
			})
			if err != nil {
				n.log.Warn("planned due notification", zap.String("transaction", id), zap.Error(err))
			}
		}
		if len(ids) < plannedPage {
			return nil
		}
		after = ids[len(ids)-1]
	}
}

// InstallmentDue announces the installment periods that are due (their day, in the time zone of the workspace) and, a day
// later while still open, overdue: once each, to the members who can see the card. A partly paid period tells what is LEFT
// of it ("2M left of 5M"). It only notifies: it never marks a period paid and never touches the ledger. Each period is
// handled in its own database transaction (store.AnnounceInstallmentDue), like PlannedDue.
func (n *Notifier) InstallmentDue(ctx context.Context) error {
	now := n.now()
	labels := map[string]string{}
	after := ""
	for {
		ids, err := n.st.InstallmentDueIDs(ctx, now, after, plannedPage)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_, err := n.st.AnnounceInstallmentDue(ctx, now, id, func(ctx context.Context, d store.InstallmentDue) error {
				if _, ok := labels[d.WorkspaceID]; !ok {
					labels[d.WorkspaceID] = n.workspaceLabel(ctx, d.WorkspaceID)
				}
				if len(d.Viewers) == 0 {
					return nil
				}
				typ := TypeInstallmentDue
				if d.State == store.PlannedStateOverdue {
					typ = TypeInstallmentOverdue
				}
				sctx, cancel := context.WithTimeout(ctx, n.timeout)
				defer cancel()
				_, err := n.sender.Notify(sctx, notifyclient.Request{
					EventType: typ, UserIDs: d.Viewers,
					IdempotencyKey: "finance:" + d.WorkspaceID + ":installment:" + d.PeriodID + ":" + d.State,
					Data: map[string]string{
						"workspace": labels[d.WorkspaceID], "name": d.PlanName, "period": strconv.Itoa(d.Seq) + "/" + strconv.Itoa(d.Count),
						"remaining": Money(d.Remaining, d.Currency), "amount_due": Money(d.AmountDue, d.Currency), "account": d.Account,
						"due_on": d.Due.Format("2006-01-02"), "link": n.link(d.WorkspaceID, "/installments/"+d.PlanID),
					},
				})
				return err
			})
			if err != nil {
				n.log.Warn("installment due notification", zap.String("period", id), zap.Error(err))
			}
		}
		if len(ids) < plannedPage {
			return nil
		}
		after = ids[len(ids)-1]
	}
}

// ---- savings goals ----

// SavingsReminders sends the reminders of the savings goals that are due (store.SavingsReminders): the monthly day, the
// approaching and the passed target date, and a goal that fell behind its plan. Each one is sent once per goal, state and
// period (a month, or the target date) to the members who can contribute to the goal, never beyond its visibility. It
// only notifies. It is part of the reminder job.
func (n *Notifier) SavingsReminders(ctx context.Context) error {
	items, err := n.st.SavingsReminders(ctx, n.now())
	if err != nil {
		return err
	}
	labels := map[string]string{}
	for _, r := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		who, err := n.st.GoalAudience(ctx, r.WorkspaceID, r.GoalID, true)
		if err != nil {
			n.log.Warn("savings audience", zap.String("goal", r.GoalID), zap.Error(err))
			continue
		}
		if _, ok := labels[r.WorkspaceID]; !ok {
			labels[r.WorkspaceID] = n.workspaceLabel(ctx, r.WorkspaceID)
		}
		n.send(ctx, r.WorkspaceID, r.Key(), r.Period, notifyclient.Request{
			EventType: TypeSavings, UserIDs: who,
			Data: map[string]string{
				"workspace": labels[r.WorkspaceID], "goal": r.Name, "state": r.State, "amount": Money(r.Allocated, r.Currency),
				"target": Money(r.Target, r.Currency), "due_on": r.DueOn, "percent": strconv.Itoa(r.Percent),
				"link": n.link(r.WorkspaceID, "/savings/"+r.GoalID),
			},
		})
	}
	return nil
}

// SavingsCompleted tells the members who can see a goal that it holds its target. It runs after the write that completed
// it; the completion time is the period of the alert, so a goal that is reopened and completed again is announced again.
func (n *Notifier) SavingsCompleted(ctx context.Context, a store.Actor, g *financev1.SavingsGoal) {
	if g == nil || g.GetCompletedAt() == nil || g.GetArchived() {
		return
	}
	if !n.enabled(ctx, a.WorkspaceID, func(s *financev1.NotificationSettings) bool { return s.GetSavings() }) {
		return
	}
	who, err := n.st.GoalAudience(ctx, a.WorkspaceID, g.GetId(), false)
	if err != nil {
		n.log.Warn("savings audience", zap.String("goal", g.GetId()), zap.Error(err))
		return
	}
	n.send(ctx, a.WorkspaceID, "savings:"+g.GetId()+":"+store.SavingsCompleted, g.GetCompletedAt().AsTime().UTC().Format(time.RFC3339Nano), notifyclient.Request{
		EventType: TypeSavings, UserIDs: who,
		Data: map[string]string{
			"workspace": n.workspaceLabel(ctx, a.WorkspaceID), "goal": g.GetName(), "state": store.SavingsCompleted,
			"amount": Money(g.GetAllocatedMinor(), g.GetCurrency()), "target": Money(g.GetTargetMinor(), g.GetCurrency()),
			"percent": strconv.Itoa(int(g.GetPercent())), "link": n.link(a.WorkspaceID, "/savings/"+g.GetId()),
		},
	})
}

// ---- access to an account ----

// AccessChange is a SetAccountAccess that committed: the grants before it, and the account as it is now.
type AccessChange struct {
	AccountID string
	Before    map[string]financev1.AccessLevel // user -> level
}

func levelName(l financev1.AccessLevel) string {
	if l == financev1.AccessLevel_ACCESS_LEVEL_WRITE {
		return "write"
	}
	return "view"
}

// Grants reads who has been granted the account, by user.
func (n *Notifier) Grants(ctx context.Context, a store.Actor, accountID string) (map[string]financev1.AccessLevel, error) {
	resp, err := n.st.ListAccountAccess(ctx, a, &financev1.ListAccountAccessRequest{WorkspaceId: a.WorkspaceID, AccountId: accountID})
	if err != nil {
		return nil, err
	}
	out := map[string]financev1.AccessLevel{}
	for _, g := range resp.GetGrants() {
		out[g.GetUserId()] = g.GetLevel()
	}
	return out, nil
}

// Access tells each user whose level was added, changed or removed (the caller too, if their own level changed). A user who loses a grant because the
// account became shared still has access: nothing is said to them.
func (n *Notifier) Access(ctx context.Context, a store.Actor, ch AccessChange, acc *financev1.Account) {
	if !n.enabled(ctx, a.WorkspaceID, func(s *financev1.NotificationSettings) bool { return s.GetAccountAccess() }) {
		return
	}
	after, err := n.Grants(ctx, a, ch.AccountID)
	if err != nil {
		n.log.Warn("read grants", zap.String("account", ch.AccountID), zap.Error(err))
		return
	}
	shared := acc.GetVisibility() == financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED
	changed := map[string]string{}
	for u, l := range after {
		if b, ok := ch.Before[u]; !ok || b != l {
			changed[u] = levelName(l)
		}
	}
	if !shared {
		for u := range ch.Before {
			if _, ok := after[u]; !ok {
				changed[u] = "none"
			}
		}
	}
	if len(changed) == 0 {
		return
	}
	by, _ := n.st.UserName(ctx, a.UserID)
	label := n.workspaceLabel(ctx, a.WorkspaceID)
	for u, level := range changed {
		key := fmt.Sprintf("access:%s:%s:%s:%d", ch.AccountID, u, level, acc.GetVersion())
		n.send(ctx, a.WorkspaceID, key, "once", notifyclient.Request{
			EventType: TypeAccountAccess, UserIDs: []string{u},
			Data: map[string]string{
				"workspace": label, "account": acc.GetName(), "level": level, "by": by,
				"link": n.link(a.WorkspaceID, "/accounts/"+ch.AccountID),
			},
		})
	}
}

// ---- activity of the other members ----

// Activity tells the members (the actor included) that a member added a transaction or a transfer, when the account(s) are shared in a
// family workspace (a private account never leaks) and the workspace turned member activity on.
func (n *Notifier) Activity(ctx context.Context, a store.Actor, tx *financev1.Transaction) {
	if !a.Family() || tx == nil {
		return
	}
	if !n.enabled(ctx, a.WorkspaceID, func(s *financev1.NotificationSettings) bool { return s.GetMemberActivity() }) {
		return
	}
	isTransfer := tx.GetType() == financev1.TransactionType_TRANSACTION_TYPE_TRANSFER
	ids := []string{tx.GetAccountId()}
	if isTransfer {
		ids = []string{tx.GetFromAccountId(), tx.GetToAccountId()}
	}
	names, allShared, err := n.st.SharedAccountNames(ctx, a.WorkspaceID, ids...)
	if err != nil {
		n.log.Warn("account names", zap.String("workspace", a.WorkspaceID), zap.Error(err))
		return
	}
	if !allShared {
		return
	}
	// every member, the one who made the transaction too: they see the same notification as the others on their devices
	members, err := n.st.MemberIDs(ctx, a.WorkspaceID, "")
	if err != nil {
		n.log.Warn("members", zap.String("workspace", a.WorkspaceID), zap.Error(err))
		return
	}
	actor, _ := n.st.UserName(ctx, a.UserID)
	amount := Money(tx.GetAmountMinor(), tx.GetCurrency())
	// the figures go separately: the template of the recipient writes the amount and the sign in their language
	kind := "transfer"
	switch tx.GetType() {
	case financev1.TransactionType_TRANSACTION_TYPE_INCOME:
		kind = "income"
	case financev1.TransactionType_TRANSACTION_TYPE_EXPENSE:
		kind = "expense"
	}
	data := map[string]string{
		"workspace": n.workspaceLabel(ctx, a.WorkspaceID), "actor": actor, "kind": kind, "amount": amount, "account": names[0], "link": n.link(a.WorkspaceID, "/transactions"),
	}
	if kind == "transfer" {
		data["to_account"] = names[1]
	}
	n.send(ctx, a.WorkspaceID, "activity:"+tx.GetId(), "once", notifyclient.Request{EventType: TypeMemberActivity, UserIDs: members, Data: data})
}

// ---- loans ----

// nextAmount is what is left to pay of the next period of a loan (principal, interest and fee), 0 without one.
func nextAmount(d *financev1.Debt) int64 {
	p := d.GetNextPeriod()
	if p == nil {
		return 0
	}
	return p.GetAmountDueMinor() - p.GetPaidPrincipalMinor()
}

// NextAmount is nextAmount for the callers that read the debt before a change.
func NextAmount(d *financev1.Debt) int64 { return nextAmount(d) }

func ratePercent(bps int32) string {
	s := strconv.FormatFloat(float64(bps)/100, 'f', 2, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	return s + "%"
}

// DebtRateChanged tells the other members who can see the account of a loan that its rate changed the amount of the next
// period, when the workspace wants debt notifications. before is what the next period was.
func (n *Notifier) DebtRateChanged(ctx context.Context, a store.Actor, d *financev1.Debt, effectiveOn string, rateBP int32, before int64) {
	after := nextAmount(d)
	if d == nil || d.GetNextPeriod() == nil || after == before {
		return
	}
	if !n.enabled(ctx, a.WorkspaceID, func(s *financev1.NotificationSettings) bool { return s.GetDebtDue() }) {
		return
	}
	viewers, err := n.st.AccountViewers(ctx, a.WorkspaceID, d.GetAccountId())
	if err != nil {
		n.log.Warn("debt viewers", zap.String("debt", d.GetId()), zap.Error(err))
		return
	}
	var others []string
	for _, u := range viewers {
		if u != a.UserID {
			others = append(others, u)
		}
	}
	key := fmt.Sprintf("debt_rate:%s:%d", d.GetId(), d.GetVersion())
	n.send(ctx, a.WorkspaceID, key, "once", notifyclient.Request{
		EventType: TypeDebtRateChanged, UserIDs: others,
		Data: map[string]string{
			"workspace": n.workspaceLabel(ctx, a.WorkspaceID), "counterparty": d.GetCounterparty(), "rate": ratePercent(rateBP), "effective_on": effectiveOn,
			"amount": Money(after, d.GetCurrency()), "link": n.link(a.WorkspaceID, "/debts/"+d.GetId()),
		},
	})
}

// DebtPayment tells the other members who can see the account of a debt that a member recorded a payment of it, when the
// workspace turned member activity on. Courier gathers the ones of a quarter of an hour into one.
func (n *Notifier) DebtPayment(ctx context.Context, a store.Actor, p *financev1.DebtPayment, d *financev1.Debt) {
	if !a.Family() || p == nil || d == nil {
		return
	}
	if !n.enabled(ctx, a.WorkspaceID, func(s *financev1.NotificationSettings) bool { return s.GetMemberActivity() }) {
		return
	}
	viewers, err := n.st.AccountViewers(ctx, a.WorkspaceID, d.GetAccountId())
	if err != nil {
		n.log.Warn("debt viewers", zap.String("debt", d.GetId()), zap.Error(err))
		return
	}
	var others []string
	for _, u := range viewers {
		if u != a.UserID {
			others = append(others, u)
		}
	}
	actor, _ := n.st.UserName(ctx, a.UserID)
	data := map[string]string{
		"workspace": n.workspaceLabel(ctx, a.WorkspaceID), "actor": actor, "counterparty": d.GetCounterparty(),
		"amount": Money(p.GetTotalMinor(), d.GetCurrency()), "link": n.link(a.WorkspaceID, "/debts/"+d.GetId()),
	}
	if p.ScheduleSeq != nil && d.GetLoan() != nil {
		data["period"] = fmt.Sprintf("%d/%d", p.GetScheduleSeq(), d.GetLoan().GetTermMonths())
	}
	n.send(ctx, a.WorkspaceID, "debt_payment:"+p.GetId(), "once", notifyclient.Request{EventType: TypeDebtPayment, UserIDs: others, Data: data})
}
