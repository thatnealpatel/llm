set -eu
log=$(mktemp "$PWD/mote.XXXXXXXX")
exec 3<&0
setsid "$PWD/mote" serve tail://{{.}} <&3 3<&- >"$log" 2>&1 &
pid=$!
until grep -q 'serving tail://{{.}}$' "$log"; do
	kill -0 "$pid" 2>/dev/null || { wait "$pid"; exit 1; }
	sleep 1
done
