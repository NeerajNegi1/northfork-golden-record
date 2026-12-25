package member

import (
	"slices"
	"sort"
	"time"
)

const (
	StatusReady       = "ready"
	StatusVerifyClaim = "verify_claim" // every open gap has claims evidence: check before calling
	StatusNeedsPhone  = "needs_phone"
	StatusExcluded    = "excluded" // must never be queued
)

type Golden struct {
	FirstName     string     `json:"first_name"`
	LastName      string     `json:"last_name"`
	Sex           string     `json:"sex"`
	BirthYear     int        `json:"birth_year"`
	Language      string     `json:"preferred_language"`
	Phone         string     `json:"phone"`
	CareManager   string     `json:"care_manager"`
	RiskLevel     string     `json:"risk_level"`
	OpenGaps      []string   `json:"open_gaps"`
	PendingGaps   []string   `json:"pending_gaps"`
	OptOut        OptOut     `json:"opt_out"`
	Deceased      bool       `json:"deceased"`
	Enrollment    string     `json:"enrollment_status"`
	LastContactAt *time.Time `json:"last_contact_at"`
	LastOutcome   string     `json:"last_contact_outcome"`
	Status        string     `json:"queue_status"`
	Flags         []string   `json:"flags"`
	Priority      int        `json:"priority"`
}

// demographicTime orders everything except contact outcomes. The feed documents
// "updated" for this; when absent, the export's snapshot date is the as-of time.
func (o Observation) demographicTime() time.Time {
	switch {
	case !o.Updated.IsZero():
		return o.Updated
	case !o.Snapshot.IsZero():
		return o.Snapshot
	}
	return o.ContactAt
}

// contactInFuture: an outcome logged after the export was taken cannot be right.
func (o Observation) contactInFuture() bool {
	return !o.Snapshot.IsZero() && !o.ContactAt.Before(o.Snapshot.AddDate(0, 0, 1))
}

// trustedContact is the contact time for ordering; impossible times rank last.
func (o Observation) trustedContact() time.Time {
	if o.contactInFuture() {
		return time.Time{}
	}
	return o.ContactAt
}

func Fold(obs []Observation, claims []Claim) Golden {
	g := Golden{OpenGaps: []string{}, PendingGaps: []string{}, Flags: []string{}, OptOut: OptOutUnknown}

	// Oldest first, so later assignments win. The hash gives equal times a stable order.
	d := slices.Clone(obs)
	sort.Slice(d, func(i, j int) bool {
		if c := d[i].demographicTime().Compare(d[j].demographicTime()); c != 0 {
			return c < 0
		}
		if c := d[i].trustedContact().Compare(d[j].trustedContact()); c != 0 {
			return c < 0
		}
		return d[i].Hash < d[j].Hash
	})
	for _, o := range d {
		set(&g.FirstName, o.FirstName)
		set(&g.LastName, o.LastName)
		set(&g.Sex, o.Sex)
		set(&g.Language, o.Language)
		set(&g.Phone, o.Phone)
		set(&g.CareManager, o.CareManager)
		set(&g.RiskLevel, o.RiskLevel)
		set(&g.Enrollment, o.Status)
		set(&g.BirthYear, o.BirthYear)
		if o.OpenGaps != nil {
			g.OpenGaps = o.OpenGaps
		}
		// Safety flags are sticky across every source and every version.
		g.Deceased = g.Deceased || o.Status == "deceased"
		if rank[o.OptOut] > rank[g.OptOut] {
			g.OptOut = o.OptOut
		}
	}
	if g.Deceased {
		g.Enrollment = "deceased"
	}

	// Contact outcomes are ordered separately, by last_contact_at.
	sort.SliceStable(d, func(i, j int) bool { return d[i].trustedContact().Before(d[j].trustedContact()) })
	future := false
	for _, o := range d {
		if !o.ContactAt.IsZero() {
			at := o.ContactAt
			g.LastContactAt, g.LastOutcome, future = &at, o.ContactOutcome, o.contactInFuture()
		}
	}

	for _, c := range claims {
		gap := evidence[c.Code]
		if slices.Contains(g.OpenGaps, gap) && !slices.Contains(g.PendingGaps, gap) {
			g.PendingGaps = append(g.PendingGaps, gap)
		}
	}
	sort.Strings(g.PendingGaps)
	g.classify(d, future)
	return g
}

var rank = map[OptOut]int{OptOutUnknown: 0, OptOutNo: 1, OptOutUnrecognised: 2, OptOutYes: 3}

func set[T comparable](dst *T, v T) {
	var zero T
	if v != zero {
		*dst = v
	}
}

func (g *Golden) classify(d []Observation, futureContact bool) {
	flag := func(on bool, name string) {
		if on {
			g.Flags = append(g.Flags, name)
		}
	}
	excluded := g.Deceased || g.OptOut == OptOutYes || g.OptOut == OptOutUnrecognised
	wrongNumber := g.LastOutcome == "wrong_number"
	flag(g.Deceased, "deceased")
	flag(g.OptOut == OptOutYes, "opted_out")
	flag(g.OptOut == OptOutUnrecognised, "opt_out_unrecognised")
	flag(g.OptOut == OptOutUnknown, "opt_out_unknown")
	flag(g.Enrollment == "pending", "enrollment_pending")
	flag(g.Phone == "", "phone_unusable")
	flag(wrongNumber, "phone_reported_wrong")
	flag(futureContact, "contact_time_after_snapshot")

	hasBCS := slices.Contains(g.OpenGaps, "BCS-E")
	// Year-end age, against the BCS-E 74 upper limit. The gap stays; a person decides.
	year := 0
	for _, o := range d {
		year = max(year, o.demographicTime().Year())
	}
	bcsReview := hasBCS && (g.Sex == "M" || (g.BirthYear > 0 && year-g.BirthYear > 74))
	flag(bcsReview, "bcs_e_eligibility_review")
	flag(len(g.PendingGaps) > 0, "claim_pending_verification")

	switch {
	case excluded:
		g.Status = StatusExcluded
	case g.Phone == "" || wrongNumber:
		g.Status = StatusNeedsPhone
	case len(g.OpenGaps) > 0 && len(g.PendingGaps) == len(g.OpenGaps):
		g.Status = StatusVerifyClaim
	default:
		g.Status = StatusReady
	}

	// Lower is sooner: callable first, then actionable BCS-E, then risk.
	g.Priority = map[string]int{StatusReady: 0, StatusVerifyClaim: 100, StatusNeedsPhone: 200, StatusExcluded: 900}[g.Status]
	if !hasBCS || bcsReview || slices.Contains(g.PendingGaps, "BCS-E") {
		g.Priority += 10
	}
	if r, ok := map[string]int{"Very High": 0, "High": 1, "Moderate": 2, "Low": 3}[g.RiskLevel]; ok {
		g.Priority += r
	} else {
		g.Priority += 4
	}
}
