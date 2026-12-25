package member

import (
	"math/rand"
	"reflect"
	"testing"
)

func TestSMSRows(t *testing.T) {
	ok := func(phone, lang string) Golden {
		return Golden{FirstName: "Ana", Phone: phone, Language: lang, OptOut: OptOutNo, Status: StatusReady, OpenGaps: []string{"GSD"}}
	}
	with := func(g Golden, f func(*Golden)) Golden { f(&g); return g }
	all := []Golden{
		ok("+18165550102", "es"), ok("+18165550101", ""),
		ok("+18165550103", "zh"), ok("+18165550103", "es"), // shared by two textable members
		ok("+18165550104", "en"), with(ok("+18165550104", "en"), func(g *Golden) { g.OptOut, g.Status = OptOutYes, StatusExcluded }),
		ok("+18165550105", "en"), with(ok("+18165550105", "en"), func(g *Golden) { g.Deceased, g.Status = true, StatusExcluded }),
		with(ok("+18165550106", "en"), func(g *Golden) { g.OptOut = OptOutUnknown }),
		with(ok("+18165550107", "en"), func(g *Golden) { g.Status = StatusNeedsPhone }),
		with(ok("+18165550108", "en"), func(g *Golden) { g.Status = StatusVerifyClaim }),
		with(ok("+18165550109", "en"), func(g *Golden) { g.OpenGaps = nil }),
	}
	want := []SMSRow{{"+18165550101", "en", "Ana"}, {"+18165550102", "es", "Ana"}, {"+18165550103", "es", ""}}
	for range 50 {
		rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
		rows, skipped := SMSRows(all)
		if !reflect.DeepEqual(rows, want) {
			t.Fatalf("got %v", rows)
		}
		n := len(rows)
		for _, c := range skipped {
			n += c
		}
		if n != len(all) || skipped["phone_shared_with_excluded_member"] != 2 || skipped["duplicate_phone"] != 1 {
			t.Fatalf("counts do not reconcile: %v", skipped)
		}
	}
}
