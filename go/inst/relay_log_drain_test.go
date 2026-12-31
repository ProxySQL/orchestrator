package inst

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/proxysql/orchestrator/go/config"
	"github.com/proxysql/orchestrator/go/db"
)

// fakeMariaDBReplica answers the queries that orchestrator sends to a MariaDB replica of a dead master. Like the real
// server, it deletes its relay log when replication starts while both threads are stopped and it uses GTID.
type fakeMariaDBReplica struct {
	sync.Mutex
	listener net.Listener

	ioRunning, sqlRunning string // as in SHOW SLAVE STATUS
	usingGTID             string
	received, applied     int  // transactions 0-1-1 to 0-1-N
	incomplete            bool // the relay log ends with a part of transaction received+1
	appliedPerRead        int  // progress of a running SQL thread, each time its status is read
	failsAt               int  // the SQL thread stops with an error when it gets to this transaction
	sqlDelay              int
	arrivesAtStop         int  // transactions that arrive just before the IO thread is stopped
	arrivesPerRead        int  // transactions that arrive each time the status is read, while the IO thread is connected
	restarted             bool // the server restarted without starting replication: it no longer knows its Gtid_IO_Pos
	noBinlog              bool
	unreachable           bool

	deleted    int // received transactions that were deleted before they were applied
	statements []string
}

func newFakeMariaDBReplica(t *testing.T, replica *fakeMariaDBReplica) *Instance {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	replica.listener = listener
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go replica.serve(conn)
		}
	}()
	return &Instance{
		Key:              InstanceKey{Hostname: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port},
		Version:          "10.11.9-MariaDB-log",
		UsingMariaDBGTID: replica.usingGTID != "No",
	}
}

func (fake *fakeMariaDBReplica) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	sequence := byte(0)
	send := func(payload []byte) {
		header := []byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), sequence}
		sequence++
		_, _ = conn.Write(append(header, payload...))
	}
	receive := func() ([]byte, error) {
		header := make([]byte, 4)
		if _, err := io.ReadFull(conn, header); err != nil {
			return nil, err
		}
		payload := make([]byte, int(header[0])|int(header[1])<<8|int(header[2])<<16)
		_, err := io.ReadFull(conn, payload)
		sequence = header[3] + 1
		return payload, err
	}
	lengthEncoded := func(s string) []byte {
		return append([]byte{0xfc, byte(len(s)), byte(len(s) >> 8)}, s...)
	}
	ok := []byte{0, 0, 0, 2, 0, 0, 0}
	eof := []byte{0xfe, 0, 0, 2, 0}

	// CLIENT_PROTOCOL_41, CLIENT_SECURE_CONNECTION, CLIENT_PLUGIN_AUTH
	greeting := append([]byte{10}, "10.11.9-MariaDB-log\x00"...)
	greeting = append(greeting, 1, 0, 0, 0)
	greeting = append(greeting, "12345678\x00"...)
	greeting = append(greeting, 0x00, 0x82, 33, 2, 0, 0x08, 0x00, 21)
	greeting = append(greeting, make([]byte, 10)...)
	greeting = append(greeting, "123456789012\x00mysql_native_password\x00"...)
	if fake.isUnreachable() {
		return
	}
	send(greeting)
	if _, err := receive(); err != nil {
		return
	}
	send(ok)
	for {
		command, err := receive()
		if err != nil || len(command) == 0 || command[0] == 1 || fake.isUnreachable() {
			return
		}
		if command[0] != 3 {
			send(ok)
			continue
		}
		columns, rows := fake.query(string(command[1:]))
		if columns == nil {
			send(ok)
			continue
		}
		send([]byte{byte(len(columns))})
		for _, column := range columns {
			definition := []byte{}
			for _, s := range []string{"def", "", "", "", column, column} {
				definition = append(definition, lengthEncoded(s)...)
			}
			definition = append(definition, 0x0c, 33, 0)
			definition = binary.LittleEndian.AppendUint32(definition, 1024)
			send(append(definition, 0xfd, 0, 0, 0, 0, 0))
		}
		send(eof)
		for _, row := range rows {
			values := []byte{}
			for _, value := range row {
				values = append(values, lengthEncoded(value)...)
			}
			send(values)
		}
		send(eof)
	}
}

func (fake *fakeMariaDBReplica) isUnreachable() bool {
	fake.Lock()
	defer fake.Unlock()
	return fake.unreachable
}

// query returns nil columns for a statement without a result set
func (fake *fakeMariaDBReplica) query(query string) (columns []string, rows [][]string) {
	fake.Lock()
	defer fake.Unlock()

	gtid := func(sequence int) string {
		if sequence == 0 {
			return ""
		}
		return fmt.Sprintf("0-1-%d", sequence)
	}
	position := func(transactions int) string { return fmt.Sprintf("%d", 1000+100*transactions) }
	start := func() {
		if fake.ioRunning == "No" && fake.sqlRunning == "No" && fake.usingGTID != "No" {
			fake.deleted += fake.received - fake.applied
			fake.received, fake.incomplete, fake.restarted = fake.applied, false, false
		}
	}
	stopIO := func() {
		if fake.ioRunning == "Yes" {
			fake.received, fake.arrivesAtStop = fake.received+fake.arrivesAtStop, 0
		}
		fake.ioRunning = "No"
	}
	ioPos := gtid(fake.received)
	if fake.restarted {
		ioPos = ""
	}
	logBin := "1"
	if fake.noBinlog {
		logBin = "0"
	}
	lower := strings.ToLower(strings.TrimSpace(query))
	if strings.HasPrefix(lower, "start ") || strings.HasPrefix(lower, "stop ") || strings.HasPrefix(lower, "change master ") {
		fake.statements = append(fake.statements, lower)
	}
	switch {
	case lower == "start slave":
		start()
		fake.ioRunning, fake.sqlRunning = "Connecting", "Yes"
	case lower == "start slave sql_thread":
		start()
		fake.sqlRunning = "Yes"
	case lower == "start slave io_thread":
		start()
		fake.ioRunning = "Yes"
	case lower == "stop slave":
		stopIO()
		fake.sqlRunning = "No"
	case lower == "stop slave io_thread":
		stopIO()
	case strings.HasPrefix(lower, "change master "):
		fake.deleted += fake.received - fake.applied
		fake.received, fake.incomplete = fake.applied, false
	case lower == "show slave status":
		for i := 0; i < fake.appliedPerRead && fake.sqlRunning == "Yes" && fake.applied < fake.received; i++ {
			if fake.applied+1 == fake.failsAt {
				fake.sqlRunning = "No"
				break
			}
			fake.applied++
		}
		if fake.ioRunning == "Yes" {
			fake.received += fake.arrivesPerRead
			ioPos = gtid(fake.received)
		}
		read := position(fake.received)
		if fake.incomplete {
			read += "0"
		}
		return []string{"Slave_IO_Running", "Slave_SQL_Running", "Master_Log_File", "Read_Master_Log_Pos",
				"Relay_Master_Log_File", "Exec_Master_Log_Pos", "Master_Host", "Master_Port", "Master_User",
				"Using_Gtid", "Gtid_IO_Pos", "SQL_Delay", "Last_SQL_Error", "Last_IO_Error"},
			[][]string{{fake.ioRunning, fake.sqlRunning, "mysql-bin.000001", read,
				"mysql-bin.000001", position(fake.applied), "127.0.0.2", "3306", "repl",
				fake.usingGTID, ioPos, fmt.Sprintf("%d", fake.sqlDelay), "", ""}}
	case strings.Contains(lower, "gtid_slave_pos") && strings.Contains(lower, "gtid_binlog_state"):
		return []string{"slave_pos", "binlog_state"}, [][]string{{gtid(fake.applied), gtid(fake.applied)}}
	case lower == "select @@global.version":
		return []string{"version"}, [][]string{{"10.11.9-MariaDB-log"}}
	case strings.HasPrefix(lower, "select @@global.hostname"):
		return []string{"hostname", "report_host", "server_id", "version_comment", "read_only", "binlog_format", "log_bin", "log_slave_updates"},
			[][]string{{"127.0.0.1", "", fmt.Sprintf("%d", fake.listener.Addr().(*net.TCPAddr).Port), "MariaDB", "1", "ROW", logBin, "1"}}
	case strings.HasPrefix(lower, "show global status like 'uptime'"):
		return []string{"Variable_name", "Value"}, [][]string{{"Uptime", "1000"}}
	case strings.HasPrefix(lower, "show "), strings.HasPrefix(lower, "select "):
		return []string{"none"}, nil
	}
	return nil, nil
}

func (fake *fakeMariaDBReplica) expect(t *testing.T, ioRunning, sqlRunning string, applied, deleted int) {
	t.Helper()
	fake.Lock()
	defer fake.Unlock()
	if fake.deleted != deleted {
		t.Errorf("%d received transactions were deleted unapplied, expected %d; statements: %q", fake.deleted, deleted, fake.statements)
	}
	if fake.applied != applied {
		t.Errorf("applied %d transactions, expected %d; statements: %q", fake.applied, applied, fake.statements)
	}
	if fake.ioRunning != ioRunning || fake.sqlRunning != sqlRunning {
		t.Errorf("IO thread: %s, SQL thread: %s, expected %s, %s; statements: %q", fake.ioRunning, fake.sqlRunning, ioRunning, sqlRunning, fake.statements)
	}
}

func setupRelayLogDrainTest(t *testing.T) {
	t.Helper()
	original := *config.Config
	config.Config.BackendDB = "sqlite"
	config.Config.SQLite3DataFile = filepath.Join(t.TempDir(), "orchestrator.sqlite3")
	config.Config.MySQLTopologyUser = "orchestrator"
	originalNoop, noop := config.RuntimeCLIFlags.Noop, false
	config.RuntimeCLIFlags.Noop = &noop
	originalSkip, skip := config.RuntimeCLIFlags.SkipUnresolve, false
	config.RuntimeCLIFlags.SkipUnresolve = &skip
	t.Cleanup(func() {
		*config.Config, config.RuntimeCLIFlags.Noop, config.RuntimeCLIFlags.SkipUnresolve = original, originalNoop, originalSkip
	})
	if _, err := db.OpenOrchestrator(); err != nil {
		t.Fatal(err)
	}
	InitializeInstanceDaoCaches()
	// Otherwise they are resolved in the background, which can still be running when the configuration is restored
	for _, hostname := range []string{"127.0.0.1", "127.0.0.2"} {
		getHostnameResolvesLightweightCache().Set(hostname, hostname, 0)
	}
}

// recoverFrom stops and then drains a replica, as the recovery of a dead master does with the replica it wants to promote
func recoverFrom(replica *Instance, stopTimeout, drainTimeout time.Duration) (*Instance, error) {
	stopped := StopReplicas([]*Instance{replica}, StopReplicationNice, stopTimeout)
	if len(stopped) != 1 || stopped[0] == nil {
		return nil, fmt.Errorf("StopReplicas lost the replica: %+v", stopped)
	}
	return ensureReplicaRelayDrained(stopped[0], drainTimeout)
}

func TestMariaDBReplicaThatIsBehindKeepsItsRelayLog(t *testing.T) {
	setupRelayLogDrainTest(t)
	tests := []struct {
		name                  string
		replica               *fakeMariaDBReplica
		drained               bool
		ioRunning, sqlRunning string
		applied               int
	}{
		{
			"catches up in the second wait",
			&fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 5, appliedPerRead: 2},
			true, "No", "No", 20,
		},
		{
			"SQL thread was stopped",
			&fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "No", usingGTID: "Slave_Pos", received: 20, applied: 5, appliedPerRead: 2},
			true, "No", "No", 20,
		},
		{
			"does not catch up in time",
			&fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Current_Pos", received: 5000, applied: 0, appliedPerRead: 1},
			false, "Connecting", "Yes", -1,
		},
		{
			"cannot apply a transaction",
			&fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 5, appliedPerRead: 3, failsAt: 10},
			false, "Connecting", "No", 9,
		},
		{
			"both threads were stopped",
			&fakeMariaDBReplica{ioRunning: "No", sqlRunning: "No", usingGTID: "Slave_Pos", received: 20, applied: 5, appliedPerRead: 3},
			false, "No", "No", 5,
		},
		{
			"the server restarted, and did not start replication",
			&fakeMariaDBReplica{ioRunning: "No", sqlRunning: "No", usingGTID: "Slave_Pos", received: 20, applied: 5, appliedPerRead: 3, restarted: true},
			false, "No", "No", 5,
		},
		{
			"the server restarted, and there is nothing left to apply",
			&fakeMariaDBReplica{ioRunning: "No", sqlRunning: "No", usingGTID: "Slave_Pos", received: 20, applied: 20, restarted: true},
			true, "No", "No", 20,
		},
		{
			"cannot apply a transaction, and the master is alive",
			&fakeMariaDBReplica{ioRunning: "Yes", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 5, appliedPerRead: 3, failsAt: 10, arrivesPerRead: 1},
			false, "Yes", "No", 9,
		},
		{
			"IO thread was stopped, and the SQL thread fails",
			&fakeMariaDBReplica{ioRunning: "No", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 5, appliedPerRead: 3, failsAt: 10},
			false, "No", "No", 9,
		},
		{
			"replicates with a delay",
			&fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 5, sqlDelay: 3600},
			false, "Connecting", "Yes", 5,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			instance := newFakeMariaDBReplica(t, tt.replica)
			drained, err := recoverFrom(instance, time.Second, 4*time.Second)
			if tt.drained && (err != nil || !drained.SQLThreadUpToDate()) {
				t.Errorf("expected the replica to be drained, got %v", err)
			}
			if !tt.drained && err == nil {
				t.Errorf("expected an error: the replica did not apply all it received")
			}
			applied := tt.applied
			if applied < 0 {
				applied = tt.replica.applied
			}
			tt.replica.expect(t, tt.ioRunning, tt.sqlRunning, applied, 0)
		})
	}
}

// A master can die while it sends a transaction. No replica can ever apply that part, so it must not block a recovery.
func TestMariaDBReplicaWithIncompleteTransactionIsDrained(t *testing.T) {
	setupRelayLogDrainTest(t)
	for name, replica := range map[string]*fakeMariaDBReplica{
		"running": {ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 18, appliedPerRead: 3, incomplete: true},
		"stopped": {ioRunning: "No", sqlRunning: "No", usingGTID: "Slave_Pos", received: 20, applied: 20, appliedPerRead: 3, incomplete: true},
		"delayed": {ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 20, sqlDelay: 3600, incomplete: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			instance := newFakeMariaDBReplica(t, replica)
			drained, err := recoverFrom(instance, time.Second, 4*time.Second)
			if err != nil || !drained.SQLThreadUpToDate() {
				t.Errorf("expected the replica to be drained, got %v", err)
			}
			replica.expect(t, "No", "No", 20, 0)
		})
	}
}

// A forced failover can start while the master is alive. It then sends transactions until the IO thread is stopped.
func TestMariaDBReplicaOfABusyMasterIsDrained(t *testing.T) {
	setupRelayLogDrainTest(t)
	for _, tt := range []struct {
		name    string
		replica *fakeMariaDBReplica
		applied int
	}{
		{
			"more arrives after it caught up",
			&fakeMariaDBReplica{ioRunning: "Yes", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 18, appliedPerRead: 1, arrivesAtStop: 3},
			23,
		},
		{
			"more arrives, and it was up to date from the start",
			&fakeMariaDBReplica{ioRunning: "Yes", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 20, appliedPerRead: 1, arrivesAtStop: 3},
			23,
		},
		{
			"the last transaction is incomplete",
			&fakeMariaDBReplica{ioRunning: "Yes", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 18, appliedPerRead: 1, arrivesAtStop: 3, incomplete: true},
			23,
		},
		{
			"keeps up, but is never seen without something to apply",
			&fakeMariaDBReplica{ioRunning: "Yes", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 50, applied: 20, appliedPerRead: 20, arrivesPerRead: 2},
			-1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			instance := newFakeMariaDBReplica(t, tt.replica)
			drained, err := recoverFrom(instance, 3*time.Second, 4*time.Second)
			if err != nil || !drained.SQLThreadUpToDate() {
				t.Errorf("expected the replica to be drained, got %v", err)
			}
			if tt.applied < 0 {
				tt.applied = tt.replica.received
			}
			tt.replica.expect(t, "No", "No", tt.applied, 0)
		})
	}
}

// If the last transactions to arrive cannot be applied, the relay log has to stay.
func TestMariaDBTransactionsThatArriveLateAndFailAreKept(t *testing.T) {
	setupRelayLogDrainTest(t)
	replica := &fakeMariaDBReplica{ioRunning: "Yes", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 20, appliedPerRead: 1, arrivesAtStop: 3, failsAt: 22}
	instance := newFakeMariaDBReplica(t, replica)
	if _, err := recoverFrom(instance, time.Second, time.Second); err == nil {
		t.Errorf("expected an error: the replica did not apply all it received")
	}
	replica.expect(t, "No", "No", 21, 0)
}

// A replica that cannot supply others, for example without binary logs, is promoted if there is no better one. The others are
// not moved below it, but it must still have applied what it received.
func TestMariaDBReplicaThatCannotSupplyOthersIsDrained(t *testing.T) {
	setupRelayLogDrainTest(t)
	config.Config.InstanceBulkOperationsWaitTimeoutSeconds = 1
	refused := func() *fakeMariaDBReplica {
		return &fakeMariaDBReplica{ioRunning: "No", sqlRunning: "No", usingGTID: "Slave_Pos", received: 20, applied: 7, noBinlog: true}
	}
	for _, tt := range []struct {
		name     string
		replicas []*fakeMariaDBReplica
		chosen   int
	}{
		{"none can apply what it received", []*fakeMariaDBReplica{refused(), refused()}, -1},
		{"the only one cannot apply what it received", []*fakeMariaDBReplica{refused()}, -1},
		{
			"another one can",
			[]*fakeMariaDBReplica{refused(), {ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 0, appliedPerRead: 1, noBinlog: true}},
			1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			keys := []InstanceKey{}
			for _, replica := range tt.replicas {
				key := newFakeMariaDBReplica(t, replica).Key
				if _, err := ReadTopologyInstance(&key); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ForgetInstance(&key) })
				keys = append(keys, key)
			}
			candidate, _, _, _, _, err := GetCandidateReplica(&InstanceKey{Hostname: "127.0.0.2", Port: 3306}, true)
			if err == nil {
				t.Errorf("expected an error: the others cannot be moved")
			}
			if tt.chosen < 0 {
				if candidate != nil {
					t.Errorf("expected no candidate, got %+v", candidate.Key)
				}
			} else if candidate == nil || !candidate.Key.Equals(&keys[tt.chosen]) || !candidate.SQLThreadUpToDate() {
				t.Errorf("expected %+v to be chosen after it applied everything, got %+v", keys[tt.chosen], candidate)
			}
			for i, replica := range tt.replicas {
				if i == tt.chosen {
					replica.expect(t, "No", "No", 20, 0)
				} else {
					replica.expect(t, "No", "No", 7, 0)
				}
			}
		})
	}
}

// With only one replica, a recovery drains it without calling StopReplicas first.
func TestMariaDBOnlyReplicaIsDrained(t *testing.T) {
	setupRelayLogDrainTest(t)
	replica := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 18, appliedPerRead: 3, incomplete: true}
	instance := newFakeMariaDBReplica(t, replica)
	drained, err := ensureReplicaRelayDrained(instance, time.Second)
	if err != nil || !drained.SQLThreadUpToDate() {
		t.Errorf("expected the replica to be drained, got %v", err)
	}
	replica.expect(t, "No", "No", 20, 0)
}

// Without GTID, MariaDB keeps the relay log, so a replica is still stopped and started again.
func TestMariaDBReplicaWithoutGTIDIsStopped(t *testing.T) {
	setupRelayLogDrainTest(t)
	replica := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "No", received: 5000, applied: 0, appliedPerRead: 1}
	instance := newFakeMariaDBReplica(t, replica)
	StopReplicas([]*Instance{instance}, StopReplicationNice, time.Second)
	replica.expect(t, "No", "No", replica.applied, 0)
}

// A replica that was skipped must be reported, also when the others are moved in the background
func TestSkippedReplicaIsLost(t *testing.T) {
	setupRelayLogDrainTest(t)
	for _, postponed := range []bool{false, true} {
		t.Run(fmt.Sprintf("postponed=%t", postponed), func(t *testing.T) {
			// Both threads of the first one are stopped, so it cannot be drained. It executed more, so it is tried first.
			skipped := &fakeMariaDBReplica{ioRunning: "No", sqlRunning: "No", usingGTID: "Slave_Pos", received: 30, applied: 25}
			chosen := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 20}
			skippedKey, chosenKey := newFakeMariaDBReplica(t, skipped).Key, newFakeMariaDBReplica(t, chosen).Key
			for _, key := range []InstanceKey{skippedKey, chosenKey} {
				if _, err := ReadTopologyInstance(&key); err != nil {
					t.Fatal(err)
				}
			}
			defer func() {
				_ = ForgetInstance(&skippedKey)
				_ = ForgetInstance(&chosenKey)
			}()
			postponedFunctions := NewPostponedFunctionsContainer()
			lost, moved, cannotReplicate, candidate, err := RegroupReplicasGTIDWithValidation(&InstanceKey{Hostname: "127.0.0.2", Port: 3306}, true, false, nil,
				postponedFunctions, func(*Instance, bool) bool { return postponed }, false, nil)
			postponedFunctions.Wait()
			if err != nil || candidate == nil || !candidate.Key.Equals(&chosenKey) {
				t.Fatalf("expected %+v to be chosen, got %+v, %v", chosenKey, candidate, err)
			}
			if len(lost) != 1 || !lost[0].Key.Equals(&skippedKey) || len(moved)+len(cannotReplicate) != 0 {
				t.Errorf("expected only %+v to be lost, got lost: %+v, moved: %+v, cannot replicate: %+v", skippedKey, lost, moved, cannotReplicate)
			}
			skipped.expect(t, "No", "No", 25, 0)
		})
	}
}

// regroupFakes regroups replicas of a dead master. beforeRegroup runs when orchestrator already knows them.
func regroupFakes(t *testing.T, beforeRegroup func(), fakes ...*fakeMariaDBReplica) (keys []InstanceKey, lost []*Instance, candidate *Instance, err error) {
	t.Helper()
	for _, fake := range fakes {
		key := newFakeMariaDBReplica(t, fake).Key
		if _, err := ReadTopologyInstance(&key); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ForgetInstance(&key) })
		keys = append(keys, key)
	}
	beforeRegroup()
	lost, _, _, candidate, err = RegroupReplicasGTIDWithValidation(&InstanceKey{Hostname: "127.0.0.2", Port: 3306}, true, false, nil,
		NewPostponedFunctionsContainer(), nil, true, nil)
	return keys, lost, candidate, err
}

func expectLost(t *testing.T, lost []*Instance, expected ...InstanceKey) {
	t.Helper()
	found := NewInstanceKeyMap()
	found.AddInstances(lost)
	for _, key := range expected {
		if !found.HasKey(key) {
			t.Errorf("expected %+v to be lost, got %+v", key, found.ToCommaDelimitedList())
		}
	}
	if len(lost) != len(expected) {
		t.Errorf("expected %d lost replicas, got %+v", len(expected), found.ToCommaDelimitedList())
	}
}

// A replica without binary logs is promoted if there is no other, but the others cannot be moved below it. They stay below
// the dead master, so each of them must be reported.
func TestReplicasAreLostIfTheChosenOneCannotSupplyThem(t *testing.T) {
	setupRelayLogDrainTest(t)
	skipped := &fakeMariaDBReplica{ioRunning: "No", sqlRunning: "No", usingGTID: "Slave_Pos", received: 30, applied: 25}
	chosen := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 20, noBinlog: true}
	sibling := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 15, applied: 15, noBinlog: true}
	keys, lost, candidate, err := regroupFakes(t, func() {}, skipped, chosen, sibling)
	if err == nil || candidate == nil || !candidate.Key.Equals(&keys[1]) {
		t.Fatalf("expected %+v to be chosen, with an error, got %+v, %v", keys[1], candidate, err)
	}
	expectLost(t, lost, keys[0], keys[2])
	for _, replica := range lost {
		if replica.LeftBehind != replica.Key.Equals(&keys[0]) {
			t.Errorf("%+v: LeftBehind is %t", replica.Key, replica.LeftBehind)
		}
	}
	skipped.expect(t, "No", "No", 25, 0)
}

// It may have the only copy of a transaction, so an operator must know about it
func TestReplicaThatStopsAnsweringIsLost(t *testing.T) {
	setupRelayLogDrainTest(t)
	gone := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 30, applied: 25}
	chosen := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 20}
	keys, lost, candidate, err := regroupFakes(t, func() {
		gone.Lock()
		defer gone.Unlock()
		gone.unreachable = true
	}, gone, chosen)
	if err != nil || candidate == nil || !candidate.Key.Equals(&keys[1]) {
		t.Fatalf("expected %+v to be chosen, got %+v, %v", keys[1], candidate, err)
	}
	expectLost(t, lost, keys[0])
	if len(lost) == 1 && !lost[0].LeftBehind {
		t.Errorf("expected %+v to be marked as left behind", keys[0])
	}
}

// Moving a replica deletes its relay log. That is fine for what the new master has, but not for what only this replica received.
func TestReplicaIsNotMovedIfOnlyItReceivedATransaction(t *testing.T) {
	setupRelayLogDrainTest(t)
	for _, tt := range []struct {
		name     string
		received int
		lost     bool
	}{
		{"received more than the chosen one", 30, true},
		{"received the same as the chosen one", 20, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config.Config.InstanceBulkOperationsWaitTimeoutSeconds = 1
			chosen := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 20}
			slow := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: tt.received, applied: 10}
			keys, lost, candidate, err := regroupFakes(t, func() {}, chosen, slow)
			if err != nil || candidate == nil || !candidate.Key.Equals(&keys[0]) {
				t.Fatalf("expected %+v to be chosen, got %+v, %v", keys[0], candidate, err)
			}
			if tt.lost {
				expectLost(t, lost, keys[1])
				slow.expect(t, "Connecting", "Yes", 10, 0)
			} else {
				expectLost(t, lost)
				slow.expect(t, "Connecting", "Yes", 10, 10) // it fetches these again from the new master
			}
		})
	}
}

// The rest of an incomplete transaction never arrives, so there is nothing to wait for
func TestLostReplicaWithIncompleteTransactionIsDetached(t *testing.T) {
	setupRelayLogDrainTest(t)
	replica := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 20, incomplete: true}
	instance := newFakeMariaDBReplica(t, replica)
	if _, err := DetachLostReplicaMasterHost(&instance.Key); err != nil {
		t.Errorf("expected the replica to be detached, got %v", err)
	}
	if statements := strings.Join(replica.statements, "; "); !strings.Contains(statements, "change master to master_host='//127.0.0.2'") {
		t.Errorf("expected the replica to be detached, got: %s", statements)
	}
}

// Detaching a replica deletes its relay log
func TestLostReplicaIsDetachedOnlyIfItAppliedEverything(t *testing.T) {
	setupRelayLogDrainTest(t)
	behind := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 5}
	instance := newFakeMariaDBReplica(t, behind)
	if _, err := DetachLostReplicaMasterHost(&instance.Key); err == nil {
		t.Errorf("expected an error: the replica did not apply all it received")
	}
	behind.expect(t, "Connecting", "Yes", 5, 0)

	upToDate := &fakeMariaDBReplica{ioRunning: "Connecting", sqlRunning: "Yes", usingGTID: "Slave_Pos", received: 20, applied: 20}
	instance = newFakeMariaDBReplica(t, upToDate)
	if _, err := DetachLostReplicaMasterHost(&instance.Key); err != nil {
		t.Errorf("expected the replica to be detached, got %v", err)
	}
	if statements := strings.Join(upToDate.statements, "; "); !strings.Contains(statements, "change master to master_host='//127.0.0.2'") {
		t.Errorf("expected the replica to be detached, got: %s", statements)
	}
}

// If the old master is back, a transaction can arrive after the check that the replica applied everything
func TestLostReplicaKeepsATransactionThatArrivesDuringDetach(t *testing.T) {
	setupRelayLogDrainTest(t)
	for _, tt := range []struct {
		name, usingGTID, sqlRunning, ioAfter string
	}{
		{"MariaDB GTID", "Slave_Pos", "Yes", "Yes"},
		{"without GTID", "No", "Yes", "Yes"},
		// With both threads stopped, starting one of them would delete the relay log
		{"MariaDB GTID, SQL thread stopped", "Slave_Pos", "No", "No"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			replica := &fakeMariaDBReplica{ioRunning: "Yes", sqlRunning: tt.sqlRunning, usingGTID: tt.usingGTID, received: 20, applied: 20, arrivesAtStop: 1}
			instance := newFakeMariaDBReplica(t, replica)
			if _, err := DetachLostReplicaMasterHost(&instance.Key); err == nil {
				t.Errorf("expected an error: the replica did not apply the transaction that arrived last")
			}
			replica.expect(t, tt.ioAfter, tt.sqlRunning, 20, 0)
			if statements := strings.Join(replica.statements, "; "); strings.Contains(statements, "change master") {
				t.Errorf("expected the replica not to be detached, got: %s", statements)
			}
		})
	}
}
