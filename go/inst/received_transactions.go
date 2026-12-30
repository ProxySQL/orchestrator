package inst

import (
	"fmt"
)

// When a master dies, a transaction may exist only in the relay log of one replica, and with semi-sync replication the
// client was told that it is safe. The functions in this file find out whether a replica has everything that any other
// replica received, before one is promoted and the others are moved below it, which deletes their relay logs.

// receivedByReplicas returns the transactions that at least one of the replicas received, or executed and did not write itself.
// It expects replicas that were read after they stopped receiving.
// Whose UUID a transaction carries doesn't matter: a dead master passes on what it got from an earlier master, too.
func receivedByReplicas(replicas []*Instance) (gtidRanges, error) {
	received := gtidRanges{}
	for _, replica := range replicas {
		retrieved, err := parseGtidRanges(replica.RetrievedGtidSet)
		if err != nil {
			return nil, fmt.Errorf("cannot read what %+v received: %+v", replica.Key, err)
		}
		// The relay log may be gone, so what was executed counts as well. But a write on the replica itself never came
		// from the master, and must not stop the others from being promoted.
		executed, err := parseGtidRanges(replica.ExecutedGtidSet)
		if err != nil {
			return nil, fmt.Errorf("cannot read what %+v executed: %+v", replica.Key, err)
		}
		received = received.union(retrieved).union(executed.withoutUUID(replica.ServerUUID))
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
