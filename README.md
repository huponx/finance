# finance

gRPC service for the money of a workspace (personal or family): accounts, categories, transactions, transfers, refunds,
budgets, debts and the reports on them. It is the first consumer of the `workspace` service; every row carries a
`workspace_id` and goes away with the workspace. The web app is `web/apps/money`.

## The ledger

Balances are **never stored**. `finance_ledger_entries` is immutable (a trigger refuses `UPDATE` and `DELETE`) and is the
only source of every balance; a correction is a new entry that reverses the old one. Every business operation, its
splits and all its ledger entries are written in **one database transaction**, and only `store.post` writes entries.

An entry stores the literal side, `credit` or `debit`. The class of the account decides how it reads:

| | Asset account (cash, bank, wallet, savings) | Credit card (liability) |
|---|---|---|
| Reads | Balance = credits - debits | Amount owed = debits - credits |
| Opening balance | Credit | Debit (the amount owed) |
| Purchase (expense) | Debit | Debit (+ the expense transaction) |
| Refund | Credit | Credit (+ a refund transaction, never income) |
| Card repayment (transfer bank -> card) | Debit (`transfer_out`) | Credit (`transfer_in`) |
| Cash advance (transfer card -> cash) | Credit (`transfer_in`) | Debit (`transfer_out`) |
| Adjustment that raises what it reads | Credit | Debit |
| Adjustment that lowers it | Debit | Credit |

The matrix is `internal/ledger/ledger.go`, with one test per row. Income, a loan and a debt payment exist on asset accounts
only. The expense of a purchase is recognised once, at the purchase; repaying the card is a transfer (neither income nor
expense). Net worth = assets + receivables - liabilities - payables; a credit limit is information only.

- **Transfer** = a transaction with two entries (`transfer_out`, `transfer_in`) posted together, same currency. Its fee is an
  expense in its own category (default "Transfer fee").
- **Categories in several languages**: every workspace starts with the system categories, each with a stable `system_key`
  (expense: `food transport home bills health education fun transfer_fee loan_interest loan_fee other`; income: `salary
  interest_received fees_received other_income`; null for a user's own). `name` is the default and the fallback (English
  for system ones). Any category can also carry a name per language (`finance_category_names`, written by users; update
  replaces the whole map, an empty value removes a language). The server never picks a language: it returns `system_key`
  and `names`, and the web shows `names[lang]`, else the built-in translation of the key, else `name`. The transfer fee and
  the loan categories are found by key (`categoryBySystemKey`), so a rename or a translation never loses them.
- **Order of lists**: transactions, debts, the payments of a debt and the ledger history of an account are newest first by day, then by the time they were entered (`created_at`, `posted_at`), then by id; `occurred_on` is a date without a time. The page token carries all three, so a page never repeats or skips one.
- **Indexes**: `V57__finance_indexes.sql` (measured with EXPLAIN ANALYZE, 400k transactions). Compare an id column with `col = $1::uuid`, never `col::text = $1`: the cast on the column makes every index useless (a primary key lookup became a scan of the table). Ids that come from the caller are looked up with the `::text` form only together with `workspace_id` (a malformed id is then "not found", not an error); an id read from the database is always cast on the parameter.
- **Icon and colour**: `icon` and `colour` of a category are free keys (empty, or `^[a-z0-9-]{1,32}$`, validated by shape only); the web decides which keys it can draw and falls back for an unknown one. Update replaces both, so a client sends the current ones.
  **Add a language**: its code in `SupportedLocales` (`internal/store/categories.go`) and a JSON file (with
  `defaultCategories`) in the web app; no migration.
- **Refund** = a transaction of its own linked to the purchase; expense is reported net of refunds, never income. Capped by
  what is left of the purchase and of each of its categories.
- **Debts** (person to person, module `debts.go`): lend / borrow post an entry and are neither income nor expense. A payment is
  principal + interest + fee: the principal is a `debt_repayment` entry, only the interest and fee are income (lend) or
  expense (borrow). The outstanding is computed, a principal above it is refused with the debt row locked.
- **Budgets** are effective-dated rules (`finance_budget_rules`): the budget of a month is the rule whose period contains it, a
  new amount closes the running rule and starts a new one from the chosen month, past months are frozen (a trigger), and the
  category budgets of a month never add up to more than the workspace budget of that month.
- **Planned transactions**: an income, expense or transfer dated after **today of the workspace** is created as `status = planned`
  (otherwise `posted`). A planned row is stored and listed but has **no ledger entries**, so it changes no balance, dashboard flow,
  budget or report until it is completed; everything that reads "actual" (flows, budgets, top transactions, `Reconcile`, the recent
  list) filters `status = 'posted'`. `status` is its own column: balances never depend on comparing dates, and a planned row stays
  planned after its date passes. The dashboard lists the planned ones (`upcoming`, soonest first, every month) with the workspace's
  `today`, so the client splits them into upcoming and overdue. `CompleteTransaction` (needs `expected_version`, idempotent by key
  and by state) takes the confirmed amount, account(s), date (not after today) and note, posts the entries and sets
  `status = posted`. Update, void and undo of a planned row touch no ledger entry; a posted row cannot be moved to a future date
  (delete it and plan a new one). Refunds and debt payments are posted only (a refund needs a posted expense).
- **Time zone of the workspace** (`finance_settings.timezone`, an IANA name, default `Asia/Ho_Chi_Minh`, set in *Settings*): decides
  what "today" is for the default date of a new transaction and for planned vs. posted.
- **Currency**: an amount is in the minor units of its account's currency; different currencies are never added.

## Safety of the writes

- **Create** calls carry a required `idempotency_key` (a UUID). It is stored in the same transaction as the write, so it exists
  if and only if the write committed. The same key and request returns the stored result (`replayed`), the same key with another
  request is refused, concurrent requests with one key write once. Keys expire after 7 days.
- **Update** calls carry `expected_version` (`ABORTED` when stale); every change, void and undo bumps `version`.
- **Void, archive, restore** are idempotent by state (`already_applied`). **Undo** is accepted only inside a 10-minute grace
  period measured by the clock of the database.
- Derived values (a balance, an outstanding) are read in a statement of their own after the row is locked: under READ COMMITTED a
  sum computed by the statement that waited for the lock would be stale.
- `store.Reconcile` checks the invariants (entries match transactions, transfers have both legs, reversals mirror, refunds do
  not exceed the purchase, debts net out). The tests run it after every scenario.

## Access

Every call names a `workspace_id`; the service checks the membership with the workspace service, then the access of the caller
to each account. An account is **private by default**; it is shared (all members), private (its owner and grants) or restricted
(a list). The owner or an admin of the workspace opens no private account. Family-level numbers (dashboard, budget usage,
reports "Family") use the **overview scope**: shared accounts plus the private ones whose owner switched on "include in overview"
(shown only as an aggregate); lists use what the caller can see. The expense by member follows `paid_by`, never the account
owner. A member who left takes the access to their private accounts with them (they are hidden and archived in effect).
Quick-add suggestions are kept per user (`finance_user_usage`).

### Tables, and what other services own

Finance owns the `finance_*` tables and reads **no table of another service** (`workspace_*`, `identity_*`, `billing_*`...); V93 dropped
every foreign key to them. What it needs from them it asks by RPC:

- **Who belongs to a workspace, its name** - the workspace service, as the service itself (role `workspace_directory_reader`):
  `workspaceclient.DirectoryClient` (`Members`, `IsMember`, `Info`; member lists cached for `FINANCE_DIRECTORY_TTL`, 5s). The access rules in SQL take the
  member list as a `uuid[]` parameter: a query writes `@members` and `store/members.go` expands it from the workspace in the first argument of the
  query (at most 500 members). The caller's own role comes from `workspaceclient.Require` as before (on behalf of the user).
- **Names of users** (notifications) - identity `GetUsers`, as the service itself (role `user_directory`): `identityclient`, cached `FINANCE_USER_TTL`.
- **Deleted accounts** - identity `ListDeletedUsers` / `MarkUserPurged` (role `identity_user_purger`), service name `finance`. Every
  `FINANCE_USER_PURGE_EVERY` the service cleans what it holds for each deleted user (`store/purge.go`: owners and grants detached or removed, usage and
  idempotency rows deleted; `created_by`, `paid_by` and `posted_by` stay as history) and marks it. A private or restricted account or goal of the
  user is archived (the schema requires an owner unless archived).
- **Orphaned workspaces** - no foreign key removes the data of a deleted workspace, and a delete can stop half way or a page that was still open can write
  after it. Every `FINANCE_ORPHAN_SWEEP_EVERY` (default `6h`, first run after one interval; `0` turns it off, otherwise at least `10m`) the service lists the
  workspace ids that any `finance_*` table holds rows for (read from the schema: one query per run, so a table without an index on `workspace_id` is
  scanned once per run), asks the workspace service (`BatchGet`, then an uncached `Info` for each id that is missing) and removes the data of the
  workspaces it no longer knows, with the same code as a workspace delete (`ResetWorkspaceData` with `remove`). Safeguards (`gocommon`
  `workspaceclient.Sweeper`): nothing is removed when the workspace service fails or when it knows none of a page of ten or more ids (the wrong
  database), and one run removes at most 20 workspaces. A line `orphan sweep` with the counts is logged per run. It needs the workspace directory
  (`FINANCE_WORKSPACE_ADDR`, role `workspace_directory_reader`).
- **Deleted or reset workspace** - `ResetWorkspaceData` (workspace service, role `finance_workspace_resetter`) with `remove = true` deletes every
  row of the workspace in every table that has a `workspace_id`, settings included, under `SET LOCAL finance.reset_workspace` (the guards of V94 no
  longer look the workspace up); without it the personal workspace starts again with default settings. Idempotent. The workspace service calls
  it before it deletes the workspace row: nothing cascades any more.

## Savings goals

A **goal** (house, car, trip, emergency fund, tuition) has a target, an optional target date and a progress. It is **not an account and not a
transaction**: the ledger stays the only source of balances, and no savings operation writes `finance_ledger_entries`, changes a balance, a
flow, a budget or the net worth (a test compares the ledger and the dashboard before and after). Moving cash to a savings *account* is an ordinary
transfer.

- **Allocation**: a goal holds *claims* on money that already sits in asset accounts. `finance_savings_entries` is an immutable log
  (`contribution` | `withdrawal` | `use` | `unuse`, a correction is an opposite entry); the allocation of a goal on an account is `sum(contribution + unuse) - sum(withdrawal + use)`,
  never negative (checked under lock and by `Reconcile`, together with the currency of the entry and "asset accounts only").
- **Use**: when an expense, a transfer (from its source account) or a payment of a debt I owe takes the money of a goal, the goal is told with a `use`
  entry linked to it (`transaction_id` | `debt_payment_id`; `unuse` gives it back when that is voided). It is part of the same write
  (`savings_use` on the create calls, goal locked before any account) or comes later (`UseSavings`); nothing is posted to the ledger. It is limited by what the
  goal holds on that account and by what the expense, transfer or payment cost (less what other goals gave); planned ones and debts I am owed are refused;
  the amount and the account of what a goal paid for cannot be changed (void it). A goal is **used** (`used_at`, status `USED`) only when the person says so
  (`MarkSavingsGoalUsed`: the rest goes back with a `closing` withdrawal, or stays); `ReopenSavingsGoal` takes it back (its history stays); voiding what it paid for takes it back too. The
  history is never erased: allocate +20, use -19, unused -1.
- **Available**: `available = balance - allocated`, where `allocated` is what **all** the goals hold on the account (`Account.allocated_minor` /
  `available_minor`; the total only, no goal names, so every viewer can compute what is free). A **new** allocation cannot exceed it
  (`exceeds_available`); `AddSavingsContribution` locks the goal, then the account (id order, as the ledger writes) and reads the balance and the
  total in a statement of its own, so concurrent requests never allocate the same money twice. A withdrawal (`exceeds_allocation` above what the goal
  holds on the account) needs only write access to the goal, not to the account.
- **Underfunded**: spending is never blocked and allocations are never reduced. When the balance of an account falls below the total allocated on it,
  the goals that hold money there are flagged `underfunded` with `shortfall = ceil(allocation * (allocated_total - balance) / allocated_total)` per account,
  summed per goal. Releasing the money clears it. One query-side function (`goalViews`) computes allocated, percent, pace and underfunded for the list,
  the detail, the dashboard, the report and the reminders.
- **Pace**: a linear plan from the start date to the target date (`expected_minor`); `behind` when the goal holds less, `overdue` once the date passed and the
  goal is not complete, `completed` when it holds its target (`completed_at` is set and cleared inside the write that crosses the target, also by an update
  of the target), `no_deadline` without a date. "Today" is the workspace time zone.
- **Visibility**: `private | shared | restricted` with per-user `view | write` grants, like an account but **independent of it**: seeing a goal never
  reveals an account's balance, and an allocation on an account the viewer cannot see is `masked` (no name; the id is given so that whoever can write the
  goal can release it). A goal whose owner left stays visible to the owner and the admins of the workspace. A personal workspace has only private goals.
- **Guards**: an account with an allocation cannot be archived (`has_allocation`); an account that goals use (or used: their history references it)
  cannot be moved to another workspace (a blocker of the preview). A goal cannot be archived while it holds money.
- **Report** (`GetSavingsReport`): totals per currency, net contribution per month (workspace currency), goals per pace, underfunded goals and the income
  of each month (the one of the dashboard) so the client shows the savings rate.
- Migration `V63__finance_savings.sql`; tests in `internal/service/savings_test.go`.

## Moving accounts

`PreviewAccountMove` / `MoveAccounts` move an account between two workspaces of the caller (personal <-> family, or family ->
family). The **history moves with the account**: same ids for the account, its transactions, splits, ledger entries, debts,
payments and adjustments; the source workspace's reports stop counting them and the target's start to. Budgets (`finance_budget_rules`),
settings, per-user usage of other accounts and idempotency keys are workspace-level and stay.

- **The group moves as a unit.** Accounts linked by a transfer (from / to / fee), a refund whose account differs from its
  purchase's, or a debt and the accounts of its payments cannot be separated. The caller names one account; the preview returns
  the group (with why each account is in it) and `MoveAccounts` needs exactly that list, else `FAILED_PRECONDITION` with reason
  `group_incomplete` and `missing_ids`.
- **Owner rule.** Only the owner of every account in the group may move it (`not_owner` blocker). The caller must belong to both
  workspaces (a non-member of the target gets NOT_FOUND). Arriving in a personal workspace the accounts are `private`; in a family
  one the caller picks `private` (default), `restricted` or, as a manager of the target, `shared`. Grants of users who are not
  members of the target are dropped (all of them for a personal target or `shared`).
- **Categories** are mapped, never shared: by `system_key`, else by kind and name (archived ones too), else created in the target
  with their icon, colour, names (a name taken by another mapped category gets a ` (2)` suffix). Debt payments' interest and fee
  categories follow the same map.
- `paid_by` of a moved transaction is kept as stored, even when that user is not a member of the target.

**Why V59.** Every child row carries `workspace_id` and is bound by composite foreign keys, and ledger entries are immutable. V59
makes the `finance_*` foreign keys that include `workspace_id` `DEFERRABLE INITIALLY IMMEDIATE` (normal writes are checked at
once, as before) and lets `finance_ledger_immutable()` accept an UPDATE that changes only `workspace_id`, and only while the
transaction-local setting `finance.account_move` is `on`. The move sets both (`set_config(..., true)`, `SET CONSTRAINTS ALL
DEFERRED`) in one transaction; the keys and the split-sum triggers are checked at commit. A test checks an ordinary update of a
ledger entry is still refused.

Out of scope: copying, moving without the history, moving other members' accounts, moving budgets or settings.

## Realtime

A device learns that another one (or another member of the workspace) changed something without a reload.
`StreamEvents` (`GET /api/finance/workspaces/{id}/events`, SSE through the gateway, rule `finance:ledger:read`) sends
`ready` first, then one message per change with an `entity` hint (`accounts | ledger | categories | budgets | debts |
savings | settings`) and a heartbeat every 25 s. **No data travels on the bus**: the device reads again through the normal
authorized calls, so the stream never leaks an amount.

- Every write RPC of `service.go` goes through `withWorkspaceWrite`, which publishes to `finance:ws:<workspace>` **after**
  the store has committed (a failed write publishes nothing; `MoveAccounts` publishes to both workspaces). A test fails when
  a write RPC is added without it.
- The bus is Redis pub/sub (`gocommon/realtime`), so the replicas hear each other. Delivery is at most once: `ready` after a
  reconnect and the refetch on focus (web) cover what a disconnected device missed.
- Redis is optional: `REDIS_HOST`/`REDIS_PORT`/`REDIS_PASSWORD`; when it is not reachable at start finance logs a warning and
  runs without realtime (writes work, `StreamEvents` answers `stream_unavailable`).
- An event reveals that *something* changed in a workspace, also in another member's private account (the device refetches
  and sees nothing new).

## Notifications

Finance says *what happened and to whom*; delivery, channel, language and each user's own preferences are courier's
(`gocommon/notifyclient`, catalog `courier/internal/catalog/event_types.yaml`, category `finance`). Two layers of control
exist: the **workspace switch** (owner or admin, `Settings.notifications`, screen *Settings* of the money app) and the
**user's preference** per category in courier. A switch that is off means the kind is **never sent**.

| Event (courier type) | When | To | Channels | Switch (default) |
|---|---|---|---|---|
| `finance.budget_warning` / `finance.budget_exceeded` | after a write that changes spending (transactions, refunds, transfers with a fee, debt payments), the **current month** reaches 80 % / 100 % of the workspace budget or of a category budget | all members | in-app, push | `budget` (on) |
| `finance.debt_due` | hourly job: an open debt (not voided, something outstanding) is due in 1-3 days (`soon`), today, or overdue | members who can see the debt's account | e-mail, in-app, push | `debt_due` (on) |
| `finance.planned_due` | hourly job: a planned transaction (not voided, still planned) is due on its day (`state = due`) and once more when it is overdue (a later day, still planned) | members who can see an account of it | e-mail, in-app, push | `planned_due` (on) |
| `finance.savings_reminder` | job (`monthly` on the goal's reminder day, `deadline` within 7 days of the target date, `overdue` once it passed, `behind` the first time per month the goal is behind its plan) and after the write that completes a goal (`completed`) | members who can **contribute** to the goal (`completed`: who can **see** it); never beyond the goal's visibility | e-mail, in-app, push | `savings` (on) |
| `finance.account_access` | `SetAccountAccess` added, changed or removed a user's level (not the caller) | that user (also if they made the change) | in-app, push | `account_access` (on) |
| `finance.member_activity` | a member creates a transaction or transfer on **shared** account(s) of a family workspace (a private account never leaks; a transfer needs both accounts shared; a planned one is announced when it is completed) | every member (the actor too), grouped in a 15 min digest per actor | in-app, push | `member_activity` (**off**) |

- **Same numbers as the UI**: the budget check reads `monthBudget` (`rulesAt` + `spentByCategory`), the code `ListBudgets` uses
  (family overview scope), so a private account outside the overview never counts.
- **No repeats**: an alert is claimed in `finance_notification_log (workspace_id, key, period)` with
  `INSERT ... ON CONFLICT DO NOTHING`; only the inserter sends, so replicas and restarts send once. Keys:
  `budget:<category|total>:<80|100>:<budget amount>` / `YYYY-MM` (once per level per month; a changed amount can alert again; a jump
  from 70 % to 110 % sends "exceeded" only), `debt:<id>:<soon|today|overdue>` / due date, `access:<account>:<user>:<level>:<account version>`,
  `activity:<transaction id>`. The same string, prefixed, is the idempotency key of the courier call. Rows are purged after 90 days.
- **Best effort**: sends run after the commit in a tracked goroutine (10 s timeout); a failure is logged and never fails or delays
  the write. If courier is down at that moment the alert is lost (the log row exists); there is no retry queue. Shutdown waits
  for the sends in flight.
- **Planned transactions due** (`Notifier.PlannedDue`, in the reminder loop after the debts, same `FINANCE_REMINDER_EVERY`): it only
  notifies, it never completes a transaction and never touches the ledger. Candidates come from `store.PlannedDueIDs` in pages of
  200 (keyset on id); each one is handled in its own database transaction that re-selects the row `FOR UPDATE SKIP LOCKED` (another
  worker holding it, or a row completed or voided meanwhile, is skipped), sends with the courier idempotency key
  `finance:<workspace>:planned:<id>:<due|overdue>` and then sets `due_notified_at` / `overdue_notified_at`. A failed send rolls back,
  is logged and the loop goes on; the row is retried at the next run. A missed due day goes straight to `overdue`. These columns
  (not `finance_notification_log`, which is purged after 90 days) keep it from notifying twice. "Today" is the workspace's time zone.
- **Savings reminders** (`Notifier.SavingsReminders`, after `PlannedDue` in the reminder loop): `store.SavingsReminders` evaluates the active, not complete goals
  in the time zone of their workspace; each (goal, state, period) is claimed in `finance_notification_log` (key `savings:<goal>:<state>`, period
  `YYYY-MM` for `monthly` / `behind`, the target date for `deadline` / `overdue`) and the same string is the courier key, like the debts (best effort).
  `completed` is sent by `Notifier.SavingsCompleted` after the write (period = the completion time: a goal that is reopened and completed again is announced again).
- **"Today" of a debt due date** still uses `FINANCE_REMINDER_TZ` (default `Asia/Ho_Chi_Minh`), not the workspace time zone.
- **Configuration**: `FINANCE_COURIER_TARGET` (empty = no notifications, like no Redis = no realtime), `FINANCE_COURIER_TOKEN_FILE`
  (projected ServiceAccount token, audience `courier`; `application:finance` must be in `COURIER_AUTH_ALLOWED`),
  `FINANCE_COURIER_INSECURE` (default true), `FINANCE_WEB_ORIGIN` (links), `FINANCE_REMINDER_EVERY` (default 1h).
- Deploy **courier first** (its catalog): an unknown event type is rejected `event_type_unknown` (logged, harmless).

## Loans paid monthly

A debt can carry loan terms (`finance_debts.loan_*`, V83); without them it works as before. The schedule
(`finance_debt_schedule`) is derived: `store.Replay` (pure, `loan_schedule.go`) rebuilds it from the terms and the payments
made after `loan_base_at`, and the store writes it again whenever a payment, a void, an adjustment, a rate change or the
working-day flag changes. It is only a suggestion for the payment form; the ledger is untouched (principal = transfer, interest
and fee = one expense/income).

- Methods: `equal_principal`, `flat`, `annuity`, `interest_only`; grace periods pay interest only; a fee per period; the interest
  of the first period can be by days (`prorate_first_period`).
- Rate: initial `rate_bps` plus `finance_debt_rate_steps`; a change applies from the first period that starts on or after its day
  (`SetDebtRate`/`DeleteDebtRate`); paid periods keep their numbers, annuity recomputes the payment.
- Payments: `schedule_seq` pays that period (and the earlier ones not done, and later ones already due); a payment for no period is a
  prepayment as a whole. The principal above the periods is a prepayment with `recompute` (the balance is split again) or `offset`
  (no principal until the prepaid amount is used up; not for `flat`). Principal = balance settles the loan.
- Existing loans: by contract (`from_contract`, `paid_periods`, optional balance told by the bank) or by remaining balance only.
  `ConvertDebtToLoan` turns a debt into a loan (earlier payments stay history; voiding one is `loan_payment_before_conversion`);
  `RemoveDebtLoan` goes back. For an existing debt without payments the balance given wins and `paid_before_minor` follows.
- Working days: `next_business_day` moves every due date (the periods, and `due_on` of a plain debt) like the installments; the
  calendar is asked before the transaction opens.
- Reminders (`DueDebts`) use the first period not done (date, what is left of it, `period` "5/240"). The overview has
  `upcoming_debts` and `overdue_debts` follows the periods. `debt_rate_changed` and `debt_payment` tell the other members.
- Deviations: the typed V64 schedule is deleted (not cancelled) when a debt is converted; no audit table exists, so the change of
  `paid_before_minor` is only visible in the debt itself.

## Setup (one time)

Commands use the [GitHub CLI](https://cli.github.com) (`gh auth login` first, with admin rights on the repositories). Package visibility and access are set in the GitHub UI (package settings).

1. **Create the repository** `huponx/finance` and push this folder (`git init`, `gh repo create huponx/finance --private --source . --push`). Until `protogen` has a tag with the `finance/v1` stubs, `go.mod` cannot resolve them: use the Go workspace of the monorepo (`go.work`), and pin the tag as soon as it exists (`go get github.com/huponx/protogen/go@<tag> && make tidy`).

2. **Publish `huponx/actions`**: merge it and make sure a release exists and the floating `v1` tag points to it (the workflows use `huponx/actions/...@v1`). Other repositories must be allowed to use its workflows:

   ```bash
   gh release list -R huponx/actions --limit 3                     # a release must exist
   gh api repos/huponx/actions/git/ref/tags/v1 --jq .object.sha    # v1 must exist
   # private repo only: share the actions with the other repositories of the owner
   gh api -X PUT repos/huponx/actions/actions/permissions/access -f access_level=user
   ```

3. **Token for `mm-deploy`**: `GITHUB_TOKEN` cannot open PRs in another repository. Pick one:

   ```bash
   # a) PAT (fine-grained, repository huponx/mm-deploy: Contents and Pull requests write)
   gh secret set BOT_TOKEN -R huponx/finance                        # paste the token

   # b) GitHub App installed on mm-deploy (Contents and Pull requests write)
   gh variable set DEPLOY_APP_ID -R huponx/finance --body "<app id>"
   gh secret set DEPLOY_APP_PRIVATE_KEY -R huponx/finance < app-private-key.pem
   ```

   The App takes precedence when `DEPLOY_APP_ID` is set; without it `BOT_TOKEN` is used.

4. **Optional**: Slack notification of deployment PRs (set `slack-channel` in `ci.yaml`):

   ```bash
   gh secret set SLACK_WEBHOOK_URL -R huponx/finance
   ```

5. **Workflow permissions** (packages and the staging pre-release need write):

   ```bash
   gh api -X PUT repos/huponx/finance/actions/permissions/workflow \
     -f default_workflow_permissions=write -F can_approve_pull_request_reviews=false
   ```

6. **GHCR packages**: after the first `main` run the packages `finance` and `charts/finance` exist. Link each to the repository (package settings, "Manage Actions access", role Write) and give the ArgoCD clusters pull access (public, or an image pull secret and an OCI repository credential in each ArgoCD). `go-application` must be readable from `oci://ghcr.io/huponx/charts`.

   ```bash
   gh api "/user/packages?package_type=container" --jq '.[].name'   # list the packages (use /orgs/<org>/packages for an org)
   ```

7. **Branch rulesets** for `main` (PR required, squash only, required checks of the `pr` flow, no force push or deletion) and for `release*` (same checks, merge or squash). Merge the workflows to `main` first, while `main` is unprotected: status checks only show up in the ruleset picker after they have run once. The check names are `pr / contract`, `pr / lint-test` and `pr / build / build (finance)`; confirm them with `gh pr checks <pr>` after the first PR run. The JSON of both rulesets and the commands to apply them are in [dictionary](../dictionary/README.md#setup-one-time) (step 7), with `finance` instead of `dictionary`.

8. **Database**: run the migrations of `db-migration` up to `V63` (`V54` finance core, `V56`-`V62` category names, indexes, account move, notification settings, planned transactions, `V63` savings goals) *before* the first deployment, and `V93` / `V94` (no foreign key to identity or workspace, the guards without a workspace lookup). Finance reads no table of the workspace service. The database user is the one of identity (`postgres-data-rw-credentials`); no new Secret is needed. Every later release that adds a `V*.sql` needs it applied first (the savings goals need `V63`).

9. **Identity: the client, the policies and the permissions.**
   - The OAuth client `finance` (confidential, resource `finance`, roles `service_registrar`, `workspace_directory_reader`, `user_directory` and `identity_user_purger`, grants `client_credentials` and `urn:ietf:params:oauth:grant-type:token-exchange`) and the exchange policies `gatekeeper -> finance` (max depth 1), `finance -> workspace` (max depth 2: the token of gatekeeper already has one actor) and `finance -> identity` (max depth 1) are in the `SETUP_CONFIG` of `mm-deploy` `applications/<env>/identity.yaml`. The setup Job only adds policies: switch `setup.enabled` on for one sync, then off again.
   - Its secret is the Secret `finance-client` (key `secret`), created with the others by `make identity-secrets` in `mm-ansible` (`k8s_secrets`), and mounted as `FINANCE_CLIENT_SECRET`. The Redis Secret `redis-local-credentials` and `postgres-data-rw-credentials` already exist.
   - At start finance registers its permissions (`finance:ledger:read`, `finance:ledger:write`, `finance:settings:write`) with identity; give them to the roles of the users (Roles in the admin app). Until identity has them the pod is not ready.

10. **TLS and courier**:
    - the certificate of the gRPC port is `mm-deploy/infra-services/<env>/certificates/finance.yaml` (cert-manager writes the Secret `finance-grpc-tls`; apply it before the first sync);
    - notifications go through courier: add `system:serviceaccount:application:finance` to `COURIER_AUTH_ALLOWED` in `applications/<env>/courier.yaml`, and **deploy courier first** (its catalog must know `finance.savings_reminder` and the other `finance.*` events);
    - `FINANCE_WEB_ORIGIN` is the origin of the money app (links of the notifications).

11. **`mm-deploy`**:

    ```bash
    gh repo edit huponx/mm-deploy --enable-auto-merge --delete-branch-on-merge
    gh label create automerge -R huponx/mm-deploy --color 0E8A16 --description "Merge automatically when checks pass" || true
    ```

    - required checks on `main`: `ci`, `diff`, `cve`, `pr-title`;
    - `applications/<env>/finance.yaml` exists with the placeholder `targetRevision: "0.0.0"`: set it to the version published by the first run of the `main` flow (later versions come from the deployment PRs); check `FINANCE_ISSUER`, the workspace and identity addresses and the database settings.

12. **gatekeeper and the web app**: the routes `/api/finance/...` and the upstream `finance` are part of the gatekeeper release (`gatekeeper/routes.yaml`, rebuild `descriptors.binpb` with `make descriptors`). Release order: `db-migration`, `courier`, `finance`, `gatekeeper`, then the `money` web app.

13. **Environments**: staging is `enabled: false` in `.github/config/ci.yaml`; remove that line once its ArgoCD and `applications/staging` exist. For production add `reviewers` and keep `automerge` off.

14. **Verify**:

    ```bash
    gh secret list -R huponx/finance && gh variable list -R huponx/finance
    gh run list -R huponx/finance --workflow main.yml --limit 1       # after a merge into main
    gh pr list -R huponx/mm-deploy --label automerge                  # the dev deployment PR
    kubectl -n application get pods -l app.kubernetes.io/name=finance  # ready once the permissions are registered
    ```

## Development

```sh
make test      # FINANCE_TEST_POSTGRES_URL=$(TEST_DB): the tests need db-migration at V61 or later
               # FINANCE_TEST_REDIS_URL (optional): the realtime tests are skipped without it
make run
```

The tests create their own users and workspaces and delete what they made. The CI workflows in `.github/` are inert until
this folder is a repository of its own.

## System categories and installments on working days

- **System categories are shared** (V71, V72): the default categories are rows without a workspace (`workspace_id IS NULL`,
  `system_key` set) that every workspace uses; nothing is copied into a workspace. A workspace can hide one
  (`finance_workspace_hidden_categories`) and name it per language (`finance_category_names` with a `workspace_id`); name, icon,
  colour and kind are the administrator's (`PutSystemCategory`, permission `finance:system:write`, admin app page Money).
  A protected one (transfer fee, loan interest/fee, interest/fees received) cannot be hidden, merged or retired. The splits keep
  a plain foreign key plus a trigger: the category belongs to the workspace of the transaction or is shared, and has its kind.
  V72 moved the old copies: untouched copies became the shared rows everywhere they were used (amounts per category do not
  change); a copy that was renamed or restyled stayed as an ordinary category of its workspace and the shared one is hidden there.
- **Installments on working days** (V69): a plan has `next_business_day` (default off, editable: the periods that are not
  paid, charged or historical are recomputed). The days off come from the calendar service (`FINANCE_CALENDAR_ADDR`, called on
  behalf of the user; without it only Saturday and Sunday count) for the country of the workspace (`finance_settings.country`,
  guessed from the time zone and the currency until chosen). The nominal date is always `first_due_on` + n months, so a shifted
  date never moves the next ones. An answer from a calendar without entries for a year of the schedule sets `calendar_incomplete`.
