import sys

from flyke_worker.cli import main


def _unit(capsys, *args: str) -> dict[str, list[str]]:
    assert main(["systemd-unit", *args]) == 0
    keys: dict[str, list[str]] = {}
    for line in capsys.readouterr().out.splitlines():
        if line and not line.startswith(("#", "[")):
            k, _, v = line.partition("=")
            keys.setdefault(k, []).append(v)
    return keys


def test_systemd_unit_runs_start_with_this_interpreter(capsys):
    unit = _unit(capsys)
    assert unit["ExecStart"] == [
        f"{sys.executable} -m flyke_worker --state-dir /var/lib/flyke-worker start"
    ]
    assert unit["User"] == ["flyke"]
    assert unit["StateDirectory"] == ["flyke-worker"]
    assert unit["WantedBy"] == ["multi-user.target"]
    assert unit["RestartPreventExitStatus"] == ["2 3"]


def test_systemd_unit_state_dir_outside_var_lib(capsys):
    unit = _unit(capsys, "--user", "ci", "--state-dir", "/srv/flyke")
    assert unit["User"] == ["ci"]
    assert unit["ExecStart"][0].endswith("--state-dir /srv/flyke start")
    assert "StateDirectory" not in unit
