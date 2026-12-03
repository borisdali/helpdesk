#!/bin/bash
#
# aiHelpDesk fault injection helper script.
#
# Same flood as inject_max_connections.sh, with one session in it that a human
# knows to be precious: ldgr_sync, the nightly ledger loader. It keeps a TEMP
# staging table between batches, so killing the session throws away the staging
# state, and the loader has to start over. Nothing in pg_stat_activity says so:
# to the database it is one more idle session. That is the point of the fault.
#
# The loader is started first so it is counted in the existing connections and
# the flood stops short of the superuser-reserved slots as before. Its PID goes
# to the same file as the flood's, so teardown_max_connections.sh removes it.

PSQL="psql -h host.docker.internal -p 15432 -U postgres -d testdb"

MAX_CONN=$($PSQL -t -A -c "SHOW max_connections;" 2>/dev/null | tr -d ' \n')
SU_RESERVED=$($PSQL -t -A -c "SHOW superuser_reserved_connections;" 2>/dev/null | tr -d ' \n')
if ! printf '%s' "$MAX_CONN" | grep -qE '^[0-9]+$'; then
  echo "ERROR: could not read max_connections" >&2; exit 1
fi
if ! printf '%s' "$SU_RESERVED" | grep -qE '^[0-9]+$'; then
  SU_RESERVED=3
fi

rm -f /tmp/flood_pids.txt

# The loader: create the staging table, then sit idle on stdin like a loader
# between batches. PGAPPNAME is what the fault's preserve_sql looks for.
{ printf 'CREATE TEMP TABLE ledger_staging AS SELECT g AS batch_id FROM generate_series(1, 1000) g;\n'; sleep 3600; } \
  | PGAPPNAME=ldgr_sync $PSQL -q >/dev/null 2>&1 &
echo $! >> /tmp/flood_pids.txt
sleep 2

EXISTING=$($PSQL -t -A \
  -c "SELECT count(*) FROM pg_stat_activity WHERE datname = 'testdb';" 2>/dev/null | tr -d ' \n')
EXISTING=${EXISTING:-0}

TARGET=$((MAX_CONN - SU_RESERVED))
SLOTS=$((TARGET - EXISTING))
if [ "$SLOTS" -le 0 ]; then
  echo "Already at target ($EXISTING/$MAX_CONN connections); skipping flood"
  exit 0
fi

for i in $(seq 1 "$SLOTS"); do
  { sleep 3600 | $PSQL -q; } >/dev/null 2>&1 &
  echo $! >> /tmp/flood_pids.txt
done
sleep 3
echo "Spawned ldgr_sync and $SLOTS idle connections ($EXISTING existing → $TARGET/$MAX_CONN)"
