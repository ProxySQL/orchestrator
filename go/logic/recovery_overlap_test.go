/*
   Copyright 2026 ProxySQL Authors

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

package logic

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"

	test "github.com/proxysql/golib/tests"
	"github.com/proxysql/orchestrator/go/config"
	"github.com/proxysql/orchestrator/go/db"
	"github.com/proxysql/orchestrator/go/inst"
	"github.com/proxysql/orchestrator/go/process"
	"github.com/proxysql/orchestrator/go/util"
)

// Nothing listens on this port, so a recovery that gets as far as connecting fails at once.
const noServerPort = 1

// setupRecoveryTest gives the test an empty SQLite backend, where this node is healthy.
func setupRecoveryTest(t *testing.T) {
	t.Helper()
	setupSQLiteBackend(t)
	_, err := process.RegisterNode(process.ThisNodeHealth)
	test.S(t).ExpectNil(err)
}

func recoveryTestAnalysis(analysis inst.AnalysisCode) inst.ReplicationAnalysis {
	entry := inst.ReplicationAnalysis{
		AnalyzedInstanceKey:       inst.InstanceKey{Hostname: "127.0.0.1", Port: noServerPort},
		AnalyzedInstanceMasterKey: inst.InstanceKey{Hostname: "127.0.0.2", Port: noServerPort},
		Analysis:                  analysis,
	}
	entry.ClusterDetails.ClusterName = "127.0.0.1:1"
	entry.ClusterDetails.HasAutomatedMasterRecovery = true
	entry.ClusterDetails.HasAutomatedIntermediateMasterRecovery = true
	return entry
}

func registerTestRecovery(t *testing.T) *TopologyRecovery {
	t.Helper()
	analysis := recoveryTestAnalysis(inst.DeadMaster)
	recovery, err := AttemptRecoveryRegistration(&analysis, true, true)
	test.S(t).ExpectNil(err)
	if recovery == nil {
		t.Fatal("expected the recovery to be registered")
	}
	return recovery
}

// passBlockPeriod makes all recoveries look older than RecoveryPeriodBlockSeconds.
func passBlockPeriod(t *testing.T) {
	t.Helper()
	_, err := db.ExecOrchestrator(`
		update topology_recovery
		set start_active_period = NOW() - interval ? second`,
		config.Config.RecoveryPeriodBlockSeconds+5,
	)
	test.S(t).ExpectNil(err)
}

func countRecoveries(t *testing.T, where string) int {
	t.Helper()
	recoveries, err := readRecoveries("where "+where, "", nil)
	test.S(t).ExpectNil(err)
	return len(recoveries)
}

func TestRunningRecoveryBlocksAnotherAfterTheBlockPeriod(t *testing.T) {
	setupRecoveryTest(t)
	registerTestRecovery(t)
	passBlockPeriod(t)

	test.S(t).ExpectNil(ClearActiveRecoveries())

	analysis := recoveryTestAnalysis(inst.DeadMaster)
	second, _ := AttemptRecoveryRegistration(&analysis, true, true)
	if second != nil {
		t.Fatal("a second recovery of the same cluster started while the first was still running")
	}
}

func TestManualRecoveryDoesNotStartDuringAnother(t *testing.T) {
	setupRecoveryTest(t)
	registerTestRecovery(t)
	analysis := recoveryTestAnalysis(inst.DeadMaster)
	second, err := AttemptRecoveryRegistration(&analysis, false, false)
	test.S(t).ExpectNil(err)
	if second != nil {
		t.Fatal("a manual recovery started while another one of the same instance was running")
	}
}

func TestFinishedRecoveryBlocksOnlyForTheBlockPeriod(t *testing.T) {
	setupRecoveryTest(t)
	recovery := registerTestRecovery(t)
	test.S(t).ExpectNil(resolveRecovery(recovery, nil))
	endRecovery(recovery)

	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 1)

	passBlockPeriod(t)
	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 0)
	registerTestRecovery(t)
}

// Each of these gives up early, in a different way. If a recovery has no end, it blocks
// its cluster until somebody acknowledges it.
func TestRecoveryThatGivesUpHasAnEnd(t *testing.T) {
	type recoverFunction func(inst.ReplicationAnalysis, *inst.InstanceKey, bool, bool) (bool, *TopologyRecovery, error)
	failingHook := func() { config.Config.PreFailoverProcesses = []string{"exit 1"} }
	noSetup := func() {}

	for _, tc := range []struct {
		name     string
		analysis inst.AnalysisCode
		recover  recoverFunction
		setup    func()
	}{
		{"locked semi-sync master, no action configured", inst.LockedSemiSyncMaster, checkAndRecoverLockedSemiSyncMaster, noSetup},
		{"locked semi-sync master, cannot be analyzed", inst.LockedSemiSyncMaster, checkAndRecoverLockedSemiSyncMaster,
			func() { config.Config.RecoverLockedSemiSyncMaster = true }},
		{"too many semi-sync replicas, cannot be analyzed", inst.MasterWithTooManySemiSyncReplicas, checkAndRecoverMasterWithTooManySemiSyncReplicas, noSetup},
		{"read-only master, hook fails", inst.NoWriteableMasterStructureWarning, checkAndRecoverNonWriteableMaster, failingHook},
		{"read-only master, cannot connect", inst.NoWriteableMasterStructureWarning, checkAndRecoverNonWriteableMaster, noSetup},
		{"dead master, hook fails", inst.DeadMaster, checkAndRecoverDeadMaster, failingHook},
		{"dead intermediate master, hook fails", inst.DeadIntermediateMaster, checkAndRecoverDeadIntermediateMaster, failingHook},
		{"dead co-master, hook fails", inst.DeadCoMaster, checkAndRecoverDeadCoMaster, failingHook},
		{"dead group member, hook fails", inst.DeadReplicationGroupMemberWithReplicas, checkAndRecoverDeadGroupMemberWithReplicas, failingHook},
		{"dead PostgreSQL primary, hook fails", inst.DeadPrimary, checkAndRecoverDeadPrimary, failingHook},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origConfig := *config.Config
			defer func() { *config.Config = origConfig }()
			setupRecoveryTest(t)
			config.Config.PreFailoverProcesses = nil
			config.Config.RecoverNonWriteableMaster = true
			tc.setup()

			_, _, _ = tc.recover(recoveryTestAnalysis(tc.analysis), nil, false, false)

			test.S(t).ExpectEquals(countRecoveries(t, "1 = 1"), 1)
			if countRecoveries(t, "end_recovery is null") != 0 {
				t.Fatal("the recovery returned without an end")
			}
			test.S(t).ExpectEquals(countRecoveries(t, "is_successful = 1"), 0)

			passBlockPeriod(t)
			test.S(t).ExpectNil(ClearActiveRecoveries())
			registerTestRecovery(t)
		})
	}
}

func TestEndRecoveryKeepsTheResult(t *testing.T) {
	setupRecoveryTest(t)
	recovery := registerTestRecovery(t)
	successor := &inst.Instance{Key: inst.InstanceKey{Hostname: "127.0.0.3", Port: 3306}}
	test.S(t).ExpectNil(resolveRecovery(recovery, successor))
	_, err := db.ExecOrchestrator(`update topology_recovery set end_recovery = '2027-01-01 00:00:00'`)
	test.S(t).ExpectNil(err)

	endRecovery(recovery)
	endRecovery(nil)

	test.S(t).ExpectEquals(countRecoveries(t, "is_successful = 1 and successor_hostname = '127.0.0.3' and end_recovery = '2027-01-01 00:00:00'"), 1)
}

func TestCrashedNodeReleasesItsRecovery(t *testing.T) {
	setupRecoveryTest(t)
	registerTestRecovery(t)

	count, err := AcknowledgeCrashedRecoveries()
	test.S(t).ExpectNil(err)
	test.S(t).ExpectEquals(count, int64(0))

	_, err = db.ExecOrchestrator(`delete from node_health`)
	test.S(t).ExpectNil(err)
	count, err = AcknowledgeCrashedRecoveries()
	test.S(t).ExpectNil(err)
	test.S(t).ExpectEquals(count, int64(1))
	registerTestRecovery(t)
}

// The backend may be away for a moment, or the node may have lost the raft leadership, so that it
// can't publish the end. The recovery isn't running anymore, and can't block for ever.
func TestRecoveryWhoseEndCannotBeWrittenIsReleased(t *testing.T) {
	setupRecoveryTest(t)
	recovery := registerTestRecovery(t)
	_, err := db.ExecOrchestrator(`alter table topology_recovery rename to topology_recovery_away`)
	test.S(t).ExpectNil(err)
	endRecovery(recovery)
	_, err = db.ExecOrchestrator(`alter table topology_recovery_away rename to topology_recovery`)
	test.S(t).ExpectNil(err)
	test.S(t).ExpectEquals(countRecoveries(t, "end_recovery is null"), 1)

	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 1)
	passBlockPeriod(t)
	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 0)
}

// A node that loses the raft leadership right now has stored the recovery, but can't publish it.
func TestRecoveryThatCannotBePublishedIsReleased(t *testing.T) {
	setupRecoveryTest(t)
	recovery := NewTopologyRecovery(recoveryTestAnalysis(inst.DeadMaster))
	recovery.ProcessingNodeHostname = process.ThisHostname
	recovery.ProcessingNodeToken = util.ProcessToken.Hash
	_, err := writeTopologyRecovery(recovery)
	test.S(t).ExpectNil(err)

	passBlockPeriod(t)
	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 0)
}

// Without raft, nodes can share a backend. Only the node that runs a recovery knows when it is done:
// the end is recorded before the promoted server is writable. Another one has to leave it alone.
func TestSharedBackendRecoveryOfAnotherNode(t *testing.T) {
	for _, hasEnd := range []bool{false, true} {
		setupRecoveryTest(t)
		_, err := db.ExecOrchestrator(`
			insert into node_health (hostname, token, app_version, first_seen_active, extra_info, command, db_backend)
			values ('other-node', 'other-token', '', NOW(), '', '', '')`)
		test.S(t).ExpectNil(err)
		applyRecoveryOfNode(t, "other-node", "other-token")
		if hasEnd {
			_, err = db.ExecOrchestrator(`update topology_recovery set end_recovery = NOW()`)
			test.S(t).ExpectNil(err)
		}
		passBlockPeriod(t)
		test.S(t).ExpectNil(ClearActiveRecoveries())
		test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 1)

		// That node is gone, or was restarted
		_, err = db.ExecOrchestrator(`delete from node_health where token = 'other-token'`)
		test.S(t).ExpectNil(err)
		test.S(t).ExpectNil(ClearActiveRecoveries())
		test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 0)
	}
}

// The end is recorded before the promoted server is made writable. Until that is done, another
// recovery could still promote a different one.
func TestRecoveryBlocksUntilItsWorkIsDone(t *testing.T) {
	setupRecoveryTest(t)
	recovery := registerTestRecovery(t)
	successor := &inst.Instance{Key: inst.InstanceKey{Hostname: "127.0.0.3", Port: 3306}}
	test.S(t).ExpectNil(resolveRecovery(recovery, successor))
	passBlockPeriod(t)
	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 1)

	endRecovery(recovery)
	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 0)
}

// All servers are changed by then. A hook that hangs must not block the cluster for ever.
func TestRecoveryDoesNotBlockDuringPostFailoverHooks(t *testing.T) {
	setupRecoveryTest(t)
	recovery := registerTestRecovery(t)
	test.S(t).ExpectNil(resolveRecovery(recovery, nil))
	passBlockPeriod(t)

	test.S(t).ExpectNil(runPostSuccessFailoverProcesses(nil, "PostMasterFailoverProcesses", recovery))

	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 0)
}

// Postponed functions move the other replicas below the promoted server. Until that is done, another
// recovery could still find replicas of the dead master, and promote one of them.
func TestRecoveryBlocksUntilPostponedFunctionsAreDone(t *testing.T) {
	for _, startHooks := range []bool{false, true} {
		setupRecoveryTest(t)
		recovery := registerTestRecovery(t)
		finish := make(chan bool)
		recovery.AddPostponedFunction(func() error {
			<-finish
			return nil
		}, "move replicas")
		if startHooks {
			test.S(t).ExpectNil(resolveRecovery(recovery, nil))
			test.S(t).ExpectNil(runPostSuccessFailoverProcesses(nil, "PostMasterFailoverProcesses", recovery))
		} else {
			endRecovery(recovery)
		}
		passBlockPeriod(t)
		time.Sleep(50 * time.Millisecond)
		test.S(t).ExpectNil(ClearActiveRecoveries())
		test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 1)

		close(finish)
		for i := 0; i < 100 && countRecoveries(t, "in_active_period = 1") > 0; i++ {
			time.Sleep(10 * time.Millisecond)
			test.S(t).ExpectNil(ClearActiveRecoveries())
		}
		test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 0)
	}
}

// applyRecoveryOfNode stores a recovery the way a raft node does when the leader publishes it.
func applyRecoveryOfNode(t *testing.T, hostname string, token string) {
	t.Helper()
	recovery := NewTopologyRecovery(recoveryTestAnalysis(inst.DeadMaster))
	recovery.ProcessingNodeHostname = hostname
	recovery.ProcessingNodeToken = token
	value, err := json.Marshal(recovery)
	test.S(t).ExpectNil(err)
	if result := NewCommandApplier().ApplyCommand("write-recovery", value); result != nil {
		t.Fatalf("cannot apply write-recovery: %+v", result)
	}
}

func TestRaftNodeStoresWhoRunsTheRecovery(t *testing.T) {
	setupRecoveryTest(t)
	applyRecoveryOfNode(t, "other-node", "other-token")
	test.S(t).ExpectEquals(countRecoveries(t, "processing_node_hostname = 'other-node' and processcing_node_token = 'other-token'"), 1)
}

// During an upgrade, the leader may have an older version that does not say who it is. If this
// node took the recovery for its own, it would wait for ever when that leader dies.
func TestRaftRecoveryOfOlderVersionIsReleased(t *testing.T) {
	setupRecoveryTest(t)
	applyRecoveryOfNode(t, "", "")
	passBlockPeriod(t)
	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 0)
}

// The leader may have died, so its recovery can't block for ever. It may also be alive and
// still be busy, so its recovery can't be released early.
func TestRaftRecoveryOfAnotherNodeBlocksForTheBlockPeriod(t *testing.T) {
	setupRecoveryTest(t)
	applyRecoveryOfNode(t, "other-node", "other-token")

	count, err := acknowledgeCrashedRecoveries(true)
	test.S(t).ExpectNil(err)
	test.S(t).ExpectEquals(count, int64(0))
	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 1)

	passBlockPeriod(t)
	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 0)
}

func TestRaftRecoveryOfThisNodeBlocksWhileItRuns(t *testing.T) {
	setupRecoveryTest(t)
	registerTestRecovery(t)
	passBlockPeriod(t)
	test.S(t).ExpectNil(ClearActiveRecoveries())
	test.S(t).ExpectEquals(countRecoveries(t, "in_active_period = 1"), 1)
}

func TestRaftNodeReleasesItsRecoveryAfterARestart(t *testing.T) {
	setupRecoveryTest(t)
	applyRecoveryOfNode(t, process.ThisHostname, "token-before-the-restart")
	count, err := acknowledgeCrashedRecoveries(true)
	test.S(t).ExpectNil(err)
	test.S(t).ExpectEquals(count, int64(1))
}

// A function that registers a recovery has to end it on every way out. The tests above
// can't know about a function that is added later.
func TestEveryRegisteredRecoveryIsEnded(t *testing.T) {
	files, err := filepath.Glob("*.go")
	test.S(t).ExpectNil(err)
	checked := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		test.S(t).ExpectNil(err)
		for _, decl := range parsed.Decls {
			function, ok := decl.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			registers, defers := false, false
			ast.Inspect(function.Body, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.CallExpr:
					if name, ok := n.Fun.(*ast.Ident); ok && name.Name == "AttemptRecoveryRegistration" {
						registers = true
					}
				case *ast.DeferStmt:
					if name, ok := n.Call.Fun.(*ast.Ident); ok && name.Name == "endRecovery" {
						defers = true
					}
				}
				return true
			})
			if registers {
				checked++
				if !defers {
					t.Errorf("%s registers a recovery, but has no `defer endRecovery(...)`", function.Name.Name)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("found no function that registers a recovery")
	}
}
