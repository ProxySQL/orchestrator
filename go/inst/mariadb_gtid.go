/*
   Copyright 2019 GitHub Inc.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package inst

import (
	"fmt"
	"strconv"
	"strings"
)

// mariaDBGTID is a MariaDB GTID, such as 0-1-51
type mariaDBGTID struct {
	domain   uint32
	server   uint32
	sequence uint64
}

func (gtid mariaDBGTID) String() string {
	return fmt.Sprintf("%d-%d-%d", gtid.domain, gtid.server, gtid.sequence)
}

// parseMariaDBGTIDs parses a comma-separated list of GTIDs, such as the value of gtid_slave_pos
func parseMariaDBGTIDs(list string) (gtids []mariaDBGTID, err error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	for _, token := range strings.Split(list, ",") {
		token = strings.TrimSpace(token)
		parts := strings.Split(token, "-")
		if len(parts) != 3 {
			return nil, fmt.Errorf("invalid MariaDB GTID %q in %q", token, list)
		}
		numbers := [3]uint64{}
		for i, bits := range []int{32, 32, 64} {
			if numbers[i], err = strconv.ParseUint(parts[i], 10, bits); err != nil {
				return nil, fmt.Errorf("invalid MariaDB GTID %q in %q: %+v", token, list, err)
			}
		}
		gtids = append(gtids, mariaDBGTID{domain: uint32(numbers[0]), server: uint32(numbers[1]), sequence: numbers[2]})
	}
	return gtids, nil
}

// unappliedMariaDBGTIDs returns those of the last received GTIDs (Gtid_IO_Pos) that a replica did not apply yet.
// gtid_slave_pos has the last replicated transaction of each domain, and gtid_binlog_state has the last one of each
// domain and server in the replica's own binary logs. Either can be missing a transaction that the other one has:
// gtid_slave_pos what the replica wrote when it was a master, gtid_binlog_state what a replication filter skipped.
func unappliedMariaDBGTIDs(received, slavePos, binlogState string) (unapplied []mariaDBGTID, err error) {
	receivedGTIDs, err := parseMariaDBGTIDs(received)
	if err != nil {
		return nil, err
	}
	slaveGTIDs, err := parseMariaDBGTIDs(slavePos)
	if err != nil {
		return nil, err
	}
	binlogGTIDs, err := parseMariaDBGTIDs(binlogState)
	if err != nil {
		return nil, err
	}
	for _, gtid := range receivedGTIDs {
		applied := false
		for _, slaveGTID := range slaveGTIDs {
			applied = applied || (slaveGTID.domain == gtid.domain && slaveGTID.sequence >= gtid.sequence)
		}
		for _, binlogGTID := range binlogGTIDs {
			applied = applied || (binlogGTID.domain == gtid.domain && binlogGTID.server == gtid.server && binlogGTID.sequence >= gtid.sequence)
		}
		if !applied {
			unapplied = append(unapplied, gtid)
		}
	}
	return unapplied, nil
}
