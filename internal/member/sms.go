package member

import (
	"cmp"
	"slices"
)

// SMSRow is one text to one phone. FirstName is blank on a shared phone, so a
// message never tells one member that another is on the list.
type SMSRow struct{ Phone, Language, FirstName string }

// SMSRows picks who may be texted: one row per phone, sorted, so the same data
// always gives the same rows. Skipped counts members by the first reason that applied.
func SMSRows(all []Golden) (rows []SMSRow, skipped map[string]int) {
	// A text reaches a phone, not a person. If anyone on a number is excluded,
	// nobody on that number is texted.
	blocked := map[string]bool{}
	for _, g := range all {
		if g.Status == StatusExcluded {
			blocked[g.Phone] = true
		}
	}
	skipped = map[string]int{}
	byPhone := map[string]SMSRow{}
	for _, g := range all {
		reason := ""
		switch {
		case g.Deceased:
			reason = "deceased"
		case g.Status == StatusExcluded:
			reason = "opted_out"
		case g.OptOut != OptOutNo:
			reason = "opt_out_unknown"
		case g.Status == StatusNeedsPhone || g.Phone == "":
			reason = "phone_unusable_or_reported_wrong"
		case blocked[g.Phone]:
			reason = "phone_shared_with_excluded_member"
		case len(g.OpenGaps) == 0:
			reason = "no_open_gap"
		case g.Status != StatusReady:
			reason = "claim_pending_verification"
		}
		lang := cmp.Or(g.Language, "en")
		if prev, dup := byPhone[g.Phone]; reason == "" && dup {
			reason = "duplicate_phone"
			byPhone[g.Phone] = SMSRow{g.Phone, min(prev.Language, lang), ""} // order-independent
		}
		if reason != "" {
			skipped[reason]++
			continue
		}
		byPhone[g.Phone] = SMSRow{g.Phone, lang, g.FirstName}
	}
	for _, r := range byPhone {
		rows = append(rows, r)
	}
	slices.SortFunc(rows, func(a, b SMSRow) int { return cmp.Compare(a.Phone, b.Phone) })
	return rows, skipped
}
