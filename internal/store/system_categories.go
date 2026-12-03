package store

import (
	"context"
	"regexp"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// The system categories are rows without a workspace (V71): every workspace uses the same ones. An administrator keeps
// them; a workspace can only hide one and name it per language (categories.go).

var systemKey = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

const systemCols = `c.id::text, c.system_key, c.kind, c.name, c.icon, c.colour, c.position, c.protected, c.archived_at IS NOT NULL, c.version,
	COALESCE((SELECT jsonb_object_agg(n.locale, n.name) FROM finance_category_names n WHERE n.category_id = c.id AND n.workspace_id IS NULL), '{}'::jsonb)`

func scanSystemCategory(row pgx.Row) (*financev1.SystemCategory, error) {
	var c financev1.SystemCategory
	var kind string
	if err := row.Scan(&c.Id, &c.Key, &kind, &c.Name, &c.Icon, &c.Colour, &c.Position, &c.Protected, &c.Archived, &c.Version, &c.Names); err != nil {
		return nil, err
	}
	c.Kind = kindEnum(kind)
	return &c, nil
}

func loadSystemCategory(ctx context.Context, tx pgx.Tx, key string, lock bool) (*financev1.SystemCategory, error) {
	q := `SELECT ` + systemCols + ` FROM finance_categories c WHERE c.workspace_id IS NULL AND c.system_key = $1`
	if lock {
		q += ` FOR UPDATE OF c`
	}
	c, err := scanSystemCategory(tx.QueryRow(ctx, q, key))
	if err != nil {
		return nil, notFoundOr(err, "system category")
	}
	return c, nil
}

// ListSystemCategories lists the system categories, by kind and position.
func (s *Store) ListSystemCategories(ctx context.Context, _ *financev1.ListSystemCategoriesRequest) (*financev1.ListSystemCategoriesResponse, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+systemCols+` FROM finance_categories c WHERE c.workspace_id IS NULL ORDER BY c.kind DESC, c.position, lower(c.name), c.id`)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	out := &financev1.ListSystemCategoriesResponse{}
	for rows.Next() {
		c, err := scanSystemCategory(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		out.Categories = append(out.Categories, c)
	}
	return out, wrapDB(rows.Err())
}

// PutSystemCategory creates a system category (expected_version 0, a new key) or changes one. The key and the kind of an
// existing one never change; a protected one keeps being usable (it cannot be retired, see ArchiveSystemCategory).
func (s *Store) PutSystemCategory(ctx context.Context, req *financev1.PutSystemCategoryRequest) (*financev1.PutSystemCategoryResponse, error) {
	if !systemKey.MatchString(req.GetKey()) {
		return nil, invalid("the key is 2 to 32 characters: a-z, 0-9 and _, starting with a letter")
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
	if req.GetPosition() < 0 || req.GetPosition() > 10_000 {
		return nil, invalid("the position is from 0 to 10000")
	}
	var out *financev1.PutSystemCategoryResponse
	err = s.tx(ctx, func(tx pgx.Tx) error {
		if req.GetExpectedVersion() == 0 {
			kind := kindName(req.GetKind())
			if kind == "" {
				return invalid("choose income or expense")
			}
			if _, err := tx.Exec(ctx, `INSERT INTO finance_categories (workspace_id, kind, name, icon, colour, system_key, position) VALUES (NULL, $1, $2, $3, $4, $5, $6)`,
				kind, name, req.GetIcon(), req.GetColour(), req.GetKey(), req.GetPosition()); err != nil {
				return err
			}
		} else {
			c, err := loadSystemCategory(ctx, tx, req.GetKey(), true)
			if err != nil {
				return err
			}
			if c.Version != req.GetExpectedVersion() {
				return stale(c.Version)
			}
			if _, err := tx.Exec(ctx, `UPDATE finance_categories SET name = $2, icon = $3, colour = $4, position = $5, version = version + 1 WHERE id = $1::uuid`,
				c.Id, name, req.GetIcon(), req.GetColour(), req.GetPosition()); err != nil {
				return err
			}
		}
		c, err := loadSystemCategory(ctx, tx, req.GetKey(), false)
		if err != nil {
			return err
		}
		if err := writeNames(ctx, tx, c.Id, names); err != nil {
			return err
		}
		c, err = loadSystemCategory(ctx, tx, req.GetKey(), false)
		out = &financev1.PutSystemCategoryResponse{Category: c}
		return err
	})
	return out, err
}

// ArchiveSystemCategory retires a system category: no workspace can pick it for a new transaction, what used it keeps
// showing it. A protected one cannot be retired. Idempotent by state.
func (s *Store) ArchiveSystemCategory(ctx context.Context, req *financev1.ArchiveSystemCategoryRequest) (*financev1.ArchiveSystemCategoryResponse, error) {
	var out *financev1.ArchiveSystemCategoryResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		c, err := loadSystemCategory(ctx, tx, req.GetKey(), true)
		if err != nil {
			return err
		}
		if c.Archived {
			out = &financev1.ArchiveSystemCategoryResponse{Category: c, AlreadyApplied: true}
			return nil
		}
		if c.Protected {
			return precondition(ReasonSystemCategory, "the server needs this system category: it cannot be retired")
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_categories SET archived_at = now(), version = version + 1 WHERE id = $1::uuid`, c.Id); err != nil {
			return err
		}
		c, err = loadSystemCategory(ctx, tx, req.GetKey(), false)
		out = &financev1.ArchiveSystemCategoryResponse{Category: c}
		return err
	})
	return out, err
}

// RestoreSystemCategory brings a retired system category back. Idempotent by state.
func (s *Store) RestoreSystemCategory(ctx context.Context, req *financev1.RestoreSystemCategoryRequest) (*financev1.RestoreSystemCategoryResponse, error) {
	var out *financev1.RestoreSystemCategoryResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		c, err := loadSystemCategory(ctx, tx, req.GetKey(), true)
		if err != nil {
			return err
		}
		if !c.Archived {
			out = &financev1.RestoreSystemCategoryResponse{Category: c, AlreadyApplied: true}
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_categories SET archived_at = NULL, version = version + 1 WHERE id = $1::uuid`, c.Id); err != nil {
			return err
		}
		c, err = loadSystemCategory(ctx, tx, req.GetKey(), false)
		out = &financev1.RestoreSystemCategoryResponse{Category: c}
		return err
	})
	return out, err
}
