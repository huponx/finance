package store

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/huponx/gocommon/apperror"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

func kindName(k financev1.CategoryKind) string {
	switch k {
	case financev1.CategoryKind_CATEGORY_KIND_INCOME:
		return "income"
	case financev1.CategoryKind_CATEGORY_KIND_EXPENSE:
		return "expense"
	}
	return ""
}

func kindEnum(k string) financev1.CategoryKind {
	switch k {
	case "income":
		return financev1.CategoryKind_CATEGORY_KIND_INCOME
	case "expense":
		return financev1.CategoryKind_CATEGORY_KIND_EXPENSE
	}
	return financev1.CategoryKind_CATEGORY_KIND_UNSPECIFIED
}

// catCols are the columns of a category as a workspace sees it; $1 is the workspace. A system category is shared (no workspace):
// it counts as archived when an administrator retired it or this workspace hid it, `names` are the names this workspace gave it
// and `system_names` the names of the administrator. A category of the workspace has its own names and no system names.
const catCols = `c.id::text, c.kind, c.name, c.icon, c.colour,
	(c.archived_at IS NOT NULL OR EXISTS (SELECT 1 FROM finance_workspace_hidden_categories h WHERE h.category_id = c.id AND h.workspace_id = $1)),
	c.version, COALESCE(c.system_key, ''),
	COALESCE((SELECT jsonb_object_agg(n.locale, n.name) FROM finance_category_names n
		WHERE n.category_id = c.id AND n.workspace_id IS NOT DISTINCT FROM (CASE WHEN c.workspace_id IS NULL THEN $1::uuid END)), '{}'::jsonb),
	COALESCE((SELECT jsonb_object_agg(n.locale, n.name) FROM finance_category_names n
		WHERE n.category_id = c.id AND n.workspace_id IS NULL AND c.workspace_id IS NULL), '{}'::jsonb),
	c.protected`

// visibleSQL is what a workspace sees ($1): its own categories and the system ones.
const visibleSQL = `(c.workspace_id = $1 OR c.workspace_id IS NULL)`

func scanCategory(row pgx.Row) (*financev1.Category, error) {
	var c financev1.Category
	var kind string
	if err := row.Scan(&c.Id, &kind, &c.Name, &c.Icon, &c.Colour, &c.Archived, &c.Version, &c.SystemKey, &c.Names, &c.SystemNames, &c.Protected); err != nil {
		return nil, err
	}
	c.Kind = kindEnum(kind)
	return &c, nil
}

func loadCategory(ctx context.Context, tx pgx.Tx, workspaceID, id string, lock bool) (*financev1.Category, error) {
	q := `SELECT ` + catCols + ` FROM finance_categories c WHERE ` + visibleSQL + ` AND c.id::text = $2`
	if lock {
		q += ` FOR UPDATE OF c`
	}
	c, err := scanCategory(tx.QueryRow(ctx, q, workspaceID, id))
	if err != nil {
		return nil, notFoundOr(err, "category")
	}
	return c, nil
}

func requireManager(a Actor, what string) error {
	if !a.Manager() {
		return apperrorDenied("only an owner or an admin " + what)
	}
	return nil
}

// ListCategories lists the categories; archived ones on request.
func (s *Store) ListCategories(ctx context.Context, a Actor, req *financev1.ListCategoriesRequest) (*financev1.ListCategoriesResponse, error) {
	q := `SELECT ` + catCols + ` FROM finance_categories c WHERE ` + visibleSQL
	if req.GetIncludeArchived() == 0 {
		q += ` AND c.archived_at IS NULL AND NOT EXISTS (SELECT 1 FROM finance_workspace_hidden_categories h WHERE h.category_id = c.id AND h.workspace_id = $1)`
	}
	q += ` ORDER BY c.kind DESC, lower(c.name), c.id`
	rows, err := s.pool.Query(ctx, q, a.WorkspaceID)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	out := &financev1.ListCategoriesResponse{}
	for rows.Next() {
		c, err := scanCategory(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		out.Categories = append(out.Categories, c)
	}
	return out, wrapDB(rows.Err())
}

// SupportedLocales are the languages a category can be named in. A new language: add its code here and a JSON file in
// the web app.
var SupportedLocales = map[string]bool{"en": true, "vi": true}

// cleanNames validates the names per language: a supported locale, 1 to 100 characters; an empty value is dropped.
func cleanNames(in map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(in))
	for locale, n := range in {
		if !SupportedLocales[locale] {
			return nil, invalid("the language " + locale + " is not supported")
		}
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if utf8.RuneCountInString(n) > 100 {
			return nil, invalid("a name must have 1 to 100 characters")
		}
		out[locale] = n
	}
	return out, nil
}

// writeNames replaces the names per language of a category.
func writeNames(ctx context.Context, tx pgx.Tx, id string, names map[string]string) error {
	locales := make([]string, 0, len(names))
	values := make([]string, 0, len(names))
	for l, n := range names {
		locales = append(locales, l)
		values = append(values, n)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM finance_category_names WHERE category_id = $1::uuid AND workspace_id IS NULL AND NOT (locale = ANY($2))`, id, locales); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO finance_category_names (category_id, locale, name) SELECT $1::uuid, l, n FROM unnest($2::text[], $3::text[]) AS t (l, n)
		ON CONFLICT (category_id, locale) WHERE workspace_id IS NULL DO UPDATE SET name = EXCLUDED.name`, id, locales, values)
	return err
}

// writeWorkspaceNames replaces the names per language that a workspace gave a system category.
func writeWorkspaceNames(ctx context.Context, tx pgx.Tx, workspaceID, id string, names map[string]string) error {
	locales := make([]string, 0, len(names))
	values := make([]string, 0, len(names))
	for l, n := range names {
		locales = append(locales, l)
		values = append(values, n)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM finance_category_names WHERE category_id = $1::uuid AND workspace_id = $2 AND NOT (locale = ANY($3))`, id, workspaceID, locales); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO finance_category_names (category_id, locale, name, workspace_id) SELECT $1::uuid, l, n, $4 FROM unnest($2::text[], $3::text[]) AS t (l, n)
		ON CONFLICT (category_id, locale, workspace_id) WHERE workspace_id IS NOT NULL DO UPDATE SET name = EXCLUDED.name`, id, locales, values, workspaceID)
	return err
}

var iconKey = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// cleanLook checks an icon or a colour: empty, or a key (the web decides which keys it can draw).
func cleanLook(what, v string) error {
	if v != "" && !iconKey.MatchString(v) {
		return invalid("the " + what + " must be empty or 1 to 32 characters of a-z, 0-9 and -")
	}
	return nil
}

func cleanCategory(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 {
		return "", invalid("the name must have 1 to 100 characters")
	}
	return name, nil
}

// CreateCategory creates a category. A name is unique per kind in the workspace, archived ones included.
func (s *Store) CreateCategory(ctx context.Context, a Actor, req *financev1.CreateCategoryRequest) (*financev1.CreateCategoryResponse, error) {
	if err := requireManager(a, "creates categories"); err != nil {
		return nil, err
	}
	kind := kindName(req.GetKind())
	if kind == "" {
		return nil, invalid("choose income or expense")
	}
	name, err := cleanCategory(req.GetName())
	if err != nil {
		return nil, err
	}
	for what, v := range map[string]string{"icon": req.GetIcon(), "colour": req.GetColour()} {
		if err := cleanLook(what, v); err != nil {
			return nil, err
		}
	}
	names, err := cleanNames(req.GetNames())
	if err != nil {
		return nil, err
	}
	var out *financev1.CreateCategoryResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		// the unique index of the workspace does not see the system categories: a name is taken by them too
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM finance_categories WHERE workspace_id IS NULL AND kind = $1 AND lower(name) = lower($2))`, kind, name).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return apperror.AlreadyExists("a system category has that name").WithReason(ReasonNameTaken)
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO finance_categories (workspace_id, kind, name, icon, colour) VALUES ($1, $2, $3, $4, $5) RETURNING id::text`,
			a.WorkspaceID, kind, name, req.GetIcon(), req.GetColour()).Scan(&id); err != nil {
			return err
		}
		if err := writeNames(ctx, tx, id, names); err != nil {
			return err
		}
		c, err := loadCategory(ctx, tx, a.WorkspaceID, id, false)
		out = &financev1.CreateCategoryResponse{Category: c}
		return err
	})
	return out, err
}

// UpdateCategory changes the name, the names per language (replaced as a whole), icon or colour; the kind never changes.
func (s *Store) UpdateCategory(ctx context.Context, a Actor, req *financev1.UpdateCategoryRequest) (*financev1.UpdateCategoryResponse, error) {
	if err := requireManager(a, "edits categories"); err != nil {
		return nil, err
	}
	name, err := cleanCategory(req.GetName())
	if err != nil {
		return nil, err
	}
	for what, v := range map[string]string{"icon": req.GetIcon(), "colour": req.GetColour()} {
		if err := cleanLook(what, v); err != nil {
			return nil, err
		}
	}
	names, err := cleanNames(req.GetNames())
	if err != nil {
		return nil, err
	}
	var out *financev1.UpdateCategoryResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		c, err := loadCategory(ctx, tx, a.WorkspaceID, req.GetCategoryId(), true)
		if err != nil {
			return err
		}
		if c.Version != req.GetExpectedVersion() {
			return stale(c.Version)
		}
		if c.SystemKey != "" {
			// a system category is shared: the workspace can only name it per language
			if name != c.Name || req.GetIcon() != c.Icon || req.GetColour() != c.Colour {
				return precondition(ReasonSystemCategory, "only an administrator changes a system category; a workspace can give it names per language")
			}
			if err := writeWorkspaceNames(ctx, tx, a.WorkspaceID, c.Id, names); err != nil {
				return err
			}
			got, err := loadCategory(ctx, tx, a.WorkspaceID, c.Id, false)
			out = &financev1.UpdateCategoryResponse{Category: got}
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_categories SET name = $2, icon = $3, colour = $4, version = version + 1 WHERE id = $1::uuid`,
			c.Id, name, req.GetIcon(), req.GetColour()); err != nil {
			return err
		}
		if err := writeNames(ctx, tx, c.Id, names); err != nil {
			return err
		}
		got, err := loadCategory(ctx, tx, a.WorkspaceID, c.Id, false)
		out = &financev1.UpdateCategoryResponse{Category: got}
		return err
	})
	return out, err
}

// ArchiveCategory hides a category from every picker and ends its budget rule from the current month; the past stays
// as it was. Idempotent by state.
func (s *Store) ArchiveCategory(ctx context.Context, a Actor, req *financev1.ArchiveCategoryRequest) (*financev1.ArchiveCategoryResponse, error) {
	if err := requireManager(a, "archives categories"); err != nil {
		return nil, err
	}
	var out *financev1.ArchiveCategoryResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		c, err := loadCategory(ctx, tx, a.WorkspaceID, req.GetCategoryId(), true)
		if err != nil {
			return err
		}
		if c.Archived {
			out = &financev1.ArchiveCategoryResponse{Category: c, AlreadyApplied: true}
			return nil
		}
		if err := s.lockBudgets(ctx, tx, a.WorkspaceID); err != nil {
			return err
		}
		if err := endRules(ctx, tx, a.WorkspaceID, c.Id, s.currentMonth()); err != nil {
			return err
		}
		if c.SystemKey != "" {
			// a system category is shared: this workspace hides it, nobody else is affected
			if err := requireHideable(ctx, tx, c.Id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO finance_workspace_hidden_categories (workspace_id, category_id) VALUES ($1, $2::uuid) ON CONFLICT DO NOTHING`, a.WorkspaceID, c.Id); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `UPDATE finance_categories SET archived_at = now(), version = version + 1 WHERE id = $1::uuid`, c.Id); err != nil {
			return err
		}
		got, err := loadCategory(ctx, tx, a.WorkspaceID, c.Id, false)
		out = &financev1.ArchiveCategoryResponse{Category: got}
		return err
	})
	return out, err
}

// RestoreCategory brings an archived category back (its old budget does not come back). Idempotent by state.
func (s *Store) RestoreCategory(ctx context.Context, a Actor, req *financev1.RestoreCategoryRequest) (*financev1.RestoreCategoryResponse, error) {
	if err := requireManager(a, "restores categories"); err != nil {
		return nil, err
	}
	var out *financev1.RestoreCategoryResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		c, err := loadCategory(ctx, tx, a.WorkspaceID, req.GetCategoryId(), true)
		if err != nil {
			return err
		}
		if !c.Archived {
			out = &financev1.RestoreCategoryResponse{Category: c, AlreadyApplied: true}
			return nil
		}
		if c.SystemKey != "" {
			var retired bool
			if err := tx.QueryRow(ctx, `SELECT archived_at IS NOT NULL FROM finance_categories WHERE id = $1::uuid`, c.Id).Scan(&retired); err != nil {
				return err
			}
			if retired {
				return precondition(ReasonSystemCategory, "an administrator retired this category: it cannot be brought back here")
			}
			if _, err := tx.Exec(ctx, `DELETE FROM finance_workspace_hidden_categories WHERE workspace_id = $1 AND category_id = $2::uuid`, a.WorkspaceID, c.Id); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `UPDATE finance_categories SET archived_at = NULL, version = version + 1 WHERE id = $1::uuid`, c.Id); err != nil {
			return err
		}
		got, err := loadCategory(ctx, tx, a.WorkspaceID, c.Id, false)
		out = &financev1.RestoreCategoryResponse{Category: got}
		return err
	})
	return out, err
}

// DeleteCategory deletes a category that was never used (no split, no budget rule); a used one is archived instead.
func (s *Store) DeleteCategory(ctx context.Context, a Actor, req *financev1.DeleteCategoryRequest) (*financev1.DeleteCategoryResponse, error) {
	if err := requireManager(a, "deletes categories"); err != nil {
		return nil, err
	}
	err := s.tx(ctx, func(tx pgx.Tx) error {
		c, err := loadCategory(ctx, tx, a.WorkspaceID, req.GetCategoryId(), true)
		if err != nil {
			return err
		}
		if c.SystemKey != "" {
			return precondition(ReasonSystemCategory, "a system category is shared by every workspace: hide it instead")
		}
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM finance_transaction_splits WHERE category_id = $1::uuid)
			OR EXISTS (SELECT 1 FROM finance_budget_rules WHERE category_id = $1::uuid)
			OR EXISTS (SELECT 1 FROM finance_debt_payments WHERE interest_category_id = $1::uuid OR fee_category_id = $1::uuid)`, c.Id).Scan(&used); err != nil {
			return err
		}
		if used {
			return precondition(ReasonCategoryInUse, "the category was used: archive it instead")
		}
		_, err = tx.Exec(ctx, `DELETE FROM finance_categories WHERE id = $1::uuid`, c.Id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &financev1.DeleteCategoryResponse{}, nil
}

// ReassignCategory merges the splits of a category into another of the same kind (an explicit, optional action; never
// part of a delete). A transaction that has both gets one split with the sum.
func (s *Store) ReassignCategory(ctx context.Context, a Actor, req *financev1.ReassignCategoryRequest) (*financev1.ReassignCategoryResponse, error) {
	if err := requireManager(a, "merges categories"); err != nil {
		return nil, err
	}
	if req.GetCategoryId() == req.GetIntoCategoryId() {
		return nil, invalid("choose another category")
	}
	var moved int32
	err := s.tx(ctx, func(tx pgx.Tx) error {
		from, err := loadCategory(ctx, tx, a.WorkspaceID, req.GetCategoryId(), true)
		if err != nil {
			return err
		}
		into, err := loadCategory(ctx, tx, a.WorkspaceID, req.GetIntoCategoryId(), true)
		if err != nil {
			return err
		}
		if from.Kind != into.Kind {
			return invalid("the categories must be of the same kind")
		}
		if into.Archived {
			return precondition(ReasonArchived, "the target category is archived")
		}
		// a system category is shared: only the splits of this workspace move, and the category is hidden here afterwards
		if from.SystemKey != "" {
			if err := requireHideable(ctx, tx, from.Id); err != nil {
				return err
			}
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM finance_transaction_splits WHERE category_id = $1::uuid AND workspace_id = $2`, from.Id, a.WorkspaceID).Scan(&n); err != nil {
			return err
		}
		moved = int32(n)
		if _, err := tx.Exec(ctx, `UPDATE finance_transaction_splits b SET amount_minor = b.amount_minor + x.amount_minor
			FROM finance_transaction_splits x WHERE x.category_id = $1::uuid AND b.category_id = $2::uuid AND x.transaction_id = b.transaction_id AND x.workspace_id = $3 AND b.workspace_id = $3`, from.Id, into.Id, a.WorkspaceID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM finance_transaction_splits x USING finance_transaction_splits b
			WHERE x.category_id = $1::uuid AND b.category_id = $2::uuid AND x.transaction_id = b.transaction_id AND x.workspace_id = $3 AND b.workspace_id = $3`, from.Id, into.Id, a.WorkspaceID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_transaction_splits SET category_id = $2::uuid WHERE category_id = $1::uuid AND workspace_id = $3`, from.Id, into.Id, a.WorkspaceID); err != nil {
			return err
		}
		if from.SystemKey != "" {
			if _, err := tx.Exec(ctx, `INSERT INTO finance_workspace_hidden_categories (workspace_id, category_id) VALUES ($1, $2::uuid) ON CONFLICT DO NOTHING`, a.WorkspaceID, from.Id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &financev1.ReassignCategoryResponse{SplitsMoved: moved}, nil
}

// requireHideable refuses a protected system category: the server finds it by its key (the fee of a transfer, the interest of
// a loan), so no workspace can take it away.
func requireHideable(ctx context.Context, tx pgx.Tx, id string) error {
	var protected bool
	if err := tx.QueryRow(ctx, `SELECT protected FROM finance_categories WHERE id = $1::uuid`, id).Scan(&protected); err != nil {
		return err
	}
	if protected {
		return precondition(ReasonSystemCategory, "the server needs this system category: it cannot be hidden or merged")
	}
	return nil
}

// categoryBySystemKey finds the system category by its key (it survives a rename). A category the workspace hid or an
// administrator retired is returned as it is: the caller decides.
func categoryBySystemKey(ctx context.Context, tx pgx.Tx, workspaceID, kind, key string) (id string, archived bool, err error) {
	err = tx.QueryRow(ctx, `SELECT c.id::text, c.archived_at IS NOT NULL OR EXISTS (SELECT 1 FROM finance_workspace_hidden_categories h WHERE h.category_id = c.id AND h.workspace_id = $1)
		FROM finance_categories c WHERE c.workspace_id IS NULL AND c.kind = $2 AND c.system_key = $3`, workspaceID, kind, key).Scan(&id, &archived)
	return id, archived, err
}

var _ = time.Second
