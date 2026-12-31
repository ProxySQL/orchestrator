package inst

import (
	"testing"

	test "github.com/proxysql/golib/tests"
)

const (
	uuidA = "00019603-1111-1111-1111-111111111111"
	uuidB = "00019604-2222-2222-2222-222222222222"
)

func mustRanges(t *testing.T, set string) gtidRanges {
	ranges, err := parseGtidRanges(set)
	if err != nil {
		t.Fatalf("cannot parse %q: %+v", set, err)
	}
	return ranges
}

func TestGtidRangesParse(t *testing.T) {
	for input, expected := range map[string]string{
		"":                                       "",
		uuidA + ":1-5":                           uuidA + ":1-5",
		uuidA + ":5":                             uuidA + ":5",
		uuidA + ":7-9:1-3":                       uuidA + ":1-3:7-9", // sorted
		uuidA + ":1-3:4-6":                       uuidA + ":1-6",     // adjacent intervals join
		uuidA + ":1-5:3-9":                       uuidA + ":1-9",     // overlapping intervals join
		uuidA + ":1-5,\n" + uuidB + ":1":         uuidA + ":1-5," + uuidB + ":1",
		"ABCDEF00-1111-1111-1111-111111111111:1": "abcdef00-1111-1111-1111-111111111111:1", // UUIDs are not case sensitive
		uuidA + ":1-5:blue:1-2":                  uuidA + ":1-5," + uuidA + ":blue:1-2",    // MySQL 8.3+ tags are separate sequences
	} {
		test.S(t).ExpectEquals(mustRanges(t, input).String(), expected)
	}
	for _, invalid := range []string{"nonsense", uuidA, uuidA + ":", uuidA + ":5-1", uuidA + ":1-99999999999999999999", uuidA + ":1-9223372036854775807"} {
		if _, err := parseGtidRanges(invalid); err == nil {
			t.Errorf("expected an error for %q: a set we cannot read must never look empty", invalid)
		}
	}
}

func TestGtidRangesDifference(t *testing.T) {
	for _, c := range []struct{ a, b, expected string }{
		{uuidA + ":1-10", uuidA + ":1-10", ""},
		{uuidA + ":1-10", "", uuidA + ":1-10"},
		{"", uuidA + ":1-10", ""},
		{uuidA + ":1-10", uuidA + ":1-8", uuidA + ":9-10"},
		{uuidA + ":1-10", uuidA + ":3-4", uuidA + ":1-2:5-10"}, // a hole in the middle
		{uuidA + ":1-10", uuidA + ":2:4:6", uuidA + ":1:3:5:7-10"},
		{uuidA + ":5-10", uuidA + ":1-20", ""},
		{uuidA + ":1-2:4-5:7-8:10", uuidA + ":2-4:8-9", uuidA + ":1:5:7:10"},     // one interval removes from two
		{uuidA + ":1-9223372036854775806", uuidA + ":1-9223372036854775806", ""}, // the highest number that MySQL uses
		{uuidA + ":1-3:7-9", uuidA + ":2-8", uuidA + ":1:9"},
		{uuidA + ":1-5", uuidB + ":1-5", uuidA + ":1-5"},           // another server's numbers mean nothing here
		{uuidA + ":blue:1-5", uuidA + ":1-5", uuidA + ":blue:1-5"}, // nor do another tag's
	} {
		test.S(t).ExpectEquals(mustRanges(t, c.a).difference(mustRanges(t, c.b)).String(), c.expected)
	}
}

func TestGtidRangesUnionAndWithout(t *testing.T) {
	union := mustRanges(t, uuidA+":1-5").union(mustRanges(t, uuidA+":6-7,"+uuidB+":1"))
	test.S(t).ExpectEquals(union.String(), uuidA+":1-7,"+uuidB+":1")
	test.S(t).ExpectEquals(mustRanges(t, uuidA+":1-7:blue:1,"+uuidB+":1").withoutUUID(uuidA).String(), uuidB+":1")
	test.S(t).ExpectEquals(mustRanges(t, uuidA+":1-7,"+uuidB+":1").withoutUUID("").String(), uuidA+":1-7,"+uuidB+":1")
	test.S(t).ExpectEquals(mustRanges(t, uuidA+":1-7:blue:1,"+uuidB+":1").ofServers(map[string]bool{uuidA: true}).String(), uuidA+":1-7,"+uuidA+":blue:1")
	test.S(t).ExpectEquals(mustRanges(t, uuidA+":1-7:blue:1,"+uuidB+":1").intersection(mustRanges(t, uuidA+":5-9")).String(), uuidA+":5-7")
	test.S(t).ExpectTrue(mustRanges(t, "").isEmpty())
	// union must not change its operands
	a := mustRanges(t, uuidA+":1-5")
	a.union(mustRanges(t, uuidA+":6-9"))
	test.S(t).ExpectEquals(a.String(), uuidA+":1-5")
}

func TestGtidRangesIsSubsetOf(t *testing.T) {
	for _, c := range []struct {
		a, b     string
		expected bool
	}{
		{"", "", true},
		{"", uuidA + ":1", true}, // an empty set is part of any set
		{uuidA + ":1", "", false},
		{uuidA + ":1-5", uuidA + ":1-5", true},
		{uuidA + ":2-3", uuidA + ":1-5", true},
		{uuidA + ":1-6", uuidA + ":1-5", false},     // one transaction more
		{uuidA + ":1-5", uuidA + ":1-2:4-5", false}, // the other has a gap
		{uuidA + ":1", uuidB + ":1", false},
		{uuidA + ":blue:1", uuidA + ":1", false},
		{uuidA + ":1", uuidA + ":1," + uuidB + ":1-9", true},
	} {
		test.S(t).ExpectEquals(mustRanges(t, c.a).isSubsetOf(mustRanges(t, c.b)), c.expected)
	}
}
