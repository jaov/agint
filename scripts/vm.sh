#!/bin/sh
# Manage the long-lived agint test VM remote.
#
#   scripts/vm.sh up        create/start the VM, deploy agint, ensure repo + token
#   scripts/vm.sh deploy    rebuild and redeploy the binary, rotate the token
#   scripts/vm.sh status    show VM, service, and API state
#   scripts/vm.sh token     print the API token
#   scripts/vm.sh url       print the SSH clone URL
#   scripts/vm.sh remote    add/update the "vm" git remote and ssh command
#   scripts/vm.sh ssh ...   run a command in the guest
#   scripts/vm.sh destroy   remove the VM and its DHCP reservation
#
# The VM disk and image cache live on persistent storage; configuration and the
# client key live under ~/.local/share/agint-vm. Override with the AGINT_VM_*
# environment variables below.

set -eu

REPO_ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)

VM_NAME=${AGINT_VM_NAME:-agint-test}
STATE_DIR=${AGINT_VM_STATE_DIR:-/mnt/totalnet/archivos/agint-vm}
CONFIG_DIR=${AGINT_VM_CONFIG_DIR:-$HOME/.local/share/agint-vm}
CONFIG=$CONFIG_DIR/vm.json
KEY=$CONFIG_DIR/client_ed25519
TOKEN_FILE=$CONFIG_DIR/token
IP=${AGINT_VM_IP:-192.168.122.50}
OWNER=${AGINT_VM_OWNER:-agint}
REPO_NAME=${AGINT_VM_REPO:-agint}
SSH_PORT=${AGINT_VM_SSH_PORT:-2222}
HTTP_PORT=${AGINT_VM_HTTP_PORT:-8080}
REMOTE=${AGINT_VM_REMOTE:-vm}
SSH_ALIAS=${AGINT_VM_SSH_ALIAS:-agint-test}

IMAGE_URL=https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
IMAGE_SHA256=04e8f2461a16a44e78a370284471f29616cdd9baf1893df25807b71f985b6c94

SSH_URL="ssh://$OWNER@$SSH_ALIAS/$OWNER/$REPO_NAME.git"
API_URL="http://$IP:$HTTP_PORT"
SSH_MARK_BEGIN='# >>> agint vm >>>'
SSH_MARK_END='# <<< agint vm <<<'

usage() {
	sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'
}

die() {
	echo "agint vm: $*" >&2
	exit 1
}

vm() {
	sub=$1
	shift
	vmlite "$sub" -state-dir "$STATE_DIR" "$@"
}

ensure_config() {
	[ -d "$STATE_DIR" ] || die "state dir $STATE_DIR is missing (is the share mounted?)"
	mkdir -p "$CONFIG_DIR"
	chmod 700 "$CONFIG_DIR"
	if [ ! -f "$KEY" ]; then
		ssh-keygen -q -t ed25519 -N '' -f "$KEY" >/dev/null
	fi
	if [ ! -f "$CONFIG" ]; then
		mkdir -p "$STATE_DIR/cache"
		cat >"$CONFIG" <<EOF
{
  "name": "$VM_NAME",
  "memory": 1536,
  "cpus": 2,
  "os_variant": "ubuntu24.04",
  "firmware": "bios",
  "source": {
    "type": "cloud_image",
    "url": "$IMAGE_URL",
    "sha256": "$IMAGE_SHA256",
    "cache": "$STATE_DIR/cache"
  },
  "disk": { "size": 4, "format": "qcow2" },
  "network": { "mode": "auto" },
  "graphics": { "type": "none" },
  "ssh": {
    "user": "ubuntu",
    "key": "$KEY"
  }
}
EOF
	fi
	ensure_ssh_config
}

ensure_ssh_config() {
	mkdir -p "$HOME/.ssh"
	chmod 700 "$HOME/.ssh"
	config=$HOME/.ssh/config
	tmp=$(mktemp)
	if [ -f "$config" ]; then
		awk -v begin="$SSH_MARK_BEGIN" -v end="$SSH_MARK_END" '
			$0 == begin { skip = 1; next }
			$0 == end { skip = 0; next }
			!skip
		' "$config" >"$tmp"
	fi
	cat >>"$tmp" <<EOF
$SSH_MARK_BEGIN
Host $SSH_ALIAS
  HostName $IP
  Port $SSH_PORT
  User $OWNER
  IdentityFile $KEY
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
$SSH_MARK_END
EOF
	mv "$tmp" "$config"
	chmod 600 "$config"
}

reserve_ip() {
	mac=$(virsh -c qemu:///system domiflist "$VM_NAME" | awk '$2 == "network" { print $5; exit }')
	[ -n "$mac" ] || die "could not determine the MAC address of $VM_NAME"
	if ! virsh -c qemu:///system net-dumpxml default | grep -q "mac='$mac'"; then
		virsh -c qemu:///system net-update default add ip-dhcp-host \
			"<host mac='$mac' name='$VM_NAME' ip='$IP'/>" --live --config >/dev/null
	fi
}

wait_ssh() {
	vm ssh -timeout 300s -command true "$CONFIG" >/dev/null
}

ensure_up() {
	vm up "$CONFIG"
	virsh -c qemu:///system autostart "$VM_NAME" >/dev/null 2>&1 || true
	reserve_ip

	current=$(vm inspect "$CONFIG" | awk '/^IP:/ { print $2; exit }')
	if [ "$current" != "$IP" ]; then
		vm restart "$CONFIG" >/dev/null
	fi
	wait_ssh

	current=$(vm inspect "$CONFIG" | awk '/^IP:/ { print $2; exit }')
	[ "$current" = "$IP" ] || die "guest address is $current, expected $IP"
}

build_binary() {
	BIN=$(mktemp "${TMPDIR:-/tmp}/agint.XXXXXX")
	trap 'rm -f "$BIN"' EXIT
	(
		cd "$REPO_ROOT"
		CGO_ENABLED=0 go build -trimpath -o "$BIN" ./cmd/agint
	)
}

bootstrap_script() {
	cat <<'EOF'
#!/bin/bash
set -euo pipefail

install -m 0755 /tmp/agint /usr/local/bin/agint
id agint >/dev/null 2>&1 || \
	useradd --system --home-dir /var/lib/agint --create-home --shell /usr/sbin/nologin --user-group agint
install -d -o agint -g agint -m 0750 /var/lib/agint

cat >/etc/systemd/system/agint.service <<'UNIT'
[Unit]
Description=agint test forge
After=network-online.target
Wants=network-online.target

[Service]
User=agint
Group=agint
StateDirectory=agint
StateDirectoryMode=0750
ExecStart=/usr/local/bin/agint serve -data-dir /var/lib/agint -ssh-addr 0.0.0.0:2222 -http-addr 0.0.0.0:8080
Restart=always
RestartSec=2
Environment=AGINT_LOG_LEVEL=info

[Install]
WantedBy=multi-user.target
UNIT

systemctl daemon-reload
systemctl enable agint >/dev/null
systemctl restart agint

# The API being reachable means migrations finished and the DB is writable.
for _ in $(seq 1 50); do
	curl -s -o /dev/null http://127.0.0.1:8080/api/v1/repos && break
	sleep 0.2
done

sudo -u agint /usr/local/bin/agint user create -data-dir /var/lib/agint -username "$AGINT_FORGE_USER" >/dev/null 2>&1 || true
sudo -u agint /usr/local/bin/agint key add -data-dir /var/lib/agint -username "$AGINT_FORGE_USER" -key /tmp/agint-client.pub >/dev/null 2>&1 || true

token=$(sudo -u agint /usr/local/bin/agint user token -data-dir /var/lib/agint -username "$AGINT_FORGE_USER" 2>/dev/null | grep '^agint_' | tail -n1)
[ -n "$token" ] || { echo "token generation failed" >&2; exit 1; }
umask 077
printf '%s\n' "$token" > /var/lib/agint/.token
chown agint:agint /var/lib/agint/.token
chmod 0600 /var/lib/agint/.token

systemctl restart agint
EOF
}

deploy() {
	ensure_up
	build_binary

	vm scp "$BIN" /tmp/agint "$CONFIG"
	vm scp "$KEY.pub" /tmp/agint-client.pub "$CONFIG"
	bootstrap_script >"$CONFIG_DIR/bootstrap.sh"
	vm scp "$CONFIG_DIR/bootstrap.sh" /tmp/bootstrap.sh "$CONFIG"
	vm ssh -timeout 120s -command "sudo -n env AGINT_FORGE_USER='$OWNER' bash /tmp/bootstrap.sh" "$CONFIG"

	umask 077
	token=$(vm ssh -timeout 60s -command 'sudo -n cat /var/lib/agint/.token' "$CONFIG" |
		tr -d '\r' | grep '^agint_' | tail -n1)
	[ -n "$token" ] || die "could not read the API token from the guest"
	printf '%s\n' "$token" >"$TOKEN_FILE"
	chmod 600 "$TOKEN_FILE"

	# Creating an existing repo returns 409; both outcomes are fine.
	code=$(curl -sS -o /dev/null -w '%{http_code}' \
		-H "Authorization: Bearer $token" -H 'Content-Type: application/json' \
		-d "{\"name\":\"$REPO_NAME\"}" "$API_URL/api/v1/repos")
	case "$code" in
	201 | 409) ;;
	*) die "repo creation returned HTTP $code" ;;
	esac

	echo "agint test remote ready"
	echo "  git:   $SSH_URL"
	echo "  api:   $API_URL"
	echo "  token: $TOKEN_FILE"
}

cmd_remote() {
	ensure_config
	git -C "$REPO_ROOT" remote get-url "$REMOTE" >/dev/null 2>&1 &&
		git -C "$REPO_ROOT" remote set-url "$REMOTE" "$SSH_URL" ||
		git -C "$REPO_ROOT" remote add "$REMOTE" "$SSH_URL"
	git -C "$REPO_ROOT" config --unset core.sshCommand 2>/dev/null || true
	git -C "$REPO_ROOT" remote -v | grep "^$REMOTE"
}

cmd_status() {
	vm status "$CONFIG"
	vm ssh -timeout 120s -command 'systemctl is-active agint; systemctl --no-pager --lines=0 status agint | head -3' "$CONFIG" || true
	code=$(curl -s -o /dev/null -w '%{http_code}' "$API_URL/api/v1/repos" || true)
	echo "api: $API_URL (HTTP $code)"
	echo "url: $SSH_URL"
}

cmd_destroy() {
	mac=$(virsh -c qemu:///system domiflist "$VM_NAME" 2>/dev/null | awk '$2 == "network" { print $5; exit }')
	vm destroy -force "$CONFIG" || true
	if [ -n "$mac" ]; then
		virsh -c qemu:///system net-update default delete ip-dhcp-host \
			"<host mac='$mac'/>" --live --config >/dev/null 2>&1 || true
	fi
	virsh -c qemu:///system undefine "$VM_NAME" >/dev/null 2>&1 || true
	rm -rf "$STATE_DIR/$VM_NAME"
	echo "destroyed $VM_NAME"
}

case ${1:-} in
up)
	ensure_config
	deploy
	;;
deploy)
	ensure_config
	deploy
	;;
status)
	ensure_config
	cmd_status
	;;
token)
	[ -r "$TOKEN_FILE" ] || die "no token yet; run scripts/vm.sh deploy"
	cat "$TOKEN_FILE"
	;;
url)
	echo "$SSH_URL"
	;;
remote)
	cmd_remote
	;;
ssh)
	shift
	vm ssh -timeout 120s -command "$*" "$CONFIG"
	;;
destroy)
	[ -f "$CONFIG" ] || die "no VM config at $CONFIG"
	cmd_destroy
	;;
help | -h | --help | '')
	usage
	;;
*)
	usage >&2
	die "unknown command: $1"
	;;
esac
