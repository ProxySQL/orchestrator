package inst

import (
	"fmt"
	"strings"

	"github.com/proxysql/golib/log"
)

// When a master dies, a transaction may exist only in the relay log of one replica, and with semi-sync replication the
// client was told that it is safe. The functions in this file find out whether a replica has everything that any other
// replica received, before one is promoted and the others are moved below it, which deletes their relay logs.

// deadMasterHistory is what orchestrator knows about the transactions that a dead master had
type deadMasterHistory struct {
	executed gtidRanges      // when it was last read, so the newest may be absent
	servers  map[string]bool // UUIDs of the servers whose transactions it had, or can have had since
}

// readDeadMasterHistory returns nil if it isn't known what the master executed
func readDeadMasterHistory(master *Instance) *deadMasterHistory {
	if master == nil {
		return nil
	}
	executed, err := parseGtidRanges(master.ExecutedGtidSet)
	if err != nil || executed.isEmpty() {
		return nil
	}
	history := &deadMasterHistory{executed: executed, servers: map[string]bool{}}
	for key := range executed {
		history.servers[gtidServerUUID(key)] = true
	}
	for _, uuid := range append(strings.Split(master.AncestryUUID, ","), master.ServerUUID) {
		history.servers[strings.ToLower(strings.TrimSpace(uuid))] = true
	}
	return history
}

// executedFromMaster returns which transactions a replica executed that came, or may have come, from the dead master
func (history *deadMasterHistory) executedFromMaster(executed gtidRanges, replica *Instance) gtidRanges {
	if history == nil {
		return executed.withoutUUID(replica.ServerUUID)
	}
	// Another source of the replica, or a UUID that it had before, is not among these servers. What the servers wrote counts
	// even if the master is not known to have it, because it may have got it after it was last read. Only for writes of the
	// replica itself, the master must be known to have them: then the replica was a master before.
	return executed.ofServers(history.servers).withoutUUID(replica.ServerUUID).union(executed.intersection(history.executed))
}

// receivedByReplicas returns the transactions that at least one of the replicas received from the dead master.
// It expects replicas that were read after they stopped receiving, and the master as it was last read, or nil.
// Whose UUID a transaction carries doesn't matter: a dead master passes on what it got from an earlier master, too.
func receivedByReplicas(replicas []*Instance, master *Instance) (gtidRanges, error) {
	received := gtidRanges{}
	history := readDeadMasterHistory(master)
	for _, replica := range replicas {
		retrieved, err := parseGtidRanges(replica.RetrievedGtidSet)
		if err != nil {
			return nil, fmt.Errorf("cannot read what %+v received: %+v", replica.Key, err)
		}
		// The relay log may be gone, so what was executed counts as well. But what never came from the master must not stop
		// the others from being promoted.
		executed, err := parseGtidRanges(replica.ExecutedGtidSet)
		if err != nil {
			return nil, fmt.Errorf("cannot read what %+v executed: %+v", replica.Key, err)
		}
		received = received.union(retrieved).union(history.executedFromMaster(executed, replica))
	}
	if history == nil && !received.isEmpty() {
		_ = log.Warningf("It is not known which transactions the dead master executed. All that its replicas executed count as received from it, except their own writes")
	}
	return received, nil
}

// missingFrom returns what is in this set and was not executed by the given instance
func (set gtidRanges) missingFrom(instance *Instance) (gtidRanges, error) {
	executed, err := parseGtidRanges(instance.ExecutedGtidSet)
	if err != nil {
		return nil, fmt.Errorf("cannot read what %+v executed: %+v", instance.Key, err)
	}
	return set.difference(executed), nil
}

// checkExecuted returns an error that names the transactions of this set that the given instance did not execute, if any
func (set gtidRanges) checkExecuted(instance *Instance) error {
	missing, err := set.missingFrom(instance)
	if err != nil {
		return err
	}
	if !missing.isEmpty() {
		return fmt.Errorf("it lacks %s, which another replica received", missing)
	}
	return nil
}
