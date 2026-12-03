package store

import "time"

// The schedule of an installment plan. It always has ALL installment_count periods: a plan that started before the app
// (imported) has its first paid_count periods historical, so the plan never has a partial schedule. The principal is split
// equally inside each group (historical, future) and the rounding goes to the last period of the group.

// periodSpec is one period of a schedule to insert.
type periodSpec struct {
	Seq                      int
	Due                      time.Time
	Principal, Interest, Fee int64
	Historical               bool
}

type scheduleInput struct {
	Count int
	// FirstDue is the due date of the first period that is not historical.
	FirstDue                 time.Time
	Principal, Interest, Fee int64
	Imported                 bool
	PaidCount                int
	// Remaining is the typed remaining principal of an imported plan.
	Remaining int64
	// Shift moves the due date of a period that is not historical to a working day; nil keeps the nominal date.
	Shift func(time.Time) time.Time
}

// nominalDue is the due date of period seq before any shift: first_due_on + n months, always counted from the first
// due date so that a shifted date never moves the next ones. k is the number of historical periods.
func nominalDue(first time.Time, seq, k int) time.Time { return addMonths(first, seq-k-1) }

// periodDue is the due date of a period that is not historical.
func periodDue(first time.Time, seq, k int, shift func(time.Time) time.Time) time.Time {
	d := nominalDue(first, seq, k)
	if shift != nil {
		return shift(d)
	}
	return d
}

// splitEqual divides total into n parts that differ by the rounding only: every part is total/n and the last one takes
// the rest.
func splitEqual(total int64, n int) []int64 {
	if n <= 0 {
		return nil
	}
	out := make([]int64, n)
	base := total / int64(n)
	var given int64
	for i := 0; i < n-1; i++ {
		out[i] = base
		given += base
	}
	out[n-1] = total - given
	return out
}

// addMonths is t moved by n months, keeping the day of the month of t where the month has it and the last day of the
// month otherwise (31 January + 1 month is 28 or 29 February, + 2 months is 31 March).
func addMonths(t time.Time, n int) time.Time {
	m := int(t.Month()) - 1 + n
	y := t.Year() + m/12
	m %= 12
	if m < 0 {
		m += 12
		y--
	}
	last := time.Date(y, time.Month(m+2), 0, 0, 0, 0, 0, time.UTC).Day()
	d := t.Day()
	if d > last {
		d = last
	}
	return time.Date(y, time.Month(m+1), d, 0, 0, 0, 0, time.UTC)
}

// buildSchedule returns the periods of a plan, 1..Count. The input has been validated by validateImport (I4).
func buildSchedule(in scheduleInput) []periodSpec {
	k := 0
	hist, future := int64(0), in.Principal
	if in.Imported {
		k = in.PaidCount
		hist, future = in.Principal-in.Remaining, in.Remaining
	}
	histParts := splitEqual(hist, k)
	n := in.Count - k
	futureParts := splitEqual(future, n)
	interest := splitEqual(in.Interest, n)
	fee := splitEqual(in.Fee, n)
	out := make([]periodSpec, 0, in.Count)
	for seq := 1; seq <= in.Count; seq++ {
		p := periodSpec{Seq: seq, Due: nominalDue(in.FirstDue, seq, k)}
		if seq <= k {
			p.Historical = true
			p.Principal = histParts[seq-1]
		} else {
			i := seq - k - 1
			p.Due = periodDue(in.FirstDue, seq, k, in.Shift)
			p.Principal, p.Interest, p.Fee = futureParts[i], interest[i], fee[i]
		}
		out = append(out, p)
	}
	return out
}

// validateImport checks the input rules of an imported plan (I4): 0 <= paid < count; 0 < remaining <= principal;
// paid = 0 means remaining = principal; paid > 0 means remaining < principal.
func validateImport(count, paid int, principal, remaining int64) error {
	switch {
	case paid < 0 || paid >= count:
		return invalidReason("import_paid_range", "the number of periods already paid must be from 0 to "+itoa(count-1), "max", itoa(count-1))
	case remaining <= 0 || remaining > principal:
		return invalidReason("import_remaining_range", "the remaining principal must be above zero and not more than the original amount")
	case paid == 0 && remaining != principal:
		return invalidReason("import_none_paid_all_left", "a plan with no period paid has all its principal remaining")
	case paid > 0 && remaining >= principal:
		return invalidReason("import_paid_less_left", "a plan with periods paid has less than its original principal remaining")
	case remaining < int64(count-paid):
		return invalidReason("import_remaining_small", "the remaining principal is too small for the periods left")
	}
	return nil
}
