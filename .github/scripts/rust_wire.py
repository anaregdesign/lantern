#!/usr/bin/env python3
"""Run native Rust wire coverage for the local Server's supported profile."""

import os
from pathlib import Path
import platform
import subprocess
import tempfile


# These root-provisioned cases have their own mandatory shared functional-validation/configured-source-integration owner.
ROOT_FIXTURES = (
    "scoped_changes::tests::real_public_scoped_wire",
    "security::tests::real_public_current_wire",
)


def command(system):
    if system not in ("Linux", "Darwin"):
        raise ValueError("unsupported native wire platform")
    result = ["cargo", "test", "--locked", "--all-features", "--", "--ignored", "--test-threads=1"]
    for name in ROOT_FIXTURES:
        result.extend(("--skip", name))
    return result


def run(system):
    wire = command(system)
    root = Path(__file__).resolve().parents[2]
    with tempfile.TemporaryDirectory(prefix="lantern-rust-wire-") as directory:
        provisioner = Path(directory).resolve() / "authority-provisioner"
        # The Server's configuration deadline starts before authority
        # provisioning. Compile once, before any fixture reserves its listeners.
        subprocess.run(
            ["go", "test", "-c", "-buildvcs=true", "-o", str(provisioner), "./server/internal/security"],
            cwd=root,
            env=dict(os.environ, GOWORK=str(root / "go.work")),
            check=True,
        )
        return subprocess.run(
            wire,
            cwd=root / "sdks/rust",
            env=dict(os.environ, LANTERN_NATIVE_FIXTURE_AUTHORITY_PROVISIONER=str(provisioner)),
            check=False,
        ).returncode


if __name__ == "__main__":
    raise SystemExit(run(platform.system()))
