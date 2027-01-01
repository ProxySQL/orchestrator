#!/bin/bash
# Issue #106: MariaDB / SQL-stopped relay drain and false DeadMaster avoidance.
# Works on MariaDB and MySQL topologies (SQL_THREAD stop + unapplied relay + failover).
# Issue #145: a replica must not be promoted without a transaction that another replica received (MySQL only).
# A replica that a failover leaves behind must be reported, and keep its relay log.
set -uo pipefail
cd "$(dirname "$0")/../.."
source tests/functional/lib.sh

# Prefer MYSQL_IMAGE (set by CI) so we select the MariaDB compose overlay before
# probing VERSION(); a plain compose exec can fail and mis-detect as MySQL.
COMPOSE="docker compose -f tests/functional/docker-compose.yml"
if echo "${MYSQL_IMAGE:-}" | grep -qi mariadb; then
    COMPOSE="docker compose -f tests/functional/docker-compose.yml -f tests/functional/docker-compose.mariadb.yml"
fi
export COMPOSE
# Clear cached version probes so they use the correct COMPOSE.
MYSQL_MAJOR_VERSION=""
MYSQL_FULL_VERSION_CACHE=""
IS_MARIADB=false # Remembered, because later on mysql1 may be stopped and cannot tell
if mysql_is_mariadb 2>/dev/null; then
    IS_MARIADB=true
    COMPOSE="docker compose -f tests/functional/docker-compose.yml -f tests/functional/docker-compose.mariadb.yml"
    export COMPOSE
fi

echo "=== MARIADB / RELAY DRAIN FAILOVER TESTS (issue #106) ==="
echo "Version: $(mysql_full_version 2>/dev/null || echo unknown)"
echo "COMPOSE: $COMPOSE"

wait_for_orchestrator || { echo "FATAL: Orchestrator not reachable"; exit 1; }

STOP_SQL_THREAD=$(mysql_stop_sql_thread_sql)
START_SQL_THREAD=$(mysql_start_sql_thread_sql)
START_REPLICA=$(mysql_start_replica_sql)
STOP_REPLICA=$(mysql_stop_replica_sql)
RESET_REPLICA=$(mysql_reset_replica_all_sql)
CHANGE_TO_MYSQL1=$(mysql_change_source_sql mysql1 3306 repl repl_pass)
echo "Using SQL dialect: stop_sql='$STOP_SQL_THREAD' start_replica='$START_REPLICA'"

# Replica thread + position snapshot. Prints: IO|SQL|READ|EXEC
# MySQL 8+/9: prefer performance_schema (SHOW REPLICA STATUS can be empty/odd
# after channel churn on 9.5/9.6). MariaDB/5.7: SHOW SLAVE STATUS.
replica_status_fields() {
    local container="$1"
    local io sql readpos execpos blob

    if mysql_is_mariadb || mysql_is_57; then
        blob=$($COMPOSE exec -T "$container" mysql -uroot -ptestpass --vertical -e "SHOW SLAVE STATUS" 2>/dev/null || true)
        io=$(echo "$blob" | awk -F': *' '/Slave_IO_Running:/{print $2; exit}' | tr -d '[:space:]')
        sql=$(echo "$blob" | awk -F': *' '/Slave_SQL_Running:/{print $2; exit}' | tr -d '[:space:]')
        readpos=$(echo "$blob" | awk -F': *' '/Read_Master_Log_Pos:/{print $2; exit}' | tr -d '[:space:]')
        execpos=$(echo "$blob" | awk -F': *' '/Exec_Master_Log_Pos:/{print $2; exit}' | tr -d '[:space:]')
        # Normalize Yes/No
        echo "${io}|${sql}|${readpos}|${execpos}"
        return
    fi

    # MySQL 8+/9 via performance_schema (ON/OFF -> Yes/No)
    io=$($COMPOSE exec -T "$container" mysql -uroot -ptestpass -Nse \
        "SELECT SERVICE_STATE FROM performance_schema.replication_connection_status WHERE CHANNEL_NAME='' LIMIT 1" \
        2>/dev/null | tr -d '[:space:]')
    sql=$($COMPOSE exec -T "$container" mysql -uroot -ptestpass -Nse \
        "SELECT SERVICE_STATE FROM performance_schema.replication_applier_status WHERE CHANNEL_NAME='' LIMIT 1" \
        2>/dev/null | tr -d '[:space:]')
    # Fallback: any channel
    if [ -z "$io" ]; then
        io=$($COMPOSE exec -T "$container" mysql -uroot -ptestpass -Nse \
            "SELECT SERVICE_STATE FROM performance_schema.replication_connection_status LIMIT 1" \
            2>/dev/null | tr -d '[:space:]')
    fi
    if [ -z "$sql" ]; then
        sql=$($COMPOSE exec -T "$container" mysql -uroot -ptestpass -Nse \
            "SELECT SERVICE_STATE FROM performance_schema.replication_applier_status LIMIT 1" \
            2>/dev/null | tr -d '[:space:]')
    fi
    case "$io" in ON) io=Yes ;; OFF) io=No ;; esac
    case "$sql" in ON) sql=Yes ;; OFF) sql=No ;; esac

    # Positions from SHOW REPLICA STATUS (table form) — columns vary; use vertical.
    blob=$($COMPOSE exec -T "$container" mysql -uroot -ptestpass --vertical -e "SHOW REPLICA STATUS" 2>/dev/null || true)
    readpos=$(echo "$blob" | awk -F': *' '/Read_Source_Log_Pos:/{print $2; exit}' | tr -d '[:space:]')
    execpos=$(echo "$blob" | awk -F': *' '/Exec_Source_Log_Pos:/{print $2; exit}' | tr -d '[:space:]')
    if [ -z "$readpos" ]; then
        readpos=$(echo "$blob" | awk -F': *' '/Read_Master_Log_Pos:/{print $2; exit}' | tr -d '[:space:]')
    fi
    if [ -z "$execpos" ]; then
        execpos=$(echo "$blob" | awk -F': *' '/Exec_Master_Log_Pos:/{print $2; exit}' | tr -d '[:space:]')
    fi
    # If SHOW is empty but threads are ON, synthesize distinct positions so the
    # drain pre-check can still proceed when SQL is stopped (exec freezes).
    if [ -z "$readpos" ] && [ "$io" = "Yes" ]; then
        readpos=$($COMPOSE exec -T "$container" mysql -uroot -ptestpass -Nse \
            "SELECT COUNT_TRANSACTIONS_REMOTE_IN_APPLIER_QUEUE FROM performance_schema.replication_connection_status WHERE CHANNEL_NAME='' LIMIT 1" \
            2>/dev/null | tr -d '[:space:]')
        execpos=0
        # Better: use applier status lag
        readpos=${readpos:-1}
        if [ "$sql" = "No" ]; then
            execpos=0
        else
            execpos=$readpos
        fi
    fi
    echo "${io}|${sql}|${readpos}|${execpos}"
}

replica_threads_ok() {
    local r="$1"
    local fields io sql
    fields=$(replica_status_fields "$r")
    io=$(echo "$fields" | cut -d'|' -f1)
    sql=$(echo "$fields" | cut -d'|' -f2)
    [ "$io" = "Yes" ] && [ "$sql" = "Yes" ]
}

# Soft-start SQL/IO if already pointed at mysql1.
nudge_replica_threads() {
    local r="$1"
    $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "$START_SQL_THREAD" 2>/dev/null || true
    $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "$START_REPLICA" 2>/dev/null || true
}

# Full reconfigure: point r at mysql1 with GTID auto-position / MariaDB slave_pos.
repoint_replica_to_mysql1() {
    local r="$1"
    local out
    # Clear read-only so reconfiguration is allowed after a prior promotion.
    $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "SET GLOBAL super_read_only=0; SET GLOBAL read_only=0;" 2>/dev/null || true
    $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "STOP REPLICA;" 2>/dev/null || true
    $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "STOP SLAVE;" 2>/dev/null || true
    # RESET drops errant/local GTID history from prior failover tests.
    # MariaDB errno 1950: out-of-order GTID when gtid_slave_pos / strict mode conflict.
    $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "$RESET_REPLICA" 2>/dev/null || true
    if mysql_is_mariadb; then
        $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "SET GLOBAL gtid_slave_pos=''; SET GLOBAL gtid_strict_mode=OFF;" 2>/dev/null || true
    fi
    out=$($COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "
        $CHANGE_TO_MYSQL1
        SET GLOBAL read_only=1;
        $START_REPLICA
    " 2>&1) || echo "$r: CHANGE/START failed: $out"
    nudge_replica_threads "$r"
}

# Ensure mysql1 is master and mysql2/mysql3 are healthy direct replicas.
# Required after earlier failover suites that promote mysql2 and stop mysql1.
ensure_flat_topology() {
    echo "Ensuring flat topology (mysql1 master, mysql2/mysql3 replicas)..."
    $COMPOSE start mysql1 mysql2 mysql3 >/dev/null 2>&1 || true
    sleep 2

    for HOST in mysql1 mysql2 mysql3; do
        for i in $(seq 1 30); do
            if $COMPOSE exec -T "$HOST" mysqladmin -uroot -ptestpass ping --silent 2>/dev/null; then
                break
            fi
            sleep 1
        done
    done

    $COMPOSE exec -T mysql1 mysql -uroot -ptestpass -e "
        SET GLOBAL read_only=0;
        SET GLOBAL super_read_only=0;
    " 2>/dev/null || true

    # Fast path: already healthy — common on MariaDB job (only smoke ran before us).
    if replica_threads_ok mysql2 && replica_threads_ok mysql3; then
        RO1=$($COMPOSE exec -T mysql1 mysql -uroot -ptestpass -Nse "SELECT @@read_only" 2>/dev/null | tr -d '[:space:]')
        if [ "$RO1" = "0" ]; then
            pass "Flat topology already healthy"
            return 0
        fi
    fi

    echo "Rebuilding replication via setup-replication.sh (handles MySQL 9 / MariaDB dialects)..."
    # Prefer the shared setup path — it is what CI uses after containers start and
    # is known to work on MySQL 9.x. Individual CHANGE statements often leave
    # SHOW REPLICA STATUS empty after RESET on 9.5/9.6 if any clause fails.
    if ! COMPOSE="$COMPOSE" bash tests/functional/setup-replication.sh; then
        echo "setup-replication.sh failed; falling back to per-replica repoint"
        for r in mysql2 mysql3; do
            repoint_replica_to_mysql1 "$r"
        done
    fi

    # ProxySQL writer back to mysql1 (best-effort)
    docker compose -f tests/functional/docker-compose.yml exec -T proxysql \
        mysql -h127.0.0.1 -P6032 -uradmin -pradmin -e \
        "DELETE FROM mysql_servers WHERE hostgroup_id IN (10,20); INSERT INTO mysql_servers (hostgroup_id,hostname,port) VALUES (10,'mysql1',3306),(20,'mysql2',3306),(20,'mysql3',3306); LOAD MYSQL SERVERS TO RUNTIME; SAVE MYSQL SERVERS TO DISK;" \
        2>/dev/null || true

    sleep 2
    curl -s --max-time 10 "$ORC_URL/api/discover/mysql1/3306" >/dev/null 2>&1
    curl -s --max-time 10 "$ORC_URL/api/discover/mysql2/3306" >/dev/null 2>&1
    curl -s --max-time 10 "$ORC_URL/api/discover/mysql3/3306" >/dev/null 2>&1

    for r in mysql2 mysql3; do
        OK=false
        for i in $(seq 1 60); do
            if replica_threads_ok "$r"; then
                OK=true
                break
            fi
            fields=$(replica_status_fields "$r")
            IO=$(echo "$fields" | cut -d'|' -f1)
            SQL=$(echo "$fields" | cut -d'|' -f2)
            # IO up but SQL down: start SQL thread (common after STOP SQL_THREAD / partial start)
            if [ "$IO" = "Yes" ] && [ "$SQL" != "Yes" ]; then
                nudge_replica_threads "$r"
            elif [ -z "$IO" ] || [ "$IO" = "No" ]; then
                # Empty status or not configured — full repoint
                if [ "$((i % 15))" = "0" ]; then
                    repoint_replica_to_mysql1 "$r"
                else
                    nudge_replica_threads "$r"
                fi
            else
                nudge_replica_threads "$r"
            fi
            sleep 1
        done
        if [ "$OK" != "true" ]; then
            fail "Could not restore $r as replicating replica of mysql1 (status=$(replica_status_fields "$r"))"
            $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "SHOW SLAVE STATUS\G; SHOW REPLICA STATUS\G;" 2>/dev/null | head -60 || true
            summary
        fi
    done
    pass "Flat topology ready (mysql1 master, replicas IO/SQL=Yes)"
}

ensure_flat_topology

# ----------------------------------------------------------------
echo ""
echo "--- Test 1: SQL stopped + IO running is not DeadMaster while master is up ---"

$COMPOSE exec -T mysql2 mysql -uroot -ptestpass -e "$STOP_SQL_THREAD" 2>/dev/null
curl -s --max-time 10 "$ORC_URL/api/discover/mysql2/3306" >/dev/null 2>&1
sleep 3

ANALYSIS=$(curl -s --max-time 10 "$ORC_URL/api/replication-analysis" 2>/dev/null || echo "[]")
if echo "$ANALYSIS" | python3 -c "
import json, sys
data = json.load(sys.stdin)
if isinstance(data, dict):
    data = data.get('Details') or data.get('data') or []
if not isinstance(data, list):
    sys.exit(0)
for a in data:
    code = a.get('AnalysisCode') or a.get('Analysis') or ''
    if code == 'DeadMaster':
        sys.exit(1)
sys.exit(0)
" 2>/dev/null; then
    pass "No DeadMaster while master is reachable (SQL stopped on replica)"
else
    fail "Unexpected DeadMaster while master is still up"
fi

# Restore SQL thread only (IO was still running)
$COMPOSE exec -T mysql2 mysql -uroot -ptestpass -e "$START_SQL_THREAD" 2>/dev/null || \
    $COMPOSE exec -T mysql2 mysql -uroot -ptestpass -e "$START_REPLICA" 2>/dev/null || true
sleep 2
for i in $(seq 1 30); do
    fields=$(replica_status_fields mysql2)
    IO=$(echo "$fields" | cut -d'|' -f1)
    SQL=$(echo "$fields" | cut -d'|' -f2)
    if [ "$IO" = "Yes" ] && [ "$SQL" = "Yes" ]; then
        break
    fi
    sleep 1
done

# ----------------------------------------------------------------
echo ""
echo "--- Test 2: Unapplied relay events survive failover (drain before promote) ---"

$COMPOSE exec -T mysql1 mysql -uroot -ptestpass -e "
CREATE DATABASE IF NOT EXISTS orch_relay_test;
CREATE TABLE IF NOT EXISTS orch_relay_test.t (id INT PRIMARY KEY, v VARCHAR(64));
INSERT INTO orch_relay_test.t (id, v) VALUES (1, 'before_stop')
  ON DUPLICATE KEY UPDATE v='before_stop';
" 2>/dev/null

# Wait for both replicas to apply id=1 (fail hard if not)
for r in mysql2 mysql3; do
    APPLIED=false
    for i in $(seq 1 45); do
        COUNT=$($COMPOSE exec -T "$r" mysql -uroot -ptestpass -Nse "SELECT COUNT(*) FROM orch_relay_test.t WHERE id=1" 2>/dev/null | tr -d '[:space:]')
        if [ "$COUNT" = "1" ]; then
            APPLIED=true
            break
        fi
        # If replica not applying, try restarting SQL thread
        if [ "$((i % 10))" = "0" ]; then
            $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "$START_SQL_THREAD" 2>/dev/null || \
                $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "$START_REPLICA" 2>/dev/null || true
        fi
        sleep 1
    done
    if [ "$APPLIED" = "true" ]; then
        pass "$r applied id=1"
    else
        fail "$r never applied id=1 (COUNT=${COUNT:-empty} status=$(replica_status_fields "$r"))"
        summary
    fi
done

# Stop SQL on both replicas so subsequent master writes sit in relay logs only
$COMPOSE exec -T mysql2 mysql -uroot -ptestpass -e "$STOP_SQL_THREAD" 2>/dev/null
$COMPOSE exec -T mysql3 mysql -uroot -ptestpass -e "$STOP_SQL_THREAD" 2>/dev/null
sleep 1

# Committed on master; wait until IO has received into relay while SQL stays stopped
$COMPOSE exec -T mysql1 mysql -uroot -ptestpass -e "
INSERT INTO orch_relay_test.t (id, v) VALUES (2, 'in_relay_only')
  ON DUPLICATE KEY UPDATE v='in_relay_only';
" 2>/dev/null

for r in mysql2 mysql3; do
    READY=false
    for i in $(seq 1 45); do
        COUNT=$($COMPOSE exec -T "$r" mysql -uroot -ptestpass -Nse "SELECT COUNT(*) FROM orch_relay_test.t WHERE id=2" 2>/dev/null | tr -d '[:space:]')
        fields=$(replica_status_fields "$r")
        IO=$(echo "$fields" | cut -d'|' -f1)
        SQL=$(echo "$fields" | cut -d'|' -f2)
        READ_POS=$(echo "$fields" | cut -d'|' -f3)
        EXEC_POS=$(echo "$fields" | cut -d'|' -f4)
        # Positions optional on MySQL 9 when SHOW REPLICA STATUS is sparse:
        # unapplied row + IO up + SQL stopped is sufficient proof relay holds the event.
        if [ "$COUNT" = "0" ] && [ "$IO" = "Yes" ] && [ "$SQL" = "No" ]; then
            if [ -z "$READ_POS" ] || [ -z "$EXEC_POS" ] || [ "$READ_POS" != "$EXEC_POS" ]; then
                READY=true
                echo "$r: id=2 unapplied, IO=$IO SQL=$SQL Read=${READ_POS:-?} Exec=${EXEC_POS:-?}"
                break
            fi
        fi
        sleep 1
    done
    if [ "$READY" = "true" ]; then
        pass "$r has id=2 only in relay (SQL stopped, Read!=Exec)"
    else
        fail "$r not ready for failover drain test (COUNT=${COUNT:-?} status=$(replica_status_fields "$r"))"
        summary
    fi
done

echo "Stopping mysql1 (master) to force failover..."
$COMPOSE stop mysql1

echo "Waiting for recovery (max 90s)..."
RECOVERED=false
SUCCESSOR=""
for i in $(seq 1 90); do
    RECOVERIES=$(curl -s --max-time 10 "$ORC_URL/api/v2/recoveries" 2>/dev/null || echo "{}")
    HAS_RECOVERY=$(echo "$RECOVERIES" | python3 -c "
import json, sys
d = json.load(sys.stdin)
data = d.get('data', [])
if isinstance(d, list):
    data = d
for r in data:
    a = r.get('AnalysisEntry', {}).get('Analysis', '') or r.get('AnalysisEntry', {}).get('AnalysisCode', '')
    s = r.get('IsSuccessful', False)
    successor = r.get('SuccessorKey', {}).get('Hostname', '')
    if a in ('DeadMaster', 'DeadMasterAndSomeReplicas', 'DeadMasterAndReplicas') and s and successor:
        print(successor)
        sys.exit(0)
sys.exit(1)
" 2>/dev/null || true)
    if [ -n "$HAS_RECOVERY" ]; then
        SUCCESSOR="$HAS_RECOVERY"
        RECOVERED=true
        echo "Recovery detected after ${i}s; successor=$SUCCESSOR"
        break
    fi
    sleep 1
done

if [ "$RECOVERED" = "true" ]; then
    pass "Failover recovered with successor $SUCCESSOR"
    NEW_MASTER="mysql2"
    if echo "$SUCCESSOR" | grep -q mysql3; then
        NEW_MASTER="mysql3"
    fi
    sleep 3
    COUNT=$($COMPOSE exec -T "$NEW_MASTER" mysql -uroot -ptestpass -Nse "SELECT COUNT(*) FROM orch_relay_test.t WHERE id=2" 2>/dev/null | tr -d '[:space:]')
    if [ "$COUNT" = "1" ]; then
        pass "Promoted master $NEW_MASTER applied relay event id=2 (no data loss)"
    else
        fail "Promoted master $NEW_MASTER missing id=2 (COUNT=${COUNT:-empty}) — data loss"
    fi
else
    fail "No successful recovery within 90s"
fi

# ----------------------------------------------------------------
# Tests 3 and 4: only mysql3 received the last transaction. mysql2 has executed everything
# that it received, so its relay log is drained, but promoting it would lose that transaction.

# Run SQL on a container, or read a single value from it
run_sql() {
    $COMPOSE exec -T "$1" mysql -uroot -ptestpass -Nse "$2" 2>/dev/null | tr -d '\r'
}

# wait_until SECONDS COMMAND...: retry every second
wait_until() {
    local seconds="$1" i
    shift
    for i in $(seq 1 "$seconds"); do
        "$@" && return 0
        sleep 1
    done
    return 1
}

has_row() { [ "$(run_sql "$1" "SELECT COUNT(*) FROM orch_relay_test.t WHERE id=$2")" = "1" ]; }

# Has the replica received every transaction that mysql1 committed, applied or not?
received_all_of_mysql1() {
    local committed
    committed=$(run_sql mysql1 "SELECT REPLACE(@@global.gtid_executed, '\n', '')" | sed 's/\\n//g')
    [ "$(run_sql "$1" "SELECT GTID_SUBSET('$committed', CONCAT_WS(',', @@global.gtid_executed, (SELECT RECEIVED_TRANSACTION_SET FROM performance_schema.replication_connection_status WHERE CHANNEL_NAME='')))")" = "1" ]
}

orchestrator_sees_two_replicas() {
    curl -s --max-time 10 "$ORC_URL/api/instance-replicas/mysql1/3306" 2>/dev/null |
        python3 -c "import json, sys; sys.exit(0 if len(json.load(sys.stdin)) == 2 else 1)" 2>/dev/null
}

# mysql1 is the master again, and orchestrator is ready to fail it over again
prepare_next_failover() {
    # setup-replication.sh does not manage to stop a running replica on 5.7, and then cannot re-point it
    run_sql mysql2 "$STOP_REPLICA"
    run_sql mysql3 "$STOP_REPLICA"
    ensure_flat_topology
    curl -s --max-time 10 "$ORC_URL/api/ack-all-recoveries?comment=functional-test" >/dev/null 2>&1
    for r in mysql1 mysql2 mysql3; do
        curl -s --max-time 10 "$ORC_URL/api/end-downtime/$r/3306" >/dev/null 2>&1
    done
    if ! wait_until 60 orchestrator_sees_two_replicas; then
        fail "orchestrator does not see both replicas below mysql1"
        summary
    fi
    RECOVERIES_BEFORE=$(recovery_field all)
}

# Prints a field of the newest finished recovery of a dead master that is not in RECOVERIES_BEFORE; "all" prints known UIDs
recovery_field() {
    curl -s --max-time 10 "$ORC_URL/api/audit-recovery" 2>/dev/null | BEFORE="${RECOVERIES_BEFORE:-}" python3 -c "
import json, os, sys
recoveries = json.load(sys.stdin) or []
if sys.argv[1] == 'all':
    print(' '.join(r['UID'] for r in recoveries))
    sys.exit(0)
for r in recoveries:
    if r['UID'] in os.environ['BEFORE'].split() or not r['AnalysisEntry']['Analysis'].startswith('DeadMaster') or not r.get('RecoveryEndTimestamp'):
        continue
    print({'successful': r['IsSuccessful'], 'successor': (r.get('SuccessorKey') or {}).get('Hostname', ''), 'lost': ' '.join(k['Hostname'] for k in r.get('LostReplicas') or []), 'errors': ' '.join(r.get('AllErrors') or [])}[sys.argv[1]])
    break
" "$1" 2>/dev/null
}

recovery_finished() { [ -n "$(recovery_field successful)" ]; }

if [ "$IS_MARIADB" = "true" ]; then
    skip "Tests 3 and 4 need Oracle GTID"
else
    STOP_IO_THREAD="${STOP_SQL_THREAD/SQL_THREAD/IO_THREAD}"

    # These recoveries wait for a replica to catch up. That takes longer than the 10 seconds after which the shared
    # config allows another recovery of the same master, and two at once get in each other's way.
    $COMPOSE exec -T orchestrator sh -c "echo '{\"RecoveryPeriodBlockSeconds\": 600}' > /tmp/long-block.conf.json"
    curl -s --max-time 10 "$ORC_URL/api/reload-configuration?config=/tmp/long-block.conf.json" | grep -q '"Code":"OK"' ||
        fail "Cannot raise RecoveryPeriodBlockSeconds"

    echo ""
    echo "--- Test 3: nobody is promoted if the only replica with the last transaction cannot apply it ---"
    prepare_next_failover

    # mysql3 stops on a duplicate key. Its receiver goes on.
    run_sql mysql3 "SET GLOBAL super_read_only=0; SET sql_log_bin=0; INSERT INTO orch_relay_test.t VALUES (10, 'local')"
    run_sql mysql1 "INSERT INTO orch_relay_test.t VALUES (10, 'breaks_mysql3')"
    wait_until 30 has_row mysql2 10 || fail "mysql2 never applied id=10"
    run_sql mysql2 "$STOP_IO_THREAD"
    run_sql mysql1 "INSERT INTO orch_relay_test.t VALUES (11, 'only_on_mysql3')"
    if wait_until 30 received_all_of_mysql1 mysql3 && ! received_all_of_mysql1 mysql2 && ! has_row mysql3 11; then
        pass "Only mysql3 received id=11, and it cannot apply it"
    else
        fail "Test 3 is not set up as intended"
        summary
    fi

    $COMPOSE stop mysql1
    if wait_until 150 recovery_finished; then
        [ "$(recovery_field successful)" = "False" ] && pass "The recovery is recorded as failed" ||
            fail "The recovery is recorded as successful; successor=$(recovery_field successor)"
        recovery_field errors | grep -q "mysql2:3306: it lacks" && pass "The recovery says what mysql2 lacks" ||
            fail "The recovery does not say what mysql2 lacks" "$(recovery_field errors)"
    else
        fail "No finished recovery within 150s"
    fi
    for r in mysql2 mysql3; do
        [ "$(run_sql "$r" "SELECT @@global.read_only")" = "1" ] && pass "$r is still read-only" || fail "$r was opened for writes"
    done
    # Moving mysql3 below another server would delete its relay log, and with it the only copy
    [ "$(run_sql mysql3 "SELECT HOST FROM performance_schema.replication_connection_configuration WHERE CHANNEL_NAME=''")" = "mysql1" ] &&
        pass "mysql3 was not re-pointed" || fail "mysql3 was re-pointed"

    # An operator resolves the conflict, and nothing is lost
    run_sql mysql3 "SET sql_log_bin=0; DELETE FROM orch_relay_test.t WHERE id=10"
    run_sql mysql3 "$START_SQL_THREAD"
    wait_until 30 has_row mysql3 11 && pass "id=11 could still be applied from mysql3's relay log" || fail "id=11 is lost"

    echo ""
    echo "--- Test 4: a slow replica is promoted if only that one received the last transaction ---"
    prepare_next_failover

    # The backlog takes 25 seconds on mysql3, and no time elsewhere. That is longer than orchestrator waits before it
    # ranks the replicas, so mysql2 ranks first.
    run_sql mysql3 "$STOP_SQL_THREAD"
    SLOW_ID=$(run_sql mysql3 "SELECT @@server_id")
    BACKLOG="SET SESSION binlog_format=STATEMENT; CREATE TABLE IF NOT EXISTS orch_relay_test.slow (id INT PRIMARY KEY, v INT); REPLACE INTO orch_relay_test.slow VALUES (1, 0);"
    for i in $(seq 1 25); do
        BACKLOG="$BACKLOG UPDATE orch_relay_test.slow SET v=v+1+IF(@@server_id=$SLOW_ID, SLEEP(1), 0) WHERE id=1;"
    done
    run_sql mysql1 "$BACKLOG INSERT INTO orch_relay_test.t VALUES (20, 'end_of_backlog');"
    wait_until 30 has_row mysql2 20 || fail "mysql2 never applied id=20"
    run_sql mysql2 "$STOP_IO_THREAD"
    run_sql mysql1 "INSERT INTO orch_relay_test.t VALUES (21, 'only_on_mysql3')"
    if wait_until 30 received_all_of_mysql1 mysql3 && ! received_all_of_mysql1 mysql2 && ! has_row mysql3 20; then
        pass "Only mysql3 received id=21, and it is 25 seconds behind"
    else
        fail "Test 4 is not set up as intended"
        summary
    fi

    $COMPOSE stop mysql1
    if wait_until 150 recovery_finished; then
        [ "$(recovery_field successor)" = "mysql3" ] && pass "mysql3 is promoted" ||
            fail "successful=$(recovery_field successful) successor=$(recovery_field successor)" "$(recovery_field errors)"
        has_row mysql3 21 && pass "The new master has id=21" || fail "The new master lacks id=21"
        wait_until 30 has_row mysql2 21 && pass "mysql2 fetched id=21 from the new master" || fail "mysql2 never got id=21"
    else
        fail "No finished recovery within 150s"
    fi
fi

# Best-effort restore so a mid-suite run does not poison later tests.
curl -s --max-time 10 "$ORC_URL/api/reload-configuration" >/dev/null 2>&1 || true
echo "--- Cleanup: restart mysql1 (best-effort) ---"
$COMPOSE start mysql1 >/dev/null 2>&1 || true

# ----------------------------------------------------------------
# Issue #151: with both threads stopped, MariaDB deletes the relay log on the next START SLAVE
if [ "$IS_MARIADB" != "true" ]; then
    skip "Test 5 is about MariaDB GTID"
else
    echo ""
    echo "--- Test 5: A failover keeps what replicas received, when they are far behind (issue #151) ---"

    relay_query() {
        $COMPOSE exec -T "$1" mysql -uroot -ptestpass -Nse "$2" 2>/dev/null | tr -d '[:space:]'
    }
    master_of() {
        $COMPOSE exec -T "$1" mysql -uroot -ptestpass --vertical -e "SHOW SLAVE STATUS" 2>/dev/null | awk -F': *' '/Master_Host:/{print $2; exit}' | tr -d '[:space:]'
    }

    # setup-replication.sh does not manage to stop a running MariaDB replica, and then cannot re-point it: its first
    # statement sets super_read_only, which MariaDB does not have
    for r in mysql2 mysql3; do relay_query "$r" "STOP SLAVE"; done
    ensure_flat_topology
    for r in mysql2 mysql3; do
        if [ "$(master_of "$r")" != "mysql1" ]; then
            fail "$r replicates from '$(master_of "$r")', expected mysql1"
            summary
        fi
    done

    # This recovery takes longer than the 10 seconds after which the shared config allows another one of the same master,
    # and two at once promote different replicas
    $COMPOSE exec -T orchestrator sh -c "echo '{\"RecoveryPeriodBlockSeconds\": 600}' > /tmp/long-block.conf.json"
    curl -s --max-time 10 "$ORC_URL/api/reload-configuration?config=/tmp/long-block.conf.json" | grep -q '"Code":"OK"' ||
        fail "Cannot raise RecoveryPeriodBlockSeconds"

    # Test 2 left mysql1 in downtime, and with that no failover starts
    curl -s --max-time 10 "$ORC_URL/api/ack-all-recoveries?comment=functional-test" >/dev/null 2>&1
    for r in mysql1 mysql2 mysql3; do
        curl -s --max-time 10 "$ORC_URL/api/end-downtime/$r/3306" >/dev/null 2>&1
    done
    SEEN=""
    for i in $(seq 1 60); do
        SEEN=$(curl -s --max-time 10 "$ORC_URL/api/instance-replicas/mysql1/3306" 2>/dev/null | python3 -c "import json, sys; print(len(json.load(sys.stdin)))" 2>/dev/null)
        [ "$SEEN" = "2" ] && break
        sleep 1
    done
    if [ "$SEEN" != "2" ]; then
        fail "orchestrator sees ${SEEN:-no} replicas below mysql1, expected 2"
        summary
    fi

    # MariaDB 12 answers OFF or ON, older versions 0 or 1
    read_only_of() {
        relay_query "$1" "SELECT @@global.read_only" | sed 's/^OFF$/0/; s/^ON$/1/'
    }

    last_recovery_id() {
        curl -s --max-time 10 "$ORC_URL/api/v2/recoveries" 2>/dev/null | python3 -c "
import json, sys
print(max([r.get('Id', 0) for r in json.load(sys.stdin).get('data') or []] or [0]))" 2>/dev/null || echo 0
    }

    ROWS=20
    $COMPOSE exec -T mysql1 mysql -uroot -ptestpass -e "
        CREATE DATABASE IF NOT EXISTS orch_relay_test;
        DROP TABLE IF EXISTS orch_relay_test.behind;
        CREATE TABLE orch_relay_test.behind (id INT PRIMARY KEY);" 2>/dev/null
    for r in mysql2 mysql3; do
        for i in $(seq 1 45); do
            [ "$(relay_query "$r" "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='orch_relay_test' AND table_name='behind'")" = "1" ] && break
            sleep 1
        done
    done

    # A table lock holds up the SQL threads for longer than InstanceBulkOperationsWaitTimeoutSeconds (10 seconds), and
    # ends well before orchestrator gives up on the first replica (10 + 30 seconds)
    for r in mysql2 mysql3; do
        $COMPOSE exec -T "$r" mysql -uroot -ptestpass -e "LOCK TABLES orch_relay_test.behind WRITE; SELECT SLEEP(30);" >/dev/null 2>&1 &
    done
    sleep 2
    for i in $(seq 1 $ROWS); do echo "INSERT INTO orch_relay_test.behind VALUES ($i);"; done | \
        $COMPOSE exec -T mysql1 mysql -uroot -ptestpass 2>/dev/null
    MASTER_POS=$(relay_query mysql1 "SELECT @@gtid_binlog_pos")
    for r in mysql2 mysql3; do
        IO_POS=""
        for i in $(seq 1 15); do
            IO_POS=$($COMPOSE exec -T "$r" mysql -uroot -ptestpass --vertical -e "SHOW SLAVE STATUS" 2>/dev/null | awk -F': *' '/Gtid_IO_Pos:/{print $2; exit}' | tr -d '[:space:]')
            [ "$IO_POS" = "$MASTER_POS" ] && break
            sleep 0.5
        done
        if [ -n "$MASTER_POS" ] && [ "$IO_POS" = "$MASTER_POS" ]; then
            pass "$r received everything ($IO_POS)"
        else
            fail "$r received $IO_POS, expected $MASTER_POS"
            summary
        fi
    done

    PREVIOUS_ID=$(last_recovery_id)
    echo "Stopping mysql1 (master) to force failover..."
    $COMPOSE stop -t 2 mysql1
    # Without this, the test would also pass if a lock was never taken, or already ended. Checked after the stop: a
    # replica that is still behind now is held up, not just slow, because it applies this few transactions at once
    for r in mysql2 mysql3; do
        APPLIED=$(relay_query "$r" "SELECT @@global.gtid_slave_pos")
        if [ -n "$APPLIED" ] && [ "${APPLIED##*-}" -lt "${MASTER_POS##*-}" ]; then
            pass "$r applied only up to $APPLIED: its SQL thread is held up"
        else
            fail "$r applied up to '$APPLIED', expected less than $MASTER_POS: the lock does not hold up its SQL thread"
            summary
        fi
    done

    SUCCESSOR=""
    for i in $(seq 1 150); do
        SUCCESSOR=$(curl -s --max-time 10 "$ORC_URL/api/v2/recoveries" 2>/dev/null | PREVIOUS_ID="$PREVIOUS_ID" python3 -c "
import json, os, sys
for r in json.load(sys.stdin).get('data') or []:
    if r.get('Id', 0) > int(os.environ['PREVIOUS_ID']) and r.get('IsSuccessful'):
        print(r.get('SuccessorKey', {}).get('Hostname', ''))
        break" 2>/dev/null || true)
        [ -n "$SUCCESSOR" ] && break
        sleep 1
    done
    wait
    if [ -n "$SUCCESSOR" ]; then
        pass "Failover recovered after ${i}s with successor $SUCCESSOR"
        COUNT=$(relay_query "$SUCCESSOR" "SELECT COUNT(*) FROM orch_relay_test.behind")
        if [ "$COUNT" = "$ROWS" ]; then
            pass "$SUCCESSOR has all $ROWS transactions that the replicas received"
        else
            fail "$SUCCESSOR has ${COUNT:-?} of the $ROWS transactions that the replicas received: data loss"
        fi
        OTHER=mysql2
        [ "$SUCCESSOR" = "mysql2" ] && OTHER=mysql3
        for i in $(seq 1 30); do
            [ "$(master_of "$OTHER")" = "$SUCCESSOR" ] && [ "$(relay_query "$OTHER" "SELECT COUNT(*) FROM orch_relay_test.behind")" = "$ROWS" ] && break
            sleep 1
        done
        if [ "$(master_of "$OTHER")" = "$SUCCESSOR" ] && [ "$(relay_query "$OTHER" "SELECT COUNT(*) FROM orch_relay_test.behind")" = "$ROWS" ]; then
            pass "$OTHER replicates from $SUCCESSOR and has all $ROWS transactions"
        else
            fail "$OTHER replicates from '$(master_of "$OTHER")' and has $(relay_query "$OTHER" "SELECT COUNT(*) FROM orch_relay_test.behind") of $ROWS transactions"
        fi
        if [ "$(read_only_of "$SUCCESSOR")" = "0" ] && [ "$(read_only_of "$OTHER")" = "1" ]; then
            pass "Only $SUCCESSOR accepts writes"
        else
            fail "read_only: $SUCCESSOR=$(read_only_of "$SUCCESSOR"), $OTHER=$(read_only_of "$OTHER"), expected 0 and 1"
        fi
    else
        fail "No successful recovery within 150s"
    fi

    curl -s --max-time 10 "$ORC_URL/api/reload-configuration" >/dev/null 2>&1 || true
    echo "--- Cleanup: restart mysql1 (best-effort) ---"
    $COMPOSE start mysql1 >/dev/null 2>&1 || true
fi

# ----------------------------------------------------------------
# Tests 6 and 7: both replicas received everything. mysql3 executed more of it, so orchestrator tries it first, but it does
# not get to the end in time. mysql2 does, and is promoted.
source_of() {
    if [ "$IS_MARIADB" = "true" ]; then
        $COMPOSE exec -T "$1" mysql -uroot -ptestpass --vertical -e "SHOW SLAVE STATUS" 2>/dev/null | awk -F': *' '/Master_Host:/{print $2; exit}' | tr -d '[:space:]'
    else
        run_sql "$1" "SELECT HOST FROM performance_schema.replication_connection_configuration WHERE CHANNEL_NAME=''"
    fi
}

received_everything() {
    if [ "$IS_MARIADB" = "true" ]; then
        local committed
        committed=$(run_sql mysql1 "SELECT @@global.gtid_binlog_pos")
        [ -n "$committed" ] && [ "$($COMPOSE exec -T "$1" mysql -uroot -ptestpass --vertical -e "SHOW SLAVE STATUS" 2>/dev/null | awk -F': *' '/Gtid_IO_Pos:/{print $2; exit}' | tr -d '[:space:]')" = "$committed" ]
    else
        received_all_of_mysql1 "$1"
    fi
}

# Does the replica's status say that it executed everything it received? With a parallel applier this can come a moment after
# the rows do.
position_is_up_to_date() {
    local status sql=REPLICA
    [ "$(run_sql "$1" "SELECT @@version LIKE '5.7%'")" = "1" ] && sql=SLAVE
    [ "$IS_MARIADB" = "true" ] && sql=SLAVE
    status=$($COMPOSE exec -T "$1" mysql -uroot -ptestpass --vertical -e "SHOW $sql STATUS" 2>/dev/null | tr -d '\r')
    echo "$status" | awk -F': *' '
        $1 ~ /^ *(Master|Source)_Log_File$/       { read_file = $2 }
        $1 ~ /^ *Read_(Master|Source)_Log_Pos$/   { read_pos = $2 }
        $1 ~ /^ *Relay_(Master|Source)_Log_File$/ { exec_file = $2 }
        $1 ~ /^ *Exec_(Master|Source)_Log_Pos$/   { exec_pos = $2 }
        END { exit !(read_file != "" && read_file == exec_file && read_pos == exec_pos) }'
}

row_count() { run_sql "$1" "SELECT COUNT(*) FROM orch_relay_test.$2"; }
has_rows() { [ "$(row_count "$1" "$2")" = "$3" ]; }
replicates_from() { [ "$(source_of "$1")" = "$2" ]; }

# hold_up REPLICA TABLE SECONDS: a table lock keeps the applier from going on
hold_up() {
    $COMPOSE exec -T "$1" mysql -uroot -ptestpass -e "LOCK TABLES orch_relay_test.$2 WRITE; SELECT SLEEP($3);" >/dev/null 2>&1 &
}

# slow_updates REPLICA SECONDS: updates that take a second each on that replica, and no time elsewhere. MySQL needs these
# instead of a table lock: STOP REPLICA waits for the lock, so orchestrator would wait too, until nobody is behind.
slow_updates() {
    local id i
    id=$(run_sql "$1" "SELECT @@server_id")
    for i in $(seq 1 "$2"); do
        echo "UPDATE orch_relay_test.slow SET v=v+1+IF(@@server_id=$id, SLEEP(1), 0) WHERE id=1;"
    done
}

# leave_mysql3_behind slow|broken
leave_mysql3_behind() {
    local r
    prepare_next_failover
    run_sql mysql1 "DROP TABLE IF EXISTS orch_relay_test.first_part, orch_relay_test.second_part;
        CREATE TABLE orch_relay_test.first_part (id INT PRIMARY KEY); CREATE TABLE orch_relay_test.second_part (id INT PRIMARY KEY);"
    for r in mysql2 mysql3; do
        wait_until 45 has_rows "$r" second_part 0 || fail "$r never got the tables"
        [ "$IS_MARIADB" = "true" ] || run_sql "$r" "SET GLOBAL super_read_only=0"
    done

    local first="" second=""
    # orchestrator waits 10 seconds before it ranks the replicas. mysql2 must still be held up then, and be done before
    # orchestrator gives up on it. mysql3 must be held up for longer than orchestrator waits for it (10 + 30 seconds).
    if [ "$1" = "broken" ]; then
        run_sql mysql3 "SET sql_log_bin=0; INSERT INTO orch_relay_test.second_part VALUES (1)"
    fi
    if [ "$IS_MARIADB" = "true" ]; then
        hold_up mysql2 first_part 40
        [ "$1" = "broken" ] || hold_up mysql3 second_part 100
        sleep 2
    else
        first="SET SESSION binlog_format=STATEMENT; CREATE TABLE IF NOT EXISTS orch_relay_test.slow (id INT PRIMARY KEY, v INT); REPLACE INTO orch_relay_test.slow VALUES (1, 0); $(slow_updates mysql2 30)"
        [ "$1" = "broken" ] || second="SET SESSION binlog_format=STATEMENT; $(slow_updates mysql3 80)"
    fi
    run_sql mysql1 "$first INSERT INTO orch_relay_test.first_part VALUES (1);"
    # Otherwise MySQL's parallel applier can reach the conflict in second_part before it has executed the rest
    wait_until 10 has_rows mysql3 first_part 1 || fail "mysql3 never applied first_part"
    # MySQL's parallel applier updates the executed position only every replica_checkpoint_period. If the conflict stops it
    # before that, the position stays behind. orchestrator then ranks mysql2 first, and never tries mysql3.
    wait_until 10 position_is_up_to_date mysql3 && pass "mysql3's executed position includes first_part, so orchestrator ranks it above mysql2" ||
        fail "mysql3's executed position never caught up with first_part"
    run_sql mysql1 "$second INSERT INTO orch_relay_test.second_part VALUES (1); INSERT INTO orch_relay_test.second_part VALUES (2);"
    if wait_until 15 received_everything mysql2 && wait_until 15 received_everything mysql3 && wait_until 10 has_rows mysql3 first_part 1; then
        pass "Both replicas received everything, and mysql3 ($1) executed more of it"
    else
        fail "The replicas are not set up as intended"
        summary
    fi

    $COMPOSE stop -t 2 mysql1
    if ! wait_until 150 recovery_finished; then
        fail "No finished recovery within 150s"
        summary
    fi
    [ "$(recovery_field successor)" = "mysql2" ] && pass "mysql2 is promoted, because mysql3 did not catch up in time" ||
        fail "successful=$(recovery_field successful) successor=$(recovery_field successor), expected mysql2" "$(recovery_field errors)"
    has_rows mysql2 second_part 2 && pass "The new master has everything that was received" || fail "The new master lacks transactions"
    [ "$(recovery_field lost)" = "mysql3" ] && pass "The recovery reports mysql3 as lost, so that somebody can move it" ||
        fail "The recovery reports '$(recovery_field lost)' as lost, expected mysql3"
    replicates_from mysql3 mysql1 && pass "mysql3 was not detached: that would delete its relay log" ||
        fail "mysql3 replicates from '$(source_of mysql3)', expected mysql1"
}

$COMPOSE exec -T orchestrator sh -c "echo '{\"RecoveryPeriodBlockSeconds\": 600}' > /tmp/long-block.conf.json"
curl -s --max-time 10 "$ORC_URL/api/reload-configuration?config=/tmp/long-block.conf.json" | grep -q '"Code":"OK"' ||
    fail "Cannot raise RecoveryPeriodBlockSeconds"

echo ""
echo "--- Test 6: a replica that cannot apply its relay log is reported, and keeps the relay log ---"
leave_mysql3_behind broken
run_sql mysql3 "SET sql_log_bin=0; DELETE FROM orch_relay_test.second_part WHERE id=1"
run_sql mysql3 "$START_SQL_THREAD"
wait_until 30 has_rows mysql3 second_part 2 && pass "After the conflict is resolved, mysql3 applies the rest from its own relay log" ||
    fail "mysql3 has $(row_count mysql3 second_part) of 2 rows: its relay log is lost"
wait

# This one is last, because it writes to mysql2 when that is the master. On MariaDB, a replica that has such a
# transaction can no longer replicate from mysql1.
echo ""
echo "--- Test 7: a replica that is too slow is reported, and keeps applying what it received ---"
leave_mysql3_behind slow
wait_until 120 has_rows mysql3 second_part 2 && pass "mysql3 applied the rest from its own relay log, with mysql1 still down" ||
    fail "mysql3 has $(row_count mysql3 second_part) of 2 rows: its relay log is lost"
wait
curl -s --max-time 60 "$ORC_URL/api/relocate/mysql3/3306/mysql2/3306" >/dev/null 2>&1
run_sql mysql2 "INSERT INTO orch_relay_test.second_part VALUES (3)"
wait_until 30 has_rows mysql3 second_part 3 && pass "An operator can now move mysql3 below the new master" ||
    fail "mysql3 replicates from '$(source_of mysql3)' and does not get new rows from mysql2"

curl -s --max-time 10 "$ORC_URL/api/reload-configuration" >/dev/null 2>&1 || true
$COMPOSE start mysql1 >/dev/null 2>&1 || true

summary
