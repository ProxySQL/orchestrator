package inst

import (
	"fmt"
)

// When a master dies, a transaction may exist only in the relay log of one replica, and with semi-sync replication the
// client was told that it is safe. The functions in this file find out whether a replica has everything that any other
// replica received, before one is promoted and the others are moved below it, which deletes their relay logs.

// masterUUIDOf returns the server UUID of a (possibly dead) master, or "" if neither the backend nor its replicas know it
func masterUUIDOf(master *Instance, replicas []*Instance) string {
	if master != nil && master.ServerUUID != "" {
		return master.ServerUUID
	}
	for _, replica := range replicas {
		if replica.MasterUUID != "" && replica.MasterUUID != "No" {
			return replica.MasterUUID
		}
	}
	return ""
}

// receivedFromMaster returns the transactions of the given master that at least one of the replicas received or executed.
// It expects replicas that were read after they stopped receiving. A write on a replica itself doesn't count.
func receivedFromMaster(replicas []*Instance, masterUUID string) (gtidRanges, error) {
	received := gtidRanges{}
	for _, replica := range replicas {
		for _, set := range []string{replica.RetrievedGtidSet, replica.ExecutedGtidSet} {
			ranges, err := parseGtidRanges(set)
			if err != nil {
				return nil, fmt.Errorf("cannot read the GTID sets of %+v: %+v", replica.Key, err)
			}
			received = received.union(ranges)
		}
	}
	return received.retainUUID(masterUUID), nil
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
