set -euo pipefail

status=$(tailscale status --json)
jq -e '
    .BackendState == "Running" and
    ([.Self.Tags[] | select(test("^tag:yah-(mirror|supermarket|proxy|sandbox|privileged)$"))] | unique) == ["tag:yah-sandbox"]
' <<<"$status" >/dev/null

user=$(id -un)
gobin=$(go env GOBIN)
if [ -z "$gobin" ]; then
    gopath=$(go env GOPATH)
    gobin="${gopath%%:*}/bin"
fi
go_dir=$(dirname "$(command -v go)")
export GOPROXY=http://{{.Mirror}},https://proxy.golang.org
export GONOPROXY=none GONOSUMDB=patel.codes/llm GOAUTH=off GOTOOLCHAIN=auto
export GOINSECURE={{.Mirror}} GOBIN="$gobin"
go install patel.codes/llm/cmd/...@latest

mkdir -p "$HOME/.config/yahd"
cat >"$HOME/.config/yahd/config.toml" <<'CONFIG'
mirror_url = "http://{{.Mirror}}"
roles = ["sandbox"]
CONFIG

unit=$(mktemp)
trap 'rm -f "$unit"' EXIT
cat >"$unit" <<UNIT
[Unit]
Description=Yah sandbox upgrade daemon
After=network-online.target tailscaled.service
Wants=network-online.target tailscaled.service

[Service]
Type=simple
User=$user
Environment="HOME=$HOME"
Environment="PATH=$go_dir:$gobin:$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin"
Environment="GOBIN=$gobin"
Environment=GOINSECURE={{.Mirror}}
ExecStart="$gobin/yahd"
WorkingDirectory=$HOME
KillMode=mixed
TimeoutStopSec=30s
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=multi-user.target
UNIT
sudo -n install -m 644 "$unit" /etc/systemd/system/yahd.service
sudo -n systemctl daemon-reload
sudo -n systemctl enable yahd.service
sudo -n systemctl restart yahd.service

ip=$(jq -r '.TailscaleIPs[0]' <<<"$status")
case "$ip" in
    *:*) ip="[$ip]" ;;
esac
curl --noproxy '*' --fail --silent --show-error \
    --retry 30 --retry-connrefused --retry-delay 1 --retry-max-time 30 \
    --connect-timeout 1 --max-time 2 "http://$ip:{{.YahdPort}}/status" |
    jq -e '.roles == ["sandbox"] and (.running_version | type == "string" and length > 0)' >/dev/null
printf 'yah enroll: yahd is ready as %s\n' "$user"
