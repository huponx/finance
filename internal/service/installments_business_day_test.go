package service

import (
	"context"
	"testing"
	"time"

	"github.com/huponx/gocommon/businessday"
	"github.com/huponx/gocommon/calendarclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
)

// merchantPlan makes the request a plain merchant plan paid upfront (the purchase is created with it).
func merchantPlan(e *tenv, ws string) func(*financev1.CreateInstallmentPlanRequest) {
	cat := e.cat(ws, "Home")
	return func(r *financev1.CreateInstallmentPlanRequest) {
		r.Imported, r.PaidCount, r.RemainingPrincipalMinor = false, 0, 0
		r.PlanType, r.CollectionMethod = byMerch, upfront
		r.CreatePurchase = &financev1.CreatePurchase{CategoryId: cat, OccurredOn: e.now.Format("2006-01-02")}
	}
}

func dueDates(p *financev1.InstallmentPlan) []string {
	out := make([]string, 0, len(p.Periods))
	for _, pr := range p.Periods {
		out = append(out, pr.DueOn)
	}
	return out
}

func sameDates(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("due dates %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("due dates %v, want %v", got, want)
		}
	}
}

// The workspace country is VN (the default time zone and currency), the calendar says 1 and 2 September 2026 are holidays
// and 6 September (a Sunday) is not special.
func businessDayEnv(t *testing.T) (*tenv, context.Context, string, string, *calendarclient.Fake) {
	e := newEnv(t)
	u, ctx := e.user("bd")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	cal := calendarclient.NewFake()
	cal.Set("VN", businessday.Calendar{Holidays: map[businessday.Day]struct{}{
		businessday.DayOf(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)): {},
		businessday.DayOf(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)): {},
	}}, true)
	e.st.SetCalendar(cal)
	return e, ctx, ws, c.Id, cal
}

func TestPlanWithoutTheOptionKeepsTheDates(t *testing.T) {
	e, ctx, ws, card, cal := businessDayEnv(t)
	p, err := e.createPlan(ctx, ws, card, func(r *financev1.CreateInstallmentPlanRequest) {
		merchantPlan(e, ws)(r)
		r.InstallmentCount, r.FirstDueOn = 3, "2026-08-15" // a Saturday
	})
	e.ok(err)
	sameDates(t, dueDates(p), "2026-08-15", "2026-09-15", "2026-10-15")
	if p.NextBusinessDay || cal.Calls() != 0 {
		t.Fatalf("the calendar was used without the option: %v, %d calls", p.NextBusinessDay, cal.Calls())
	}
}

func TestPlanMovesDatesToWorkingDaysWithOneCalendarCall(t *testing.T) {
	e, ctx, ws, card, cal := businessDayEnv(t)
	r, err := e.svc.CreateInstallmentPlan(ctx, &financev1.CreateInstallmentPlanRequest{WorkspaceId: ws, IdempotencyKey: key(), AccountId: card, PlanType: byMerch, CollectionMethod: upfront, CreatePurchase: &financev1.CreatePurchase{CategoryId: e.cat(ws, "Home"), OccurredOn: e.now.Format("2006-01-02")}, Name: "Phone",
		PrincipalMinor: 3_000_000, InstallmentCount: 4, FirstDueOn: "2026-08-15", NextBusinessDay: true})
	e.ok(err)
	// 15 Aug 2026 is a Saturday, 15 Sep a Tuesday, 15 Oct a Thursday, 15 Nov a Sunday
	sameDates(t, dueDates(r.Plan), "2026-08-17", "2026-09-15", "2026-10-15", "2026-11-16")
	if !r.Plan.NextBusinessDay || r.CalendarIncomplete || cal.Calls() != 1 {
		t.Fatalf("flag %v incomplete %v calls %d", r.Plan.NextBusinessDay, r.CalendarIncomplete, cal.Calls())
	}
}

func TestPlanSaysWhenTheCalendarIsIncomplete(t *testing.T) {
	e, ctx, ws, card, cal := businessDayEnv(t)
	cal.Set("VN", businessday.Calendar{}, false)
	r, err := e.svc.CreateInstallmentPlan(ctx, &financev1.CreateInstallmentPlanRequest{WorkspaceId: ws, IdempotencyKey: key(), AccountId: card, PlanType: byMerch, CollectionMethod: upfront, CreatePurchase: &financev1.CreatePurchase{CategoryId: e.cat(ws, "Home"), OccurredOn: e.now.Format("2006-01-02")}, Name: "Phone",
		PrincipalMinor: 2_000_000, InstallmentCount: 2, FirstDueOn: "2026-08-15", NextBusinessDay: true})
	e.ok(err)
	if !r.CalendarIncomplete {
		t.Fatal("the plan did not say that the calendar is incomplete")
	}
	sameDates(t, dueDates(r.Plan), "2026-08-17", "2026-09-15")
}

func TestPlanWithAnUnknownCountryFallsBackToWeekends(t *testing.T) {
	e, ctx, ws, card, cal := businessDayEnv(t)
	cal.Unknown("VN")
	r, err := e.svc.CreateInstallmentPlan(ctx, &financev1.CreateInstallmentPlanRequest{WorkspaceId: ws, IdempotencyKey: key(), AccountId: card, PlanType: byMerch, CollectionMethod: upfront, CreatePurchase: &financev1.CreatePurchase{CategoryId: e.cat(ws, "Home"), OccurredOn: e.now.Format("2006-01-02")}, Name: "Phone",
		PrincipalMinor: 2_000_000, InstallmentCount: 2, FirstDueOn: "2026-08-15", NextBusinessDay: true})
	e.ok(err)
	sameDates(t, dueDates(r.Plan), "2026-08-17", "2026-09-15")
	if !r.CalendarIncomplete {
		t.Fatal("a country without a calendar must be reported as incomplete")
	}
}

func TestImportedPlanDoesNotShiftHistoricalPeriods(t *testing.T) {
	e, ctx, ws, card, _ := businessDayEnv(t)
	p, err := e.createPlan(ctx, ws, card, func(r *financev1.CreateInstallmentPlanRequest) {
		r.FirstDueOn, r.NextBusinessDay = "2026-12-05", true // a Saturday
		r.PrincipalMinor, r.RemainingPrincipalMinor = 30_000_000, 20_000_000
	})
	e.ok(err)
	// periods 1 and 2 are historical (5 October, 5 November: kept); period 3 is the first planned one: Saturday -> Monday
	sameDates(t, dueDates(p), "2026-10-05", "2026-11-05", "2026-12-07", "2027-01-05", "2027-02-05", "2027-03-05")
}

func TestUpdateTogglesTheOptionAndRecomputesOnlyUntouchedPeriods(t *testing.T) {
	e, ctx, ws, card, _ := businessDayEnv(t)
	p, err := e.createPlan(ctx, ws, card, func(r *financev1.CreateInstallmentPlanRequest) {
		merchantPlan(e, ws)(r)
		r.PrincipalMinor, r.InstallmentCount, r.FirstDueOn = 3_000_000, 4, "2026-08-15"
	})
	e.ok(err)
	sameDates(t, dueDates(p), "2026-08-15", "2026-09-15", "2026-10-15", "2026-11-15")

	// pay period 1: it must keep its date through every toggle
	src := e.account(ctx, ws, "Bank", bank, 10_000_000)
	_, err = e.payNew(ctx, ws, p.Id, src.Id, 750_000, al(p.Periods[0].Id, 750_000))
	e.ok(err)

	on := true
	r, err := e.svc.UpdateInstallmentPlan(ctx, &financev1.UpdateInstallmentPlanRequest{WorkspaceId: ws, PlanId: p.Id, ExpectedVersion: e.plan(ctx, ws, p.Id).Version, Name: "Phone", NextBusinessDay: &on})
	e.ok(err)
	sameDates(t, dueDates(r.Plan), "2026-08-15", "2026-09-15", "2026-10-15", "2026-11-16")
	if !r.Plan.NextBusinessDay {
		t.Fatal("the flag was not saved")
	}

	// a plain rename leaves the option and the dates alone
	r, err = e.svc.UpdateInstallmentPlan(ctx, &financev1.UpdateInstallmentPlanRequest{WorkspaceId: ws, PlanId: p.Id, ExpectedVersion: r.Plan.Version, Name: "Phone 2"})
	e.ok(err)
	if !r.Plan.NextBusinessDay || r.Plan.Name != "Phone 2" {
		t.Fatalf("rename changed the option: %+v", r.Plan)
	}

	off := false
	r, err = e.svc.UpdateInstallmentPlan(ctx, &financev1.UpdateInstallmentPlanRequest{WorkspaceId: ws, PlanId: p.Id, ExpectedVersion: r.Plan.Version, Name: "Phone 2", NextBusinessDay: &off})
	e.ok(err)
	sameDates(t, dueDates(r.Plan), "2026-08-15", "2026-09-15", "2026-10-15", "2026-11-15")
	if r.Plan.NextBusinessDay {
		t.Fatal("the flag was not cleared")
	}
}

func TestSettingsCountry(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("ctry")
	ws := e.personal(u)
	got, err := e.svc.GetSettings(ctx, &financev1.GetSettingsRequest{WorkspaceId: ws})
	e.ok(err)
	if got.Settings.Country != "VN" {
		t.Fatalf("the guessed country is %q, want VN", got.Settings.Country)
	}
	up, err := e.svc.UpdateSettings(ctx, &financev1.UpdateSettingsRequest{WorkspaceId: ws, Country: "us"})
	e.ok(err)
	if up.Settings.Country != "US" {
		t.Fatalf("country %q", up.Settings.Country)
	}
	if _, err := e.svc.UpdateSettings(ctx, &financev1.UpdateSettingsRequest{WorkspaceId: ws, Country: "ZZ"}); err == nil {
		t.Fatal("an unknown country was accepted")
	}
}
