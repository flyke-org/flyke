"""The SDK wheel ships the flyke CLI binary only when one is given (hatch_build.py)."""

import os
import shutil
import subprocess
import sys
import zipfile
from pathlib import Path

import pytest

SDK = Path(__file__).resolve().parents[1]

pytestmark = pytest.mark.skipif(shutil.which("uv") is None, reason="needs uv to build")


def _build(tmp_path: Path, **env: str) -> zipfile.ZipFile:
    out = tmp_path / "out"
    subprocess.run(
        ["uv", "build", "--quiet", "--wheel", "--out-dir", str(out), str(SDK)],
        check=True,
        env={**os.environ, **env},
    )
    [whl] = out.glob("*.whl")
    return zipfile.ZipFile(whl)


def test_default_wheel_is_pure_python(tmp_path, monkeypatch):
    monkeypatch.delenv("FLYKE_CLI_BINARY", raising=False)
    whl = _build(tmp_path)
    assert whl.filename.endswith("-py3-none-any.whl")
    assert not [n for n in whl.namelist() if ".data/scripts/" in n]


def test_platform_wheel_ships_the_binary(tmp_path):
    binary = tmp_path / "flyke-bin"
    binary.write_bytes(b"\x7fELF fake binary")
    whl = _build(
        tmp_path,
        FLYKE_CLI_BINARY=str(binary),
        FLYKE_WHEEL_PLATFORM="manylinux_2_17_x86_64.manylinux2014_x86_64",
    )
    assert whl.filename.endswith("-py3-none-manylinux_2_17_x86_64.manylinux2014_x86_64.whl")
    [script] = [n for n in whl.namelist() if ".data/scripts/" in n]
    assert script.endswith("/flyke")
    assert whl.read(script) == binary.read_bytes()
    [wheel_meta] = [n for n in whl.namelist() if n.endswith(".dist-info/WHEEL")]
    assert "Root-Is-Purelib: false" in whl.read(wheel_meta).decode()


@pytest.mark.skipif(sys.platform == "win32", reason="POSIX only")
def test_binary_without_platform_is_an_error(tmp_path):
    binary = tmp_path / "flyke-bin"
    binary.write_bytes(b"x")
    with pytest.raises(subprocess.CalledProcessError):
        _build(tmp_path, FLYKE_CLI_BINARY=str(binary), FLYKE_WHEEL_PLATFORM="")
