package worker

import (
	"fmt"
	"path/filepath"
	"strings"
)

// UnitOptions configure SystemdUnit.
type UnitOptions struct {
	// Binary is the absolute path of the flyke binary.
	Binary string
	// Python is the interpreter that runs the workflow code ("" = found at start).
	Python      string
	User        string
	StateDir    string
	StopTimeout string
}

const unitTemplate = `# Flyke worker: runs ` + "`flyke worker start`" + ` at boot with the credential saved by ` + "`join`" + `.
#
#   flyke worker systemd-unit | sudo tee /etc/systemd/system/flyke-worker.service
#   sudo systemctl daemon-reload && sudo systemctl enable --now flyke-worker
#
# Create the service user and register once first, with the same state directory:
#   sudo useradd --system --create-home --home-dir {state_dir} --shell /usr/sbin/nologin {user}
#   sudo -u {user} {binary} worker join --state-dir {state_dir} --no-start --url … --token …
[Unit]
Description=Flyke worker
Documentation=https://github.com/flyke-org/flyke/blob/main/docs/worker.md
Wants=network-online.target
After=network-online.target

[Service]
Type=exec
User={user}
{state_directory}# Optional KEY=value lines, e.g. FLYKE_WORKER_SLOTS=8 or variables your tasks read.
EnvironmentFile=-/etc/flyke-worker.env
ExecStart={exec_start}
# The first SIGTERM drains: stop polling, finish running work, exit 0. Give work time to
# finish and signal only the agent, not the processes your tasks started.
KillMode=mixed
TimeoutStopSec={stop_timeout}
Restart=on-failure
RestartSec=5
# 2: not registered, 3: credential revoked (` + "`flyke workers rm`" + `). Restarting will not help.
RestartPreventExitStatus=2 3
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
`

// SystemdUnit returns a systemd unit that runs `flyke worker start` at boot.
func SystemdUnit(o UnitOptions) string {
	stateDir, _ := filepath.Abs(o.StateDir)
	// systemd creates /var/lib/<name> owned by User=; anywhere else must already exist.
	stateDirectory := ""
	if rel, err := filepath.Rel("/var/lib", stateDir); err == nil && rel != "." && filepath.IsLocal(rel) {
		stateDirectory = fmt.Sprintf("StateDirectory=%s\nStateDirectoryMode=0700\n", rel)
	}
	execStart := fmt.Sprintf("%s worker start --state-dir %s", o.Binary, stateDir)
	if o.Python != "" {
		execStart += " --python " + o.Python
	}
	return strings.NewReplacer(
		"{user}", o.User,
		"{binary}", o.Binary,
		"{state_dir}", stateDir,
		"{state_directory}", stateDirectory,
		"{exec_start}", execStart,
		"{stop_timeout}", o.StopTimeout,
	).Replace(unitTemplate)
}
