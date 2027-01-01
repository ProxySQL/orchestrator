package inst

import (
	"errors"
	"strings"
	"testing"

	test "github.com/proxysql/golib/tests"
)

var errCannotApply = errors.New("applier stopped on a duplicate key")

// receivedScenario is a dead master that wrote transactions 1-9, and two replicas that stopped replicating.
// i720 received and executed 1-8. i710 received 1-9 and executed 1-7, so only its relay log has 9.
func receivedScenario() (executedMost *Instance, receivedMost *Instance) {
	instances, instancesMap := generateTestInstances()
	applyGeneralGoodToGoReplicationParams(instances)
	executedMost, receivedMost = instancesMap[i720Key.StringCode()], instancesMap[i710Key.StringCode()]
	executedMost.RetrievedGtidSet, executedMost.ExecutedGtidSet = uuidA+":1-8", uuidA+":1-8"
	receivedMost.RetrievedGtidSet, receivedMost.ExecutedGtidSet = uuidA+":1-9", uuidA+":1-7"
	return executedMost, receivedMost
}

// drainOf stands in for applying the relay log: afterwards, a replica has executed all that it received.
// The given replicas cannot apply theirs.
func drainOf(broken ...*Instance) func(*Instance) (*Instance, error) {
	return func(replica *Instance) (*Instance, error) {
		for _, instance := range broken {
			if instance.Key.Equals(&replica.Key) {
				return replica, errCannotApply
			}
		}
		drained := *replica
		if replica.RetrievedGtidSet != "" {
			drained.ExecutedGtidSet += "," + replica.RetrievedGtidSet
		}
		if strings.HasSuffix(replica.RetrievedGtidSet, "-9") {
			drained.ExecBinlogCoordinates.LogPos = 90
		}
		return &drained, nil
	}
}

func keysOf(instances []*Instance) string {
	keys := []string{}
	for _, instance := range instances {
		keys = append(keys, instance.Key.Hostname)
	}
	return strings.Join(keys, ",")
}

func TestReceivedTransactionsMissingFrom(t *testing.T) {
	const uuidOfReplica, uuidOfGroup = "00019605-3333-3333-3333-333333333333", "00019606-4444-4444-4444-444444444444"
	for _, c := range []struct {
		description         string
		retrieved, executed string // of the other replica
		candidate           string // executed by the candidate
		expected            string
	}{
		{"both executed the same", uuidA + ":1-9", uuidA + ":1-9", uuidA + ":1-9", ""},
		{"the other received more", uuidA + ":1-9", uuidA + ":1-7", uuidA + ":1-8", uuidA + ":9"},
		{"the other executed more, and its relay log is gone", "", uuidA + ":1-9", uuidA + ":1-8", uuidA + ":9"},
		{"the other is behind", uuidA + ":1-5", uuidA + ":1-5", uuidA + ":1-9", ""},
		{"sets with line breaks, as MySQL returns them", uuidA + ":1-9,\n" + uuidB + ":1", "", uuidA + ":1-8", uuidA + ":9," + uuidB + ":1"},
		{"tagged transactions", uuidA + ":1-8:blue:1-2", "", uuidA + ":1-8:blue:1", uuidA + ":blue:2"},
		{"no GTID at all, as with MariaDB", "", "", "", ""},

		// A was the master before B, and B has died
		{"B wrote nothing yet, and only the other received A's last one", uuidA + ":1-9", uuidA + ":1-7", uuidA + ":1-8", uuidA + ":9"},
		{"B wrote 1-5, and only the other received A's last one", uuidA + ":1-9," + uuidB + ":1-5", uuidA + ":1-7", uuidA + ":1-8," + uuidB + ":1-5", uuidA + ":9"},
		{"the other executed A's last one, and its relay log is gone", uuidB + ":1-5", uuidA + ":1-9," + uuidB + ":1-5", uuidA + ":1-8," + uuidB + ":1-5", uuidA + ":9"},
		{"the candidate has all of A's, but only in its executed set", uuidA + ":8-9," + uuidB + ":1-5", uuidA + ":1-9," + uuidB + ":1-5", uuidA + ":1-9," + uuidB + ":1-5", ""},

		{"the group's UUID, as when the master is in a replication group", uuidOfGroup + ":1-9", uuidOfGroup + ":1-7", uuidOfGroup + ":1-8", uuidOfGroup + ":9"},
		{"a write on the other replica itself did not come from the master", uuidA + ":1-8", uuidA + ":1-8," + uuidOfReplica + ":1-3", uuidA + ":1-8", ""},
		{"such a write doesn't hide what is missing", uuidA + ":1-9", uuidA + ":1-7," + uuidOfReplica + ":1-3", uuidA + ":1-8", uuidA + ":9"},
	} {
		received, err := receivedByReplicas([]*Instance{{ServerUUID: uuidOfReplica, RetrievedGtidSet: c.retrieved, ExecutedGtidSet: c.executed}}, nil)
		if err != nil {
			t.Errorf("%s: %+v", c.description, err)
			continue
		}
		missing, err := received.missingFrom(&Instance{ExecutedGtidSet: c.candidate})
		if err != nil || missing.String() != c.expected {
			t.Errorf("%s: expected %q to be missing, got %q, error %+v", c.description, c.expected, missing, err)
		}
	}
}

// A was the master before B, and B has died. What orchestrator last read from B tells which executed transactions can have
// come from it. The candidate has executed A:1-8 and B:1-5, and the other replica's relay log is gone.
func TestReceivedTransactionsComparedWithDeadMaster(t *testing.T) {
	const uuidOfReplica, uuidOfSource, uuidOfGroup = "00019605-3333-3333-3333-333333333333", "00019607-5555-5555-5555-555555555555", "00019606-4444-4444-4444-444444444444"
	const executedByCandidate = uuidA + ":1-8," + uuidB + ":1-5"
	for _, c := range []struct {
		description         string
		master              *Instance // as last read
		serverUUID          string    // of the other replica
		retrieved, executed string    // of the other replica
		missing             string
	}{
		{"a transaction of another source, through a second channel", &Instance{ServerUUID: uuidB, ExecutedGtidSet: executedByCandidate},
			uuidOfReplica, uuidB + ":1-5", executedByCandidate + "," + uuidOfSource + ":1", ""},
		{"a write from when the replica had another UUID", &Instance{ServerUUID: uuidB, ExecutedGtidSet: executedByCandidate},
			uuidOfReplica, "", executedByCandidate + "," + uuidOfSource + ":7", ""},
		{"a write on the replica itself", &Instance{ServerUUID: uuidB, ExecutedGtidSet: executedByCandidate},
			uuidOfReplica, "", executedByCandidate + "," + uuidOfReplica + ":1-3", ""},

		{"a transaction of A that B is known to have", &Instance{ServerUUID: uuidB, ExecutedGtidSet: uuidA + ":1-9," + uuidB + ":1-5"},
			uuidOfReplica, "", uuidA + ":1-9," + uuidB + ":1-5", uuidA + ":9"},
		{"a transaction of A that B got after it was last read", &Instance{ServerUUID: uuidB, ExecutedGtidSet: uuidA + ":1-3"},
			uuidOfReplica, "", uuidA + ":1-9," + uuidB + ":1-5", uuidA + ":9"},
		{"A's first transaction, B was last read when it replicated from A and had none", &Instance{ServerUUID: uuidB, AncestryUUID: uuidA + "," + uuidB, ExecutedGtidSet: uuidOfGroup + ":1"},
			uuidOfReplica, "", uuidA + ":1-9," + uuidB + ":1-5", uuidA + ":9"},
		{"B's own transactions, written after it was last read", &Instance{ServerUUID: uuidB, ExecutedGtidSet: uuidA + ":1-8"},
			uuidOfReplica, "", uuidA + ":1-8," + uuidB + ":1-6", uuidB + ":6"},
		{"A is a replica now, and only it has its last transaction, which B had, too", &Instance{ServerUUID: uuidB, ExecutedGtidSet: uuidA + ":1-9"},
			uuidA, "", uuidA + ":1-9", uuidA + ":9"},
		{"A is a replica now, with a write that B never had", &Instance{ServerUUID: uuidB, ExecutedGtidSet: uuidA + ":1-8"},
			uuidA, "", uuidA + ":1-9", ""},
		{"what was received counts, whatever is known about B", &Instance{ServerUUID: uuidB, ExecutedGtidSet: executedByCandidate},
			uuidOfReplica, uuidOfGroup + ":1", executedByCandidate, uuidOfGroup + ":1"},
		{"a tagged transaction of A, after B was last read", &Instance{ServerUUID: uuidB, ExecutedGtidSet: uuidA + ":1-8"},
			uuidOfReplica, "", uuidA + ":1-8:blue:1", uuidA + ":blue:1"},

		// Nothing is known about B: rather refuse than lose a transaction
		{"B was never read", nil, uuidOfReplica, "", uuidA + ":1-9", uuidA + ":9"},
		{"B's GTID set is not known", &Instance{ServerUUID: uuidB}, uuidOfReplica, "", uuidA + ":1-9", uuidA + ":9"},
		{"B's GTID set cannot be read", &Instance{ServerUUID: uuidB, ExecutedGtidSet: "nonsense"}, uuidOfReplica, "", uuidA + ":1-9", uuidA + ":9"},
	} {
		received, err := receivedByReplicas([]*Instance{{ServerUUID: c.serverUUID, MasterUUID: uuidB, RetrievedGtidSet: c.retrieved, ExecutedGtidSet: c.executed}}, c.master)
		if err != nil {
			t.Errorf("%s: %+v", c.description, err)
			continue
		}
		missing, err := received.missingFrom(&Instance{ExecutedGtidSet: executedByCandidate})
		test.S(t).ExpectNil(err)
		if missing.String() != c.missing {
			t.Errorf("%s: expected %q to be missing, got %q", c.description, c.missing, missing)
		}
	}
}

func TestReceivedTransactionsUnreadable(t *testing.T) {
	// A set that cannot be read must never look empty
	_, err := receivedByReplicas([]*Instance{{RetrievedGtidSet: "nonsense"}}, nil)
	test.S(t).ExpectNotNil(err)
	_, err = receivedByReplicas([]*Instance{{ExecutedGtidSet: "nonsense"}}, nil)
	test.S(t).ExpectNotNil(err)
	received, err := receivedByReplicas([]*Instance{{RetrievedGtidSet: uuidA + ":1"}}, nil)
	test.S(t).ExpectNil(err)
	_, err = received.missingFrom(&Instance{ExecutedGtidSet: "nonsense"})
	test.S(t).ExpectNotNil(err)
}

func TestChooseDrainedCandidateReplica(t *testing.T) {
	choose := func(replicas []*Instance, broken ...*Instance) (candidate *Instance, ahead, equal, later, cannot []*Instance, err error) {
		sortInstances(replicas)
		received, err := receivedByReplicas(replicas, nil)
		test.S(t).ExpectNil(err)
		return chooseDrainedCandidateReplica(replicas, drainOf(broken...), received)
	}

	t.Run("the replica that received more is chosen, and the other one is moved below it", func(t *testing.T) {
		executedMost, receivedMost := receivedScenario()
		candidate, ahead, equal, later, cannot, err := choose([]*Instance{executedMost, receivedMost})
		test.S(t).ExpectNil(err)
		test.S(t).ExpectEquals(candidate.Key, receivedMost.Key)
		test.S(t).ExpectEquals(keysOf(later), keysOf([]*Instance{executedMost}))
		test.S(t).ExpectEquals(len(ahead)+len(equal)+len(cannot), 0)
	})
	t.Run("nobody is chosen if the replica that received more cannot apply it", func(t *testing.T) {
		executedMost, receivedMost := receivedScenario()
		candidate, ahead, equal, later, cannot, err := choose([]*Instance{executedMost, receivedMost}, receivedMost)
		test.S(t).ExpectTrue(candidate == nil)
		test.S(t).ExpectEquals(len(ahead)+len(equal)+len(later)+len(cannot), 0)
		// The operator has to see what is missing where, and why the other one was no option
		for _, expected := range []string{executedMost.Key.StringCode(), "lacks " + uuidA + ":9", receivedMost.Key.StringCode(), errCannotApply.Error()} {
			if err == nil || !strings.Contains(err.Error(), expected) {
				t.Errorf("expected %q in: %+v", expected, err)
			}
		}
	})
	t.Run("nobody is chosen if what is missing came from an earlier master", func(t *testing.T) {
		executedMost, receivedMost := receivedScenario() // all from A. Since then, B took over, wrote 1-5, and died
		executedMost.RetrievedGtidSet, executedMost.ExecutedGtidSet = uuidB+":1-5", executedMost.ExecutedGtidSet+","+uuidB+":1-5"
		receivedMost.RetrievedGtidSet += "," + uuidB + ":1-5"
		candidate, _, _, _, _, err := choose([]*Instance{executedMost, receivedMost}, receivedMost)
		test.S(t).ExpectTrue(candidate == nil)
		if err == nil || !strings.Contains(err.Error(), "lacks "+uuidA+":9") {
			t.Errorf("expected the error to name what is missing, got: %+v", err)
		}
	})
	t.Run("a must_not replica with a second source doesn't stop the others from being chosen", func(t *testing.T) {
		candidateReplica, reporting := receivedScenario()
		reporting.RetrievedGtidSet, reporting.ExecutedGtidSet = uuidA+":1-8", uuidA+":1-8,"+uuidB+":1"
		reporting.PromotionRule = MustNotPromoteRule
		replicas := []*Instance{candidateReplica, reporting}
		sortInstances(replicas)
		received, err := receivedByReplicas(replicas, &Instance{ServerUUID: uuidA, ExecutedGtidSet: uuidA + ":1-8"})
		test.S(t).ExpectNil(err)
		chosen, _, _, _, _, err := chooseDrainedCandidateReplica(replicas, drainOf(), received)
		test.S(t).ExpectNil(err)
		if chosen == nil || !chosen.Key.Equals(&candidateReplica.Key) {
			t.Errorf("expected %+v to be chosen, got %+v", candidateReplica.Key, chosen)
		}
	})
	t.Run("the first replica is chosen if it has everything, although another one is broken", func(t *testing.T) {
		executedMost, broken := receivedScenario()
		broken.RetrievedGtidSet = uuidA + ":1-8"
		candidate, _, _, _, _, err := choose([]*Instance{executedMost, broken}, broken)
		test.S(t).ExpectNil(err)
		test.S(t).ExpectEquals(candidate.Key, executedMost.Key)
	})
	t.Run("a replica that could not be drained is reported, if another one is chosen", func(t *testing.T) {
		for _, withCheck := range []bool{true, false} {
			// slow executed more, so it is tried first. When other has applied its relay log, slow could be moved below it.
			slow, other := receivedScenario()
			replicas := []*Instance{slow, other}
			sortInstances(replicas)
			var received gtidRanges
			if withCheck {
				var err error
				received, err = receivedByReplicas(replicas, nil)
				test.S(t).ExpectNil(err)
			}
			candidate, ahead, equal, later, cannot, err := chooseDrainedCandidateReplica(replicas, drainOf(slow), received)
			test.S(t).ExpectNil(err)
			test.S(t).ExpectEquals(candidate.Key, other.Key)
			test.S(t).ExpectEquals(keysOf(ahead), keysOf([]*Instance{slow}))
			test.S(t).ExpectEquals(len(equal)+len(later)+len(cannot), 0) // moving it would delete its relay log
		}
	})
	t.Run("it is reported too if the chosen one cannot supply the others, without the check", func(t *testing.T) {
		slow, other := receivedScenario()
		other.LogBinEnabled = false
		replicas := []*Instance{slow, other}
		sortInstances(replicas)
		candidate, ahead, _, _, _, err := chooseDrainedCandidateReplica(replicas, drainOf(slow), nil)
		test.S(t).ExpectNotNil(err)
		test.S(t).ExpectEquals(candidate.Key, other.Key)
		test.S(t).ExpectEquals(keysOf(ahead), keysOf([]*Instance{slow}))
	})
	t.Run("it is reported too if the chosen one cannot supply the others", func(t *testing.T) {
		slow, other := receivedScenario()
		other.RetrievedGtidSet, other.ExecutedGtidSet = uuidA+":1-8", uuidA+":1-8"
		slow.LogBinEnabled, other.LogBinEnabled = false, false
		candidate, ahead, _, _, _, err := choose([]*Instance{slow, other}, slow)
		test.S(t).ExpectNotNil(err)
		test.S(t).ExpectEquals(candidate.Key, other.Key)
		test.S(t).ExpectEquals(keysOf(ahead), keysOf([]*Instance{slow}))
	})
	t.Run("every replica is drained at most once, and is moved at most once", func(t *testing.T) {
		executedMost, receivedMost := receivedScenario()
		furthestBehind := *executedMost // so that the chosen replica is in the middle of the list
		furthestBehind.Key, furthestBehind.ServerID, furthestBehind.ExecBinlogCoordinates.LogPos = i730Key, 730, 5
		drained := []*Instance{}
		replicas := []*Instance{executedMost, &furthestBehind, receivedMost}
		sortInstances(replicas)
		before := keysOf(replicas)
		received, err := receivedByReplicas(replicas, nil)
		test.S(t).ExpectNil(err)
		candidate, ahead, equal, later, cannot, err := chooseDrainedCandidateReplica(replicas, func(replica *Instance) (*Instance, error) {
			drained = append(drained, replica)
			return drainOf()(replica)
		}, received)
		test.S(t).ExpectNil(err)
		test.S(t).ExpectEquals(candidate.Key, receivedMost.Key)
		test.S(t).ExpectEquals(keysOf(drained), "i720,i710")
		test.S(t).ExpectEquals(keysOf(later), "i730,i720")
		test.S(t).ExpectEquals(len(ahead)+len(equal)+len(cannot), 0)
		test.S(t).ExpectEquals(keysOf(replicas), before) // the caller still uses its list
	})
	t.Run("if every replica is banned, the error and the list of lost replicas stay the same", func(t *testing.T) {
		executedMost, receivedMost := receivedScenario()
		executedMost.PromotionRule, receivedMost.PromotionRule = MustNotPromoteRule, MustNotPromoteRule
		candidate, ahead, _, _, _, err := choose([]*Instance{executedMost, receivedMost})
		test.S(t).ExpectTrue(candidate == nil)
		test.S(t).ExpectEquals(len(ahead), 2)
		test.S(t).ExpectEquals(err.Error(), "chooseCandidateReplica: no candidate replica found")
	})
	t.Run("nobody is chosen if only a must_not replica received everything", func(t *testing.T) {
		executedMost, receivedMost := receivedScenario()
		receivedMost.PromotionRule = MustNotPromoteRule
		candidate, _, _, _, _, err := choose([]*Instance{executedMost, receivedMost})
		test.S(t).ExpectTrue(candidate == nil)
		test.S(t).ExpectNotNil(err)
	})
	t.Run("a replica that cannot supply others is no way around the check", func(t *testing.T) {
		// Without binary logs on either replica, chooseCandidateReplica returns one together with an error, and recovery promotes it
		executedMost, receivedMost := receivedScenario()
		executedMost.LogBinEnabled, receivedMost.LogBinEnabled = false, false
		candidate, _, _, _, _, err := choose([]*Instance{executedMost, receivedMost}, receivedMost)
		test.S(t).ExpectTrue(candidate == nil)
		test.S(t).ExpectNotNil(err)
		candidate, _, _, _, _, err = choose([]*Instance{executedMost, receivedMost})
		test.S(t).ExpectEquals(candidate.Key, receivedMost.Key)
		test.S(t).ExpectNotNil(err) // as before: the others cannot be moved below it
	})
	t.Run("without the check, nothing changes", func(t *testing.T) {
		executedMost, receivedMost := receivedScenario()
		replicas := []*Instance{executedMost, receivedMost}
		sortInstances(replicas)
		candidate, _, _, _, _, err := chooseDrainedCandidateReplica(replicas, drainOf(receivedMost), nil)
		test.S(t).ExpectNil(err)
		test.S(t).ExpectEquals(candidate.Key, executedMost.Key)
	})
}
