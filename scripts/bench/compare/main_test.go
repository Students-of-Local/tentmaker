package main

import (
	"bytes"
	"strings"
	"testing"
)

const (
	plan = "one,test,linux,cold,plan,,,,\n"
	base = "one,test,linux,cold,blacksmith,b1,success,10,50\n"
	fast = "one,test,linux,cold,tentmaker,t1,success,5,45\n"
)

func TestCompare(t *testing.T) {
	check := func(input string, want int, match string) string {
		t.Helper()
		var out bytes.Buffer
		got := run([]string{"blacksmith"}, strings.NewReader(header+"\n"+input), &out, &out)
		if got != want || !strings.Contains(out.String(), match) {
			t.Fatalf("input %q: exit %d, %s", input, got, out.String())
		}
		return out.String()
	}
	win := check(plan+base+fast, 0, `"Faster":1`)
	if !strings.Contains(win, `"TentmakerP95MS":{"Queue":5,"Run":45,"Total":50}`) || check(fast+plan+base, 0, "") != win {
		t.Fatal(win)
	}
	check(plan+base+strings.Replace(fast, "5,45", "10,50", 1), 1, `"Tied":1`)
	check(plan+base+strings.Replace(fast, "5,45", "11,40", 1), 1, "slower component")
	check(plan+base+strings.Replace(fast, "5,45", "1,51", 1), 1, "slower component")
	check(plan, 1, "tentmaker missing")
	check(plan+fast, 1, "blacksmith missing")
	check(plan+base, 1, "tentmaker missing")
	check(base+fast, 1, "unplanned")
	check(plan+base+strings.Replace(fast, "success,5,45", "failed,,", 1), 1, "tentmaker failed")
	check(plan+strings.Replace(base, "success", "cancelled", 1)+fast, 1, "blacksmith cancelled")
	check("", 2, "empty")
	for _, pair := range [][2]string{{"linux", "windows"}, {"cold", "warm"}, {"test", "build"}, {"5,45", ",45"}, {"5,45", "0,0"}, {"5,45", "-1,3"}, {"5,45", "3,NaN"}, {"5,45", "5"}, {"5,45", "18446744073709551615,2"}, {"success", "unknown"}} {
		check(plan+base+strings.Replace(fast, pair[0], pair[1], 1), 2, "")
	}
	second := strings.NewReplacer("one", "two", "b1", "b2", "t1", "t2", "cold", "warm", "5,45", "2,10")
	both := check(plan+base+fast+second.Replace(plan+base+fast), 0, `"Faster":2`)
	for _, want := range []string{`"test/linux/cold":{"Pairs":1`, `"test/linux/warm":{"Pairs":1`, `"TentmakerP95MS":{"Queue":2,"Run":10,"Total":12}`} {
		if !strings.Contains(both, want) {
			t.Fatal(both)
		}
	}
	check(plan+base+fast+second.Replace(plan+base), 1, "two tentmaker missing")
	check(plan+base+fast+second.Replace(plan+base+strings.Replace(fast, "success", "failed", 1)), 1, "two tentmaker failed")
	other := strings.NewReplacer("one", "two", "b1", "b2")
	check(plan+base+fast+other.Replace(plan+base+fast), 2, "duplicate")
	retry := strings.NewReplacer("t1", "t2", "success", "failed").Replace(fast)
	check(plan+base+fast+retry, 2, "duplicate")
	check(plan+base+retry+fast, 2, "duplicate")
}

func TestTail(t *testing.T) {
	// One outlier is above p95 but must still veto the run.
	trials := map[string]*trial{}
	for i := range 20 {
		trials[string(rune('a'+i))] = &trial{group: "test/linux/warm", planned: true, sides: [2]sample{
			{"success", timing{10, 20, 30}}, {"success", timing{5, 15, 20}},
		}}
	}
	trials["a"].sides[1].ms = timing{1, 40, 41}
	first := compare(trials, "other")
	if first.Pass || first.Faster != 19 || first.Groups["test/linux/warm"].TentmakerP95MS.Total != 20 {
		t.Fatal(first)
	}
	trials["b"].sides[1].ms = timing{12, 25, 37}
	second := compare(trials, "other")
	if second.Pass || second.Groups["test/linux/warm"].TentmakerP95MS.Total != 37 {
		t.Fatal(second)
	}
}
