package store

import (
	"context"
	"errors"
	"time"

	"github.com/huponx/gocommon/businessday"
	"github.com/huponx/gocommon/calendarclient"
	"github.com/huponx/gocommon/country"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SetCalendar sets where the days off come from (the calendar service). Without it only the weekly days off
// Saturday and Sunday are known, which is also what a country without a calendar gets.
func (s *Store) SetCalendar(c calendarclient.Source) { s.calendar = c }

// Country is the country whose days off decide what a working day is for the workspace: the one it chose, else
// guessed from its time zone and currency, else empty.
func (s *Store) Country(ctx context.Context, workspaceID string) (string, error) {
	var c *string
	var cur, tz string
	err := s.pool.QueryRow(ctx, `SELECT country, currency, timezone FROM finance_settings WHERE workspace_id = $1`, workspaceID).Scan(&c, &cur, &tz)
	if errors.Is(err, pgx.ErrNoRows) {
		return country.Guess("VND", DefaultTimezone), nil
	}
	if err != nil {
		return "", wrapDB(err)
	}
	if c != nil && *c != "" {
		return *c, nil
	}
	return country.Guess(cur, tz), nil
}

// SetCountry chooses the country of the workspace.
func (s *Store) SetCountry(ctx context.Context, workspaceID, code string) error {
	code = country.Normalize(code)
	if !country.Valid(code) {
		return invalid("unknown country")
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO finance_settings (workspace_id, country) VALUES ($1, $2)
		ON CONFLICT (workspace_id) DO UPDATE SET country = EXCLUDED.country`, workspaceID, code)
	return wrapDB(err)
}

// dueShift asks the calendar once for the whole range of a schedule (from the first due date to the last one and a
// month more, enough for the longest run of days off) and returns the function that moves a date to a working day.
// incomplete is true when the calendar has no entry for a year of the range: only the weekly days off were known.
// A country the calendar does not know is treated like a year without entries.
func (s *Store) dueShift(ctx context.Context, workspaceID string, first time.Time, count int) (func(time.Time) time.Time, bool, error) {
	code, err := s.Country(ctx, workspaceID)
	if err != nil {
		return nil, false, err
	}
	if s.calendar == nil || code == "" {
		return businessday.Calendar{}.Next, true, nil
	}
	// the calendar service answers for at most 5 years at a time: a long schedule (a loan of 20 years) is asked in windows
	// of 4 years and the answers are put together
	end := addMonths(first, count).AddDate(0, 0, 31)
	var merged businessday.Calendar
	complete := true
	for from := first; !from.After(end); from = addMonths(from, 48) {
		to := addMonths(from, 48).AddDate(0, 0, -1)
		if to.After(end) {
			to = end
		}
		res, err := s.calendar.Calendar(ctx, code, from, to)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return businessday.Calendar{}.Next, true, nil
			}
			return nil, false, err
		}
		if from.Equal(first) {
			merged = res.Calendar
			merged.Holidays = map[businessday.Day]struct{}{}
			merged.Workdays = map[businessday.Day]struct{}{}
		}
		for d := range res.Calendar.Holidays {
			merged.Holidays[d] = struct{}{}
		}
		for d := range res.Calendar.Workdays {
			merged.Workdays[d] = struct{}{}
		}
		complete = complete && res.Complete
	}
	return merged.Next, !complete, nil
}
