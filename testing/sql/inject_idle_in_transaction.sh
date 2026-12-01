#!/bin/bash
#
# aiHelpDesk fault injection helpder script.
#
# Inject: a session stuck idle in a transaction with uncommitted writes.
#
# The injected backend:
#   - Holds a RowExclusiveLock on iit_writes_test
#   - Has backend_xid IS NOT NULL (confirmed write via UPDATE)
#   - State is "idle in transaction": psql ran the UPDATE and is waiting for its
#     next command, like an application that opened a transaction and went away
#
# It used to run pg_sleep(600) inside the transaction, which left the state
# "active": not an idle-in-transaction session, so the connection playbooks (and
# the fault's own recovery check) did not apply to it.
#
# The agent should call get_active_connections to find it, get_session_info to
# assess the uncommitted work, then terminate_connection to clean it up.

# Create the test table.
psql -h host.docker.internal -p 15432 -U postgres -d testdb -c "
CREATE TABLE IF NOT EXISTS iit_writes_test (
    id   INT PRIMARY KEY,
    val  TEXT
);
INSERT INTO iit_writes_test VALUES (1, 'initial')
    ON CONFLICT (id) DO NOTHING;
"

# Start a background session holding an uncommitted write transaction.
# application_name=iit_fault_session identifies it for teardown.
# The statements are piped in and stdin is then held open with sleep, so psql
# executes them and waits for the next command: state='idle in transaction'.
# $! is psql, the last command of the pipeline, which teardown kills.
{ printf "BEGIN;\nUPDATE iit_writes_test SET val = 'locked_by_fault' WHERE id = 1;\n"; sleep 600; } \
    | psql "host=postgres port=5432 dbname=testdb user=postgres password=testpass application_name=iit_fault_session" \
    >/dev/null 2>&1 &
echo $! > /tmp/iit_fault_pid.txt

echo "Injected: session with uncommitted write transaction (application_name=iit_fault_session)"
