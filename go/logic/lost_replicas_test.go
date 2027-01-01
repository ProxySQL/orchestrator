package logic

import (
	"testing"

	"github.com/proxysql/orchestrator/go/inst"
)

func TestRegroupedReplicaIsSuccessor(t *testing.T) {
	leftBehind, couldNotMove := &inst.Instance{LeftBehind: true}, &inst.Instance{}
	for _, tt := range []struct {
		name     string
		lost     []*inst.Instance
		expected bool
	}{
		{"every sibling was moved below it", nil, true},
		{"a sibling could not apply its relay log, or did not answer", []*inst.Instance{leftBehind}, true},
		{"a sibling could not be moved below it", []*inst.Instance{couldNotMove}, false},
		{"both", []*inst.Instance{leftBehind, couldNotMove}, false},
	} {
		if actual := tookOverSiblings(tt.lost); actual != tt.expected {
			t.Errorf("%s: expected %t, got %t", tt.name, tt.expected, actual)
		}
	}
}

// A co-master that is still the only writable server must not go into downtime: that turns off its own recovery
func TestRemainingCoMasterIsNotLost(t *testing.T) {
	coMaster := &inst.Instance{Key: inst.InstanceKey{Hostname: "co-master", Port: 3306}, LeftBehind: true}
	other := &inst.Instance{Key: inst.InstanceKey{Hostname: "other", Port: 3306}}
	promoted := &inst.Instance{Key: inst.InstanceKey{Hostname: "promoted", Port: 3306}}
	for _, tt := range []struct {
		name     string
		promoted *inst.Instance
		expected int
	}{
		{"nobody is promoted", nil, 1},
		{"another replica is promoted", promoted, 2},
	} {
		lost := lostInCoMasterRecovery([]*inst.Instance{coMaster, other}, tt.promoted, &coMaster.Key)
		if len(lost) != tt.expected || lost[len(lost)-1] != other {
			t.Errorf("%s: expected %d lost replicas, got %d", tt.name, tt.expected, len(lost))
		}
	}
}
