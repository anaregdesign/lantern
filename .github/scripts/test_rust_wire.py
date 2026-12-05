"""Keep the seven local-authority cases mandatory on supported native hosts."""

from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch

import rust_wire


class RustWireTest(unittest.TestCase):
    def test_platform_mapping_preserves_compilation_and_supported_oidc_execution(self):
        for system in ("Linux", "Darwin"):
            command = rust_wire.command(system)
            self.assertEqual(command[:8], ["cargo", "test", "--locked", "--all-features", "--", "--ignored", "--test-threads=1", "--skip"])
            skipped = [command[index + 1] for index, part in enumerate(command) if part == "--skip"]
            self.assertEqual(skipped, list(rust_wire.ROOT_FIXTURES))
            self.assertNotIn("transport::tests::real_wire_off_mtls_requires_client_identity", skipped)
        with self.assertRaises(ValueError):
            rust_wire.command("Windows")

    def test_wire_receives_a_fresh_prebuilt_authority_provisioner(self):
        provisioner_key = "LANTERN_NATIVE_FIXTURE_AUTHORITY_PROVISIONER"
        calls = []

        def execute(command, *, cwd, env, check):
            calls.append(command)
            if command[0] == "go":
                self.assertEqual(command[:5], ["go", "test", "-c", "-buildvcs=true", "-o"])
                self.assertEqual(command[6:], ["./server/internal/security"])
                self.assertEqual(env["GOWORK"], str(cwd / "go.work"))
                self.assertTrue(check)
                Path(command[5]).touch()
                return subprocess.CompletedProcess(command, 0)

            provisioner = Path(env[provisioner_key])
            self.assertEqual(calls, [calls[0], rust_wire.command("Linux")])
            self.assertEqual(provisioner, Path(calls[0][5]))
            self.assertTrue(provisioner.is_absolute() and provisioner.is_file())
            self.assertEqual(cwd, Path(rust_wire.__file__).resolve().parents[2] / "sdks/rust")
            self.assertFalse(check)
            return subprocess.CompletedProcess(command, 7)

        with patch.dict(rust_wire.os.environ, {provisioner_key: "/external/provisioner"}), \
                patch.object(rust_wire.subprocess, "run", side_effect=execute):
            self.assertEqual(rust_wire.run("Linux"), 7)
        self.assertFalse(Path(calls[0][5]).exists())

    def test_provisioner_compile_failure_stops_before_wire_suite(self):
        compile_error = subprocess.CalledProcessError(1, ["go", "test"])
        with patch.object(rust_wire.subprocess, "run", side_effect=compile_error) as execute:
            with self.assertRaises(subprocess.CalledProcessError):
                rust_wire.run("Darwin")
        execute.assert_called_once()


if __name__ == "__main__":
    unittest.main()
