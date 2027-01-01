# Configuration: recovery

`orchestrator` will recover failures to your topologies. You will instruct `orchestrator` which clusters to auto-recover and which to expect a human to recover. You will configure hooks for `orchestrator` to move VIPs, update service discovery etc.

Recovery depends on detection, discussed in [configuration: failure detection](configuration-failure-detection.md)

See [Topology recovery](topology-recovery.md) for all things recoveries.

Also consider that your MySQL topologies themselves need to follow some rules, see [MySQL Configuration](#mysql-configuration)

```json
{
  "RecoveryPeriodBlockSeconds": 3600,
  "RecoveryIgnoreHostnameFilters": [],
  "RecoverMasterClusterFilters": [
    "thiscluster",
    "thatcluster"
  ],
  "RecoverIntermediateMasterClusterFilters": [
    "*"
  ],
}
```

In the above:

- `orchestrator` will auto-recover intermediate master failures for all clusters
- `orchestrator` will auto-recover master failures for two specified clusters; masters of other clusters will not auto recover. A human will be able to initiate recoveries.
- Once a cluster experienced a recovery, `orchestrator` will block auto-recoveries for `3600` seconds (`1` hour) following. This is an anti-flapping mechanism.

Note, again, that automated recovery is _opt in_.

### Promotion actions

Different environments require different actions taken on recovery/promotion

```json
{
  "ApplyMySQLPromotionAfterMasterFailover": true,
  "PreventCrossDataCenterMasterFailover": false,
  "PreventCrossRegionMasterFailover": false,
  "FailMasterPromotionOnLagMinutes": 0,
  "FailMasterPromotionIfSQLThreadNotUpToDate": true,
  "DelayMasterPromotionIfSQLThreadNotUpToDate": false,
  "FailMasterPromotionIfTransactionsMissing": true,
  "MasterFailoverLostInstancesDowntimeMinutes": 10,
  "DetachLostReplicasAfterMasterFailover": true,
  "MasterFailoverDetachReplicaMasterHost": false,
  "MasterFailoverLostInstancesDowntimeMinutes": 0,
  "PostponeReplicaRecoveryOnLagMinutes": 0,
}
```

- `ApplyMySQLPromotionAfterMasterFailover`: when `true`, `orchestrator` will `reset slave all` and `set read_only=0` on promoted master. Default: `true`. When `true`, overrides `MasterFailoverDetachSlaveMasterHost`.
- `PreventCrossDataCenterMasterFailover`: defaults `false`. When `true`, `orchestrator` will only replace a failed master with a server from the same DC. It will do its best to find a replacement from same DC, and will abort (fail) the failover if it cannot find one. See also `DetectDataCenterQuery` and `DataCenterPattern` configuration variables.
- `PreventCrossRegionMasterFailover`: defaults `false`. When `true`, `orchestrator` will only replace a failed master with a server from the same region. It will do its best to find a replacement from same region, and will abort (fail) the failover if it cannot find one. See also `DetectRegionQuery` and `RegionPattern` configuration variables.
- `FailMasterPromotionOnLagMinutes`: defaults `0` (not failing promotion). Can be used to fail a promotion if the candidate replica is too far behind. Example: replicas were broken for 5 hours, and then master failed. One might want to prevent the failover in order to recover the binary logs / relay logs for those lost 5 hours.
  To use this flag, you must set `ReplicationLagQuery` and use a heartbeat mechanism such as `pt-heartbeat`. The MySQL built-in `Seconds_behind_master` output of `SHOW SLAVE STATUS` (pre 8.0) does not report replication lag when replication is broken.
- `FailMasterPromotionIfSQLThreadNotUpToDate`: if all replicas were lagging at time of failure, even the most up-to-date, promoted replica may yet have unapplied relay logs. Issuing `reset slave all` on such a server will lose the relay log data. Your choice.
- `DelayMasterPromotionIfSQLThreadNotUpToDate`: if all replicas were lagging at time of failure, even the most up-to-date, promoted replica may yet have unapplied relay logs. When `true`, 'orchestrator' will wait for the SQL thread to catch up before promoting a new master.
  `FailMasterPromotionIfSQLThreadNotUpToDate` and `DelayMasterPromotionIfSQLThreadNotUpToDate` are mutually exclusive.
- `FailMasterPromotionIfTransactionsMissing`: defaults `true`. With Oracle GTID, `orchestrator` does not replace a dead master with a replica that lacks a transaction which another reachable replica received. It tries the next replica. If none has everything in time, it promotes nobody, moves no replica, and the recovery's errors say what is missing where. That includes the case where only a `must_not` replica has everything. An operator then has to decide. Set to `false` if you prefer availability: `orchestrator` then promotes the best replica that applied its own relay log, and such a transaction may be lost. Applying what a replica received can take 30 seconds or more per replica. Keep `RecoveryPeriodBlockSeconds` well above that: it counts from the start of a recovery, and when it has passed, another recovery of the same master can start while the first is still running.
- `DetachLostReplicasAfterMasterFailover`: some replicas may get lost during recovery. When `true`, `orchestrator` will forcibly break their replication via `detach-replica` command to make sure no one assumes they're at all functional. A lost replica that did not apply all of its relay log yet is not detached, because detaching deletes the relay log. That includes a replica which `orchestrator` did not promote because it could not apply its relay log in time. It stays below the dead master and keeps its relay log. The recovery lists it as lost, and its log says which replicas were not detached. Check both replication threads of such a replica. On MySQL, both can be stopped, and then it does not catch up by itself: run `START REPLICA SQL_THREAD` (`START SLAVE SQL_THREAD` before 8.0.22). On MariaDB with GTID, do that only if the IO thread is still running, because starting a replica that has both threads stopped deletes its relay log. A running IO thread also means that the replica follows the old master again if that comes back, and `orchestrator` can then end the replica's downtime after a minute. When it has caught up, move it below the new master, for example with `orchestrator-client -c relocate -i the.replica:3306 -d the.new.master:3306`.
- `MasterFailoverDetachReplicaMasterHost` : when `true`, `orchestrator` will issue a `detach-replica-master-host` on promoted master (this makes sure the new master will not attempt to replicate old master if that comes back to life). Default: `false`. Meaningless if `ApplyMySQLPromotionAfterMasterFailover` is `true`. `MasterFailoverDetachSlaveMasterHost` is an alias to this.
- `MasterFailoverLostInstancesDowntimeMinutes`: number of minutes to downtime any server that was lost after a master failover (including failed master & lost replicas). Set to 0 to disable. Default: 0.
- `PostponeReplicaRecoveryOnLagMinutes`: on crash recovery, replicas that are lagging more than given minutes are only resurrected late in the recovery process, after master/IM has been elected and processes executed. Value of 0 disables this feature. Default: 0. `PostponeSlaveRecoveryOnLagMinutes` is an alias to this.

### Hooks

These hooks are available for recoveries:

- `PreGracefulTakeoverProcesses`: executed on planned, graceful master takeover, immediately before the master goes `read-only`.
- `PreFailoverProcesses`: executed immediately before `orchestrator` takes recovery action. Failure (nonzero exit code) of any of these processes aborts the recovery.
  Hint: this gives you the opportunity to abort recovery based on some internal state of your system.
- `PostMasterFailoverProcesses`: executed at the end of a successful master recovery.
- `PostIntermediateMasterFailoverProcesses`: executed at the end of a successful intermediate master or replication 
  group member with replicas recovery.
- `PostFailoverProcesses`: executed at the end of any successful recovery (including and adding to the above two).
- `PostUnsuccessfulFailoverProcesses`: executed at the end of any unsuccessful recovery.
- `PostGracefulTakeoverProcesses`: executed on planned, graceful master takeover, after the old master is positioned under the newly promoted master.
- `FailRecoveryOnFailedPostFailoverProcesses`: when `true` (default `false`), a non-zero exit from the successful-path
  post hooks above (`PostFailoverProcesses`, `PostMasterFailoverProcesses`, `PostIntermediateMasterFailoverProcesses`,
  `PostGracefulTakeoverProcesses`) marks the recovery as **unsuccessful** in orchestrator's recovery history, returns
  an error to the caller, and counts the recovery as failed in metrics. Topology changes already performed are **not**
  rolled back. Use this when external hooks (for example service discovery updates) are part of your recovery SLO.
  When `false`, hook failures are audited/logged but the recovery remains successful (legacy behavior).

Any process command that ends with `"&"` will be executed asynchronously, and a failure for such process is ignored
(including when `FailRecoveryOnFailedPostFailoverProcesses` is `true`).

All of the above are lists of commands which `orchestrator` executes sequentially, in order of definition.

A naive implementation might look like:

```json
{
  "PreGracefulTakeoverProcesses": [
    "echo 'Planned takeover about to take place on {failureCluster}. Master will switch to read_only' >> /tmp/recovery.log"
  ],
  "PreFailoverProcesses": [
    "echo 'Will recover from {failureType} on {failureCluster}' >> /tmp/recovery.log"
  ],
  "PostFailoverProcesses": [
    "echo '(for all types) Recovered from {failureType} on {failureCluster}. Failed: {failedHost}:{failedPort}; Successor: {successorHost}:{successorPort}' >> /tmp/recovery.log"
  ],
  "PostUnsuccessfulFailoverProcesses": [],
  "PostMasterFailoverProcesses": [
    "echo 'Recovered from {failureType} on {failureCluster}. Failed: {failedHost}:     {failedPort}; Promoted: {successorHost}:{successorPort}' >> /tmp/recovery.log"
  ],
  "PostIntermediateMasterFailoverProcesses": [],
  "PostGracefulTakeoverProcesses": [
    "echo 'Planned takeover complete' >> /tmp/recovery.log"
  ],
}
```

#### Hooks arguments and environment

`orchestrator` provides all hooks with failure/recovery related information, such as the identity of the failed instance, identity of promoted instance, affected replicas, type of failure, name of cluster, etc.

This information is passed independently in two ways, and you may choose to use one or both:

1. Environment variables: `orchestrator` will set the following, which can be retrieved by your hooks:

- `ORC_FAILURE_TYPE`
- `ORC_INSTANCE_TYPE` ("master", "co-master", "intermediate-master")
- `ORC_IS_MASTER` (true/false)
- `ORC_IS_CO_MASTER` (true/false)
- `ORC_FAILURE_DESCRIPTION`
- `ORC_FAILED_HOST`
- `ORC_FAILED_PORT`
- `ORC_FAILURE_CLUSTER`
- `ORC_FAILURE_CLUSTER_ALIAS`
- `ORC_FAILURE_CLUSTER_DOMAIN`
- `ORC_COUNT_REPLICAS`
- `ORC_IS_DOWNTIMED`
- `ORC_AUTO_MASTER_RECOVERY`
- `ORC_AUTO_INTERMEDIATE_MASTER_RECOVERY`
- `ORC_ORCHESTRATOR_HOST`
- `ORC_IS_SUCCESSFUL`
- `ORC_LOST_REPLICAS`
- `ORC_REPLICA_HOSTS`
- `ORC_COMMAND` (`"force-master-failover"`, `"force-master-takeover"`, `"graceful-master-takeover"` if applicable)

And, in the event a recovery was successful:

- `ORC_SUCCESSOR_HOST`
- `ORC_SUCCESSOR_PORT`
- `ORC_SUCCESSOR_BINLOG_COORDINATES`
- `ORC_SUCCESSOR_ALIAS`

2. Command line text replacement. `orchestrator` replaces the following magic tokens in your `*Proccesses` commands:

- `{failureType}`
- `{instanceType}` ("master", "co-master", "intermediate-master")
- `{isMaster}` (true/false)
- `{isCoMaster}` (true/false)
- `{failureDescription}`
- `{failedHost}`
- `{failedPort}`
- `{failureCluster}`
- `{failureClusterAlias}`
- `{failureClusterDomain}`
- `{countReplicas}` (replaces `{countSlaves}`)
- `{isDowntimed}`
- `{autoMasterRecovery}`
- `{autoIntermediateMasterRecovery}`
- `{orchestratorHost}`
- `{lostReplicas}` (replaces `{lostSlaves}`)
- `{countLostReplicas}`
- `{replicaHosts}` (replaces `{slaveHosts}`)
- `{isSuccessful}`
- `{command}` (`"force-master-failover"`, `"force-master-takeover"`, `"graceful-master-takeover"` if applicable)

And, in the event a recovery was successful:

- `{successorHost}`
- `{successorPort}`
- `{successorBinlogCoordinates}`
- `{successorAlias}`

After a dead intermediate master, the successor depends on where its replicas went. If they were moved below a sibling of the dead intermediate master, it is that sibling. Otherwise it is the replica that took over the others, also if one of those could not apply its relay log in time, or stopped answering. If no replica took over, and they were moved below the master above, it is that master. `{lostReplicas}` is empty for this type of recovery: see the recovery's log for the replicas that were left behind.

### MySQL Configuration

Your MySQL topologies must fulfill some requirements in order to support failovers. Those requirements largely depends on the types of topologies/configuration you use.

- Oracle/Percona with GTID: promotable servers must have `log_bin` and `log_slave_updates` enabled. Replicas must be using `AUTO_POSITION=1` (via `CHANGE MASTER TO MASTER_AUTO_POSITION=1`).
- MariaDB GTID: promotable servers must have `log_bin` and `log_slave_updates` enabled.
  When both replication threads of such a replica are stopped, the next `START SLAVE` deletes its relay log, and with it any transaction that it received but did not apply. With the master dead, that can be the last copy. So `orchestrator` waits for a replica to apply all it received: up to `InstanceBulkOperationsWaitTimeoutSeconds`, then at least 30 seconds more for each replica it tries to promote. While it looks for a replica to promote, it does not stop both threads of one that is still behind, and does not start one that is behind and has both threads stopped. If no replica catches up, it promotes none. After a restart without replication (`skip-slave-start`), a MariaDB replica cannot tell what it received, so one that still has something in its relay log is refused as well. A replica whose SQL thread is running keeps applying. Once a replica caught up, a new recovery can promote it, but it does not start by itself: first acknowledge the failed recovery (`ack-cluster-recoveries`), and end the downtime that it put the master in (`end-downtime`). Keep `RecoveryPeriodBlockSeconds` well above the total wait, or a second recovery starts during the first.
  For a dead intermediate master, this only applies while `orchestrator` regroups two or more replicas under one of them. If none of them catches up in time, it moves them all below the master above, and that one is the successor that hooks get. It does not wait when it moves replicas below the master above, or below a sibling of the dead intermediate master, which it tries first if there is one in the same data center. Such a move deletes the relay log of a replica that is behind. The replica then fetches what it had not applied from its new master, which must still have those binary logs.
  If a recovery failed for this reason, do not run `STOP SLAVE` and then `START SLAVE` on a replica: that deletes the relay log. If only the SQL thread is stopped, fix its error and run `START SLAVE SQL_THREAD`. If both threads are stopped, back up the relay log files first.
  `orchestrator` does not compare what MariaDB replicas received before it promotes one. Another replica can have received a transaction that the promoted one lacks, and still have to apply it. Moving that replica below the new master would delete its relay log, and with it the last copy. So `orchestrator` does not move it, and lists it as lost. It keeps applying if its SQL thread is running. It then has transactions that the new master lacks: recover those by hand before you move it. A replica that is behind, but received nothing that the new master lacks, is moved. It fetches the rest from the new master.
- [Pseudo GTID](#pseudo-gtid): promotable servers must have `log_bin` and `log_slave_updates` enabled. If using `5.7/8.0` parallel replication, set `slave_preserve_commit_order=1`.
- BinlogServers: promotable servers must have `log_bin` enabled.


Also consider improving failure detection via [MySQL Configuration](configuration-failure-detection.md#mysql-configuration)
