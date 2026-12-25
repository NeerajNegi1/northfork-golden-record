package member

import (
	"encoding/json"
	"math/rand"
	"reflect"
	"slices"
	"testing"
)

func obs(t *testing.T, snapshot, body string) Observation {
	t.Helper()
	o, err := Parse(json.RawMessage(body), snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestOptOutSpellings(t *testing.T) {
	for in, want := range map[any]OptOut{
		"Y": OptOutYes, "yes": OptOutYes, "TRUE": OptOutYes, "1": OptOutYes, true: OptOutYes, 1.0: OptOutYes, " y ": OptOutYes,
		"N": OptOutNo, "no": OptOutNo, "0": OptOutNo, false: OptOutNo,
		"": OptOutUnknown, nil: OptOutUnknown, "do not call": OptOutUnrecognised,
	} {
		if got := ParseOptOut(in); got != want {
			t.Errorf("%v: got %s want %s", in, got, want)
		}
	}
}

func TestPhone(t *testing.T) {
	for in, want := range map[string]string{
		"(816) 555-0162": "+18165550162", "1-816-555-0162": "+18165550162",
		"": "", "N/A": "", "5550100": "", "(816) 555-01": "", "000-000-0000": "",
	} {
		if got := Phone(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestFoldIsOrderIndependent(t *testing.T) {
	all := []Observation{
		obs(t, "2026-12-16", `{"mbr_id":"A1","first_name":"New","phone":"(816) 555-0102","open_gaps":["GSD"],"outreach_opt_out":"no","last_contact_at":"2026-12-01T10:00:00Z","last_contact_outcome":"reached"}`),
		obs(t, "2026-12-01", `{"mbr_id":"A1","first_name":"Old","phone":"(816) 555-0101","open_gaps":["BCS-E"],"outreach_opt_out":"Y"}`),
		// Same snapshot, contact 16:00Z written with an offset: latest once normalised to UTC.
		obs(t, "2026-12-16", `{"mbr_id":"A1","first_name":"Newer","phone":"","last_contact_at":"2026-12-01T11:00:00-05:00","last_contact_outcome":"voicemail"}`),
	}
	want := Fold(all, nil)
	if want.FirstName != "Newer" || want.LastOutcome != "voicemail" {
		t.Fatalf("newest event did not win: %+v", want)
	}
	if want.Phone != "+18165550102" || !slices.Equal(want.OpenGaps, []string{"GSD"}) {
		t.Fatalf("a blank overwrote a value: %+v", want)
	}
	if want.OptOut != OptOutYes || want.Status != StatusExcluded {
		t.Fatal("opt-out must survive a newer 'no'")
	}
	for range 50 {
		rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
		if got := Fold(all, nil); !reflect.DeepEqual(got, want) {
			t.Fatalf("order changed the result:\n%+v\n%+v", got, want)
		}
	}
}

func TestUpdatedBeatsSnapshotForDemographics(t *testing.T) {
	g := Fold([]Observation{
		obs(t, "2026-12-16", `{"mbr_id":"A","first_name":"Late","updated":"2026-11-01T00:00:00Z"}`),
		obs(t, "2026-12-10", `{"mbr_id":"A","first_name":"Right","updated":"2026-12-09T00:00:00Z"}`),
	}, nil)
	if g.FirstName != "Right" {
		t.Fatal("a late, older update overwrote a newer one")
	}
}

func TestFutureContactCannotWin(t *testing.T) {
	good := obs(t, "2026-12-16", `{"mbr_id":"A","last_contact_at":"2026-12-10T00:00:00Z","last_contact_outcome":"reached"}`)
	bad := obs(t, "2026-12-16", `{"mbr_id":"A","last_contact_at":"2026-12-23T06:00:00Z","last_contact_outcome":"voicemail"}`)
	if g := Fold([]Observation{bad, good}, nil); g.LastOutcome != "reached" {
		t.Fatal("a contact dated after the snapshot won")
	}
	if g := Fold([]Observation{bad}, nil); !slices.Contains(g.Flags, "contact_time_after_snapshot") {
		t.Fatal("impossible contact time not flagged")
	}
}

func TestClaimMarksPendingNotClosed(t *testing.T) {
	o := obs(t, "2026-12-16", `{"mbr_id":"A","phone":"8165550100","open_gaps":["GSD"]}`)
	g := Fold([]Observation{o}, []Claim{{Code: "FLU"}, {Code: "A1C-LAB"}})
	if !slices.Equal(g.OpenGaps, []string{"GSD"}) || !slices.Equal(g.PendingGaps, []string{"GSD"}) || g.Status != StatusVerifyClaim {
		t.Fatalf("%+v", g)
	}
}

func TestDeceasedIsSticky(t *testing.T) {
	g := Fold([]Observation{
		obs(t, "2026-12-01", `{"mbr_id":"A","phone":"8165550100","enrollment_status":"deceased"}`),
		obs(t, "2026-12-16", `{"mbr_id":"A","phone":"8165550100","enrollment_status":"active"}`),
	}, nil)
	if !g.Deceased || g.Enrollment != "deceased" || g.Status != StatusExcluded {
		t.Fatalf("%+v", g)
	}
}

func TestParseRejects(t *testing.T) {
	for body, want := range map[string]error{
		`[]`: ErrNotObject, `{}`: ErrBadID, `{"mbr_id":"a b"}`: ErrBadID, `{"mbr_id":"A","birth_year":"x"}`: ErrBadField,
		`{"mbr_id":"A","last_contact_at":"2026-12-01 10:00"}`: ErrBadTimestamp,
	} {
		if _, err := Parse(json.RawMessage(body), ""); err != want {
			t.Errorf("%s: got %v want %v", body, err, want)
		}
	}
}

func TestHashIgnoresFormattingButNotSnapshot(t *testing.T) {
	a, b := json.RawMessage(`{"a":1,"b":2}`), json.RawMessage(`{ "b":2, "a":1 }`)
	if Hash(a, "s") != Hash(b, "s") || Hash(a, "s") == Hash(a, "t") {
		t.Fatal("hash contract broken")
	}
}
