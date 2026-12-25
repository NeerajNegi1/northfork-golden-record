// Package member turns raw source records into one golden record.
//
// Fold is a pure function of the SET of observations: it sorts them by event
// time itself, so arrival order, replays and late files cannot change values.
package member

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Rejection reasons are fixed strings: they are logged, so they never carry input values.
var (
	ErrNotObject    = errors.New("not_an_object")
	ErrBadID        = errors.New("missing_or_malformed_mbr_id")
	ErrBadTimestamp = errors.New("unparseable_timestamp")
	ErrBadField     = errors.New("wrong_field_type")
	ErrBadClaim     = errors.New("malformed_claim")
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type OptOut string

const (
	OptOutYes          OptOut = "yes"
	OptOutNo           OptOut = "no"
	OptOutUnknown      OptOut = "unknown"      // blank or absent
	OptOutUnrecognised OptOut = "unrecognised" // non-blank value we cannot read: fail closed
)

// Observation is one version of one source record.
type Observation struct {
	SourceID, Hash                                    string
	FirstName, LastName, Sex, Language, Phone, Status string
	CareManager, RiskLevel                            string
	BirthYear                                         int
	OpenGaps                                          []string // nil = not supplied; empty = no open gaps
	OptOut                                            OptOut
	Updated, Snapshot, ContactAt                      time.Time // zero = not supplied
	ContactOutcome                                    string
}

type rawMember struct {
	ID          string    `json:"mbr_id"`
	FirstName   string    `json:"first_name"`
	LastName    string    `json:"last_name"`
	Sex         string    `json:"sex"`
	BirthYear   int       `json:"birth_year"`
	Language    string    `json:"preferred_language"`
	Phone       string    `json:"phone"`
	CareManager string    `json:"care_manager"`
	Risk        string    `json:"risk_level"`
	Gaps        *[]string `json:"open_gaps"`
	Contact     string    `json:"last_contact_at"`
	Outcome     string    `json:"last_contact_outcome"`
	OptOut      any       `json:"outreach_opt_out"`
	Status      string    `json:"enrollment_status"`
	Updated     string    `json:"updated"`
	UpdatedAt   string    `json:"updated_at"`
}

// Hash fingerprints a payload independent of key order and whitespace. The
// snapshot is included because the same values seen in a later export are new
// evidence: A, then B, then A again must end at A.
func Hash(raw json.RawMessage, snapshot string) string {
	var v any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	b := []byte(raw)
	if d.Decode(&v) == nil {
		b, _ = json.Marshal(v)
	}
	sum := sha256.Sum256(append([]byte(snapshot+"\n"), b...))
	return hex.EncodeToString(sum[:])
}

func Parse(raw json.RawMessage, snapshot string) (Observation, error) {
	var o Observation
	if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '{' {
		return o, ErrNotObject
	}
	var r rawMember
	if json.Unmarshal(raw, &r) != nil {
		return o, ErrBadField
	}
	r.ID = strings.TrimSpace(r.ID)
	if !idPattern.MatchString(r.ID) {
		return o, ErrBadID
	}
	if r.Updated == "" {
		r.Updated = r.UpdatedAt
	}
	var errs [3]error
	o = Observation{
		SourceID: r.ID, Hash: Hash(raw, snapshot),
		FirstName: clean(r.FirstName), LastName: clean(r.LastName), Sex: strings.ToUpper(clean(r.Sex)),
		Language: strings.ToLower(clean(r.Language)), Phone: Phone(r.Phone),
		CareManager: clean(r.CareManager), RiskLevel: clean(r.Risk),
		BirthYear: r.BirthYear, OptOut: ParseOptOut(r.OptOut),
		Status: strings.ToLower(clean(r.Status)), ContactOutcome: strings.ToLower(clean(r.Outcome)),
	}
	o.Updated, errs[0] = parseTime(r.Updated)
	o.ContactAt, errs[1] = parseTime(r.Contact)
	o.Snapshot, errs[2] = parseTime(snapshot)
	if errors.Join(errs[:]...) != nil {
		return o, ErrBadTimestamp
	}
	if r.Gaps != nil {
		o.OpenGaps = []string{}
		for _, g := range *r.Gaps {
			if g = strings.ToUpper(clean(g)); g != "" && !slices.Contains(o.OpenGaps, g) {
				o.OpenGaps = append(o.OpenGaps, g)
			}
		}
		sort.Strings(o.OpenGaps)
	}
	return o, nil
}

// clean normalises Unicode and whitespace, and drops control characters such as NUL.
func clean(s string) string {
	s = strings.Join(strings.Fields(norm.NFC.String(s)), " ")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func parseTime(s string) (time.Time, error) {
	if s = strings.TrimSpace(s); s == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.DateOnly} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, ErrBadTimestamp // includes zone-less times: guessing a zone could reorder events
}

func ParseOptOut(v any) OptOut {
	if v == nil {
		return OptOutUnknown
	}
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(v))) {
	case "y", "yes", "true", "t", "1", "opt-out", "opted_out", "opted out":
		return OptOutYes
	case "n", "no", "false", "f", "0":
		return OptOutNo
	case "":
		return OptOutUnknown
	}
	return OptOutUnrecognised
}

// Phone returns a US number in E.164 form, or "" when it cannot be dialled.
func Phone(s string) string {
	d := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	if len(d) == 11 && d[0] == '1' {
		d = d[1:]
	}
	// US area codes and exchanges start with 2-9; this also rejects 000-000-0000.
	if len(d) != 10 || d[0] < '2' || d[3] < '2' {
		return ""
	}
	return "+1" + d
}

// NameKey is used only to suggest possible duplicates to stewards, never to merge.
func NameKey(first, last string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, norm.NFD.String(first+last))
}

type Claim struct {
	SourceID     string `json:"mbr_id"`
	Code         string `json:"code"`
	ServiceDate  string `json:"service_date"`
	ReceivedDate string `json:"received_date"`
}

func ParseClaim(raw json.RawMessage) (Claim, error) {
	var c Claim
	if json.Unmarshal(raw, &c) != nil {
		return c, ErrBadClaim
	}
	c.Code = strings.ToUpper(strings.TrimSpace(c.Code))
	service, err := parseTime(c.ServiceDate)
	if err != nil || service.IsZero() || c.Code == "" || !idPattern.MatchString(c.SourceID) {
		return c, ErrBadClaim
	}
	if _, err := parseTime(c.ReceivedDate); err != nil {
		return c, ErrBadClaim
	}
	return c, nil
}

// evidence maps a claim code to the measure it may satisfy. A claim proves a
// service happened, not that the measure is met, so it only marks a gap pending.
var evidence = map[string]string{"A1C-LAB": "GSD", "MAMMO": "BCS-E", "MAMMOGRAM": "BCS-E"}
