"""Bundle the flyke CLI binary into platform wheels."""

from __future__ import annotations

import os
from typing import Any

from hatchling.builders.hooks.plugin.interface import BuildHookInterface


class CLIBinaryHook(BuildHookInterface):
    PLUGIN_NAME = "flyke-cli-binary"

    def initialize(self, version: str, build_data: dict[str, Any]) -> None:
        binary = os.environ.get("FLYKE_CLI_BINARY")
        if self.target_name != "wheel" or version == "editable" or not binary:
            return
        platform = os.environ.get("FLYKE_WHEEL_PLATFORM")
        if not platform:
            raise ValueError("FLYKE_CLI_BINARY is set but FLYKE_WHEEL_PLATFORM is not")
        if not os.path.isfile(binary):
            raise FileNotFoundError(f"FLYKE_CLI_BINARY={binary} does not exist")
        build_data["shared_scripts"][os.path.abspath(binary)] = "flyke"
        build_data["pure_python"] = False
        # The binary is a static Go executable: it needs no particular Python or ABI.
        build_data["tag"] = f"py3-none-{platform}"
