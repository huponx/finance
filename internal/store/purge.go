package store

import (
	"context"
	"fmt"

	"github.com/huponx/gocommon/identityclient"
	"github.com/jackc/pgx/v5"
)

// The data of a deleted account (identity DeleteUser is soft: it sets deleted_at). No foreign key leads from finance to
// identity_users any more, so nothing cascades: PurgeDeletedUsers takes the work list from identity, PurgeUser cleans
// what finance holds for one user and the service marks it done (MarkUserPurged), after which identity may delete the
// row of the user once every service did.
//
// What happens to each column that holds a user id (decided here, once):
//
//	owner_user_id (accounts, savings goals)      set to NULL: a shared one stays as it is; a private or restricted one must have an
//	                                             owner unless archived (CHECK), so it is archived (history and balance stay readable
//	                                             to the managers of the workspace, like an account whose owner left)
//	granted_by (account and goal access)         set to NULL
//	user_id (account and goal access)            deleted: a grant to somebody who no longer exists
//	finance_user_usage (user_id, or payer)       deleted: the "last used" habits of the user, and the user as a payer of others' habits
//	finance_idempotency_keys.user_id             deleted: keys of the user's retries
//	created_by / paid_by / posted_by (accounts,  KEPT: they are history of the workspace (who paid, who posted a ledger entry),
//	transactions, debts, payments, ledger,       an id of a user that no longer exists; the ledger is immutable anyway. The id is
//	savings entries, plans, budget rules)        resolved to a name by identity, which answers "unknown" for it
const purgeService = "finance"

// PurgeUser removes or detaches what finance holds for one deleted user, in one transaction (a user has few rows here:
// no batching needed). Idempotent.
func (s *Store) PurgeUser(ctx context.Context, userID string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		for _, q := range []string{
			// a private or restricted one must have an owner unless it is archived (CHECK): it is archived with the owner removed
			`UPDATE finance_accounts SET owner_user_id = NULL, version = version + 1,
				archived_at = CASE WHEN visibility = 'shared' THEN archived_at ELSE COALESCE(archived_at, now()) END
				WHERE owner_user_id = $1`,
			`UPDATE finance_savings_goals SET owner_user_id = NULL, version = version + 1,
				archived_at = CASE WHEN visibility = 'shared' THEN archived_at ELSE COALESCE(archived_at, now()) END
				WHERE owner_user_id = $1`,
			`UPDATE finance_account_access SET granted_by = NULL WHERE granted_by = $1`,
			`UPDATE finance_savings_goal_access SET granted_by = NULL WHERE granted_by = $1`,
			`DELETE FROM finance_account_access WHERE user_id = $1`,
			`DELETE FROM finance_savings_goal_access WHERE user_id = $1`,
			`DELETE FROM finance_user_usage WHERE user_id = $1 OR (kind = 'payer' AND subject_id = $1)`,
			`DELETE FROM finance_idempotency_keys WHERE user_id = $1`,
		} {
			if _, err := tx.Exec(ctx, q, userID); err != nil {
				return err
			}
		}
		return nil
	})
}

// PurgeDeletedUsers purges up to limit deleted users that finance has not marked yet and marks them. A user whose
// purge fails is skipped (the error of the first failure is returned after the rest were tried) and comes again at the
// next call. It returns how many users it purged.
func (s *Store) PurgeDeletedUsers(ctx context.Context, p identityclient.Purger, limit int) (int, error) {
	var first error
	done, after := 0, ""
	for done < limit {
		page, err := p.ListDeleted(ctx, purgeService, after, min(limit-done, 100))
		if err != nil {
			return done, err
		}
		if len(page) == 0 {
			break
		}
		for _, u := range page {
			after = u.ID
			if err := s.PurgeUser(ctx, u.ID); err != nil {
				first = firstErr(first, fmt.Errorf("purge user %s: %w", u.ID, err))
				continue
			}
			if err := p.MarkPurged(ctx, purgeService, u.ID, true); err != nil {
				first = firstErr(first, fmt.Errorf("mark user %s purged: %w", u.ID, err))
				continue
			}
			done++
		}
	}
	return done, first
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}
