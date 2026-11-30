package store

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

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

const catCols = `c.id::text, c.kind, c.name, c.icon, c.colour, c.archived_at IS NOT NULL, c.version, COALESCE(c.system_key, ''),
	COALESCE((SELECT jsonb_object_agg(n.locale, n.name) FROM finance_category_names n WHERE n.category_id = c.id), '{}'::jsonb)`

func scanCategory(row pgx.Row) (*financev1.Category, error) {
	var c financev1.Category
	var kind string
	if err := row.Scan(&c.Id, &kind, &c.Name, &c.Icon, &c.Colour, &c.Archived, &c.Version, &c.SystemKey, &c.Names); err != nil {
		return nil, err
	}
	c.Kind = kindEnum(kind)
	return &c, nil
}

func loadCategory(ctx context.Context, tx pgx.Tx, workspaceID, id string, lock bool) (*financev1.Category, error) {
	q := `SELECT ` + catCols + ` FROM finance_categories c WHERE c.workspace_id = $1 AND c.id::text = $2`
	if lock {
		q += ` FOR UPDATE`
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
	q := `SELECT ` + catCols + ` FROM finance_categories c WHERE c.workspace_id = $1`
	if req.GetIncludeArchived() == 0 {
		q += ` AND c.archived_at IS NULL`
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
	if _, err := tx.Exec(ctx, `DELETE FROM finance_category_names WHERE category_id = $1::uuid AND NOT (locale = ANY($2))`, id, locales); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO finance_category_names (category_id, locale, name) SELECT $1::uuid, l, n FROM unnest($2::text[], $3::text[]) AS t (l, n)
		ON CONFLICT (category_id, locale) DO UPDATE SET name = EXCLUDED.name`, id, locales, values)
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
		if _, err := tx.Exec(ctx, `UPDATE finance_categories SET archived_at = now(), version = version + 1 WHERE id = $1::uuid`, c.Id); err != nil {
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
		if _, err := tx.Exec(ctx, `UPDATE finance_categories SET archived_at = NULL, version = version + 1 WHERE id = $1::uuid`, c.Id); err != nil {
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
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM finance_transaction_splits WHERE category_id = $1::uuid`, from.Id).Scan(&n); err != nil {
			return err
		}
		moved = int32(n)
		if _, err := tx.Exec(ctx, `UPDATE finance_transaction_splits b SET amount_minor = b.amount_minor + x.amount_minor
			FROM finance_transaction_splits x WHERE x.category_id = $1::uuid AND b.category_id = $2::uuid AND x.transaction_id = b.transaction_id`, from.Id, into.Id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM finance_transaction_splits x USING finance_transaction_splits b
			WHERE x.category_id = $1::uuid AND b.category_id = $2::uuid AND x.transaction_id = b.transaction_id`, from.Id, into.Id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_transaction_splits SET category_id = $2::uuid WHERE category_id = $1::uuid`, from.Id, into.Id); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &financev1.ReassignCategoryResponse{SplitsMoved: moved}, nil
}

// categoryBySystemKey finds the category of the workspace by its system key (it survives a rename), creating the default
// (English name, key) when the workspace never had it. A category that exists but is archived is returned as it is: the
// caller decides.
func categoryBySystemKey(ctx context.Context, tx pgx.Tx, workspaceID, kind, key string) (id string, archived bool, err error) {
	for _, c := range systemCategories {
		if c.Key != key {
			continue
		}
		// A user category that took the default name (the default was deleted, then the name reused) adopts the key.
		if _, err := tx.Exec(ctx, `UPDATE finance_categories SET system_key = $4 WHERE workspace_id = $1 AND kind = $2 AND lower(name) = lower($3) AND system_key IS NULL
			AND NOT EXISTS (SELECT 1 FROM finance_categories WHERE workspace_id = $1 AND system_key = $4)`, workspaceID, c.Kind, c.Name, key); err != nil {
			return "", false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO finance_categories (workspace_id, kind, name, system_key) SELECT $1, $2, $3, $4
			WHERE NOT EXISTS (SELECT 1 FROM finance_categories WHERE workspace_id = $1 AND system_key = $4) ON CONFLICT DO NOTHING`,
			workspaceID, c.Kind, c.Name, key); err != nil {
			return "", false, err
		}
	}
	err = tx.QueryRow(ctx, `SELECT id::text, archived_at IS NOT NULL FROM finance_categories WHERE workspace_id = $1 AND kind = $2 AND system_key = $3`,
		workspaceID, kind, key).Scan(&id, &archived)
	return id, archived, err
}

var _ = time.Second
