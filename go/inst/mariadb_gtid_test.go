package inst

import (
	"fmt"
	"testing"
)

func TestParseMariaDBGTIDs(t *testing.T) {
	for list, expected := range map[string]string{
		"":                "[]",
		" \n":             "[]",
		"0-1-51":          "[0-1-51]",
		"0-1-51,1-2-7":    "[0-1-51 1-2-7]",
		"0-1-51, 1-2-7\n": "[0-1-51 1-2-7]",
		"4294967295-4294967295-18446744073709551615": "[4294967295-4294967295-18446744073709551615]",
	} {
		gtids, err := parseMariaDBGTIDs(list)
		if err != nil || fmt.Sprintf("%v", gtids) != expected {
			t.Errorf("%q: expected %s, got %v, %v", list, expected, gtids, err)
		}
	}
	for _, list := range []string{"0-1", "0-1-2-3", "0-1-x", "0-1-", ",", "0-1-51,", "0-1--5", "4294967296-1-1",
		"0-1-18446744073709551616", "00020192-1111-1111-1111-111111111111:1-7"} {
		if gtids, err := parseMariaDBGTIDs(list); err == nil {
			t.Errorf("%q: expected an error, got %v", list, gtids)
		}
	}
}

func TestUnappliedMariaDBGTIDs(t *testing.T) {
	tests := []struct {
		name                            string
		received, slavePos, binlogState string
		expected                        string
	}{
		{"applied all", "0-1-51", "0-1-51", "0-1-51", "[]"},
		{"behind", "0-1-51", "0-1-26", "0-1-26", "[0-1-51]"},
		{"applied nothing yet", "0-1-51", "", "", "[0-1-51]"},
		{"received nothing yet", "", "", "", "[]"},
		{"former master, no new writes since", "0-2-51", "", "0-1-40,0-2-51", "[]"},
		{"a filter skipped the last transactions", "0-1-51", "0-1-51", "0-1-30", "[]"},
		{"log_slave_updates is off", "0-1-51", "0-1-51", "", "[]"},
		{"stray write with a higher sequence number", "0-1-7", "0-1-6", "0-1-6,0-2-8", "[0-1-7]"},
		{"new master after a failover", "0-2-60", "0-2-60", "0-1-51,0-2-60", "[]"},
		{"behind in one of two domains", "0-1-51,1-1-9", "0-1-51,1-1-8", "0-1-51,1-1-8", "[1-1-9]"},
		{"domain that it never applied", "0-1-51,1-1-9", "0-1-51", "0-1-51", "[1-1-9]"},
		{"sequence numbers are not compared as text", "0-1-10", "0-1-9", "0-1-9", "[0-1-10]"},
	}
	for _, tt := range tests {
		unapplied, err := unappliedMariaDBGTIDs(tt.received, tt.slavePos, tt.binlogState)
		if err != nil || fmt.Sprintf("%v", unapplied) != tt.expected {
			t.Errorf("%s: expected %s, got %v, %v", tt.name, tt.expected, unapplied, err)
		}
	}
	for i := 0; i < 3; i++ {
		values := []string{"0-1-1", "0-1-1", "0-1-1"}
		values[i] = "garbage"
		if _, err := unappliedMariaDBGTIDs(values[0], values[1], values[2]); err == nil {
			t.Errorf("%v: expected an error", values)
		}
	}
}
