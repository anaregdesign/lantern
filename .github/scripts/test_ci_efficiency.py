"""Guard the representative coverage and event boundaries of the CI reduction."""

import json
import os
import subprocess
import sys
import tempfile
import textwrap
from pathlib import Path
import re
import shlex
import tomllib
import unittest
from unittest.mock import patch


ROOT = Path(__file__).resolve().parents[2]


def workflow(name):
    return (ROOT / f".github/workflows/{name}.yml").read_text()


def job(text, name):
    return re.search(rf"(?ms)^  {name}:\n(.*?)(?=^  [\w-]+:\n|\Z)", text)[1]


class RepresentativeCoverageTest(unittest.TestCase):
    def test_controlled_fixture_clock_tests_have_separate_tagged_coverage(self):
        body = job(workflow("go"), "modules")
        parts = body.split("      - name: ")
        clock = next(part for part in parts
                     if part.startswith("Controlled membership publisher fixture clock contracts\n"))
        native = next(part for part in parts
                      if part.startswith("Controlled real-native provider input and lifecycle contracts\n"))
        condition = lambda part: re.search(r"(?m)^        if: (.*)$", part)[1]
        self.assertEqual(condition(clock), condition(native))
        self.assertIn("        working-directory: server\n", clock)
        command = shlex.split(re.search(r"(?m)^        run: (.*)$", clock)[1])
        self.assertEqual(command[:2], ["go", "test"])
        for flag in ("-race", "-shuffle=on", "-tags=lantern_test_time", "-count=1"):
            self.assertIn(flag, command)
        self.assertEqual([arg for arg in command if arg.startswith("./")],
                         ["./internal/membershippublisher"])
        pattern = command[command.index("-run") + 1]
        source = (ROOT / "server/internal/membershippublisher/controlled_clock_fixture_test.go").read_text()
        names = re.findall(r"(?m)^func (Test\w+)\(t \*testing.T\)", source)
        expected = {"TestControlledFixtureClockOwnsAdmissionPublicationAndObservations",
                    "TestControlledFixtureClockPreservesFiniteBudgetAndModes"}
        self.assertEqual(set(names), expected)
        self.assertEqual({name for name in names if re.search(pattern, name)}, expected)
        for excluded in ("TestControlledNativeProviderChild", "TestControlledNativeProviderProfileDescription",
                         "TestPublisherPartialDistributionExactResumeAndBudget"):
            self.assertIsNone(re.search(pattern, excluded))

    def test_root_release_checks_each_target_before_publish_and_archives_before_upload(self):
        recipe = (ROOT / ".goreleaser.yaml").read_text()
        before = recipe.split("before:\n", 1)[1].split("\nbuilds:\n", 1)[0]
        self.assertLess(before.index("go mod download"),
                        before.index("verify_root_release_binaries.py source"))
        builds = recipe.split("\nbuilds:\n", 1)[1].split("\narchives:\n", 1)[0]
        blocks = re.findall(r"(?ms)^  - id: ([\w-]+)\n(.*?)(?=^  - id:|\Z)", builds)
        self.assertEqual([name for name, _ in blocks], ["lantern-cli", "lantern"])
        expected = {"lantern-cli": {"linux", "darwin", "windows"},
                    "lantern": {"linux", "darwin"}}
        targets = set()
        for kind, block in blocks:
            operating_systems = re.search(r"(?m)^    goos:\n((?:      - [^\n]+\n)+)", block)[1]
            architectures = re.search(r"(?m)^    goarch:\n((?:      - [^\n]+\n)+)", block)[1]
            operating_systems = set(re.findall(r"- (\w+)", operating_systems))
            architectures = set(re.findall(r"- (\w+)", architectures))
            self.assertEqual(operating_systems, expected[kind])
            self.assertEqual(architectures, {"amd64", "arm64"})
            targets.update((kind, os_name, arch) for os_name in operating_systems for arch in architectures)
            hook = block.split("    hooks:\n", 1)[1]
            self.assertIn("      post:\n", hook)
            self.assertEqual(hook.count("verify_root_release_binaries.py binary"), 1)
            for argument in (f"--kind {kind}", '--binary "{{ .Path }}"',
                             '--goos "{{ .Os }}"', '--goarch "{{ .Arch }}"',
                             '--expected-head "{{ .FullCommit }}"', '--expected-tag "{{ .Tag }}"'):
                self.assertIn(argument, hook)
        self.assertEqual(len(targets), 10)
        self.assertEqual(recipe.count("-X github.com/anaregdesign/lantern/cli/cmd.version={{ .Tag }}"), 1)
        binaries = job(workflow("docker-publish"), "binaries")
        self.assertIn("needs: [verify, search-qualification]", binaries)
        self.assertIn("version: 'v2.19.0'", binaries)
        for fixed_input in ("GOENV: 'off'", "GOTOOLCHAIN: 'local'", "GOFLAGS: ''",
                            "GOWORK: ${{ github.workspace }}/go.work"):
            self.assertIn(fixed_input, binaries)
        self.assertIn("args: release --clean\n", binaries)
        self.assertNotIn("--skip=publish", binaries)
        guard = binaries.index("name: Verify release source and binary artifacts")
        self.assertLess(binaries.index("name: Run GoReleaser"), guard)
        self.assertLess(guard, binaries.index("name: Upload binary artifacts"))
        self.assertIn('verify_root_release_binaries.py complete', binaries)
        self.assertIn('--expected-head "$GITHUB_SHA" --expected-tag "$GITHUB_REF_NAME"', binaries)
        self.assertIn("name: root-release-integrity", binaries)
        self.assertIn("path: dist/release-integrity/", binaries)
        public_payload = binaries.split("name: Upload binary artifacts", 1)[1]
        self.assertNotIn("release-integrity", public_payload)
        self.assertIn("needs: [build, binaries]", job(workflow("docker-publish"), "release"))

    def test_publish_verification_keeps_all_modules_blocking_and_streams_json(self):
        body = job(workflow("_verify"), "verify")
        self.assertIn("    timeout-minutes: 15\n", body)
        self.assertIn("      fail-fast: false\n", body)
        self.assertNotIn("continue-on-error", body)
        lanes = re.findall(r"(?m)^          - group: ([\w-]+)\n            modules: '([^']+)'$", body)
        self.assertEqual({name for name, _ in lanes}, {"nonserver", "server"})
        selected = {name: modules.split() for name, modules in lanes}
        self.assertEqual(selected["server"], ["server"])
        self.assertEqual([module for _, modules in lanes for module in modules.split()],
                         [".", "core", "mcp", "pb", "sdks/go", "server"])
        self.assertIn("uses: ./.github/workflows/current-source-release.yml",
                      job(workflow("_verify"), "configured-source-integration"))
        for caller in ("docker-publish", "mcp-publish"):
            self.assertIn("uses: ./.github/workflows/_verify.yml", job(workflow(caller), "verify"))
        selected_step = body.split("      - name: Vet / build / test (selected modules)\n", 1)[1]
        script = textwrap.dedent(re.search(
            r"(?m)^        run: \|\n((?:          [^\n]*\n|\n)+)", selected_step,
        )[1])
        commands = [["vet", "./..."], ["build", "-v", "./..."],
                    ["test", "-race", "-shuffle=on", "-json", "./..."]]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            for module in [".", "core", "mcp", "pb", "sdks/go", "server"]:
                (root / module).mkdir(parents=True, exist_ok=True)
            stub = root / "go"
            stub.write_text(f"#!{sys.executable}\n" + r"""
import json, os, sys
from pathlib import Path
root = Path(os.environ['FIXTURE_ROOT'])
module = str(Path.cwd().relative_to(root))
args = sys.argv[1:]
with (root / 'calls.jsonl').open('a') as output:
    output.write(json.dumps([module, args]) + '\n')
if args[0] == 'test':
    print(json.dumps({'Action': 'output', 'Package': module, 'Output': 'streamed fixture\n'}), flush=True)
sys.exit(23 if f'{module}:{args[0]}' == os.environ['FAILURE'] else 0)
""")
            stub.chmod(0o755)
            def run(name, failure=""):
                calls = root / "calls.jsonl"
                calls.unlink(missing_ok=True)
                result = subprocess.run(["bash", "--noprofile", "--norc", "-e", "-c", script],
                                        cwd=root, capture_output=True, text=True, timeout=10,
                                        env=os.environ | {"PATH": f"{root}:{os.environ['PATH']}",
                                                          "FIXTURE_ROOT": str(root), "FAILURE": failure,
                                                          "MODULES": " ".join(selected[name])})
                return result, [json.loads(line) for line in calls.read_text().splitlines()]
            for name, modules in selected.items():
                with self.subTest(group=name, outcome="success"):
                    result, calls = run(name)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(calls, [[module, command] for module in modules for command in commands])
                    events = [json.loads(line) for line in result.stdout.splitlines() if line.startswith("{")]
                    self.assertEqual([event["Package"] for event in events], modules)
            for index, phase in enumerate(("vet", "build", "test")):
                with self.subTest(phase=phase):
                    result, calls = run("nonserver", f".:{phase}")
                    self.assertEqual(result.returncode, 23, result.stderr)
                    self.assertEqual(calls, [[".", command] for command in commands[:index + 1]])
                    if phase == "test":
                        self.assertIn('"Output": "streamed fixture\\n"', result.stdout)
                    other, calls = run("server")
                    self.assertEqual(other.returncode, 0, other.stderr)
                    self.assertEqual(calls, [["server", command] for command in commands])

    def test_go_sdk_release_requires_source_and_one_isolated_quality_path(self):
        text = workflow("sdks-go-publish")
        self.assertEqual(re.findall(r"(?m)^  ([\w-]+):$", text.split("jobs:\n", 1)[1]),
                         ["verify", "standalone", "release"])
        self.assertIn("uses: ./.github/workflows/current-source-release.yml", job(text, "verify"))
        self.assertNotIn("uses: ./.github/workflows/_verify.yml", text)
        standalone = job(text, "standalone")
        self.assertIn("    needs: verify\n", standalone)
        self.assertIn("    timeout-minutes: 20\n", standalone)
        self.assertIn("    runs-on: ubuntu-latest\n", standalone)
        self.assertIn("      CGO_ENABLED: '1'\n", standalone)
        self.assertEqual(standalone.count('run: python3 .github/scripts/verify_go_sdk_release.py --tag "$TAG"'), 1)
        self.assertNotIn("go test ", standalone)
        self.assertIn("    needs: [verify, standalone]\n", job(text, "release"))
        for name in ("verify", "standalone", "release"):
            self.assertNotRegex(job(text, name), r"(?m)^    if:")
        self.assertNotIn("continue-on-error", text)

    def test_receipt_ha_pins_its_exporter_and_retains_environment_isolation(self):
        body = job(workflow("dart-sdk"), "offline-test")
        self.assertIn('go test -c -buildvcs=true -o "$RUNNER_TEMP/lantern-offline-authority-provisioner"', body)
        self.assertIn('LANTERN_DART_RECEIPT_HA_PROVISIONER="$RUNNER_TEMP/lantern-offline-authority-provisioner"', body)
        source = (ROOT / "sdks/dart/offline/test/real_wire_test.dart").read_text()
        self.assertIn("'-authority-provisioner',\n      _authorityProvisioner,", source)
        self.assertIn("includeParentEnvironment: false", source)

    def test_windows_exercises_rust_tls_without_starting_a_local_database(self):
        import windows_native
        self.assertIn("transport::tests::native_health_tls_checks_server_root_and_client_identity", windows_native.RUST_TESTS)
        self.assertNotIn("actions/setup-go", job(workflow("go"), "rust-windows"))

    def test_receipt_startup_uses_the_dedicated_typed_report(self):
        script = ROOT / "testbed/scripts/native_receipt_fixture.sh"
        dart_script = ROOT / "testbed/scripts/dart_receipt_fixture.sh"
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fixture = root / "fixture"
            fixture.write_text("""#!/bin/sh
case " $* " in *" -failure-report-fd3 "*) ;; *) exit 2 ;; esac
while [ "$#" -gt 0 ] && [ "$1" != "-authority-provisioner" ]; do shift; done
[ "$#" -eq 2 ] && [ "$2" = "$EXPECTED_PROVISIONER" ] || exit 2
echo 'authfixture_readiness:private-token-key-body' >&2
echo 'authfixture_failure:readiness' >&3
echo 'authfixture_readiness:{"reason":"child_exit","child_exit_code":23,"http_status":0,"observation":{"status":"not_observed"}}' >&3
exit 1
""")
            fixture.chmod(0o700)
            provisioner = str(root / "prebuilt authority provisioner")
            result = subprocess.run(["bash", str(dart_script), "start", "unused",
                                     str(root / "state"), "1234", "4321", str(fixture), provisioner],
                                    env={**os.environ, "EXPECTED_PROVISIONER": provisioner}, capture_output=True,
                                    text=True, timeout=15)
            self.assertEqual(result.returncode, 1)
            self.assertIn("authfixture_failure:readiness", result.stderr)
            self.assertIn('"child_exit_code":23', result.stderr)
            self.assertIn('"status":"not_observed"', result.stderr)
            self.assertNotIn("private-token-key-body", result.stderr)
            self.assertIn("private-token-key-body", (root / "state/supervisor.log").read_text())
            self.assertFalse((root / "state/supervisor.pid").exists())
            self.assertFalse((root / "state/failure-report").exists())
            for label, payload in (
                ("oversize", b"authfixture_failure:readiness\nauthfixture_readiness:" +
                 b'{"private":"' + b"x" * 16384 + b'"}\n'),
                ("incomplete", b"authfixture_failure:readiness\nauthfixture_readiness:{"),
                ("extra", b"authfixture_failure:readiness\nauthfixture_readiness:{}\nprivate body\n"),
            ):
                with self.subTest(label=label):
                    packet = root / "input"
                    packet.write_bytes(payload)
                    fixture.write_text("#!/bin/sh\ncat \"$REPORT_INPUT\" >&3\nexit 1\n")
                    result = subprocess.run(["bash", str(script), "start", "unused", str(fixture),
                                             str(root / label), "1234"], env={**os.environ, "REPORT_INPUT": str(packet)},
                                            capture_output=True, text=True, timeout=15)
                    self.assertEqual(result.returncode, 1)
                    self.assertIn("authfixture_diagnostics:unavailable", result.stderr)
                    self.assertNotIn("authfixture_readiness:", result.stderr)
                    self.assertNotIn("private body", result.stderr)
                    self.assertFalse((root / label / "supervisor.pid").exists())


    def test_rust_source_and_release_cover_msrv_and_every_native_platform(self):
        manifest = tomllib.loads((ROOT / "sdks/rust/Cargo.toml").read_text())
        floor = manifest["package"]["rust-version"] + ".0"
        expected = {
            ("ubuntu-latest", floor), ("ubuntu-latest", "stable"),
            ("macos-latest", "stable"), ("windows-latest", "stable"),
        }
        for name, key in [("rust-sdk", "test"), ("rust-release", "conformance")]:
            with self.subTest(workflow=name):
                body = job(workflow(name), key)
                matrix = body.split("      matrix:\n", 1)[1].split("    steps:\n", 1)[0]
                if name == "rust-sdk":
                    full, native, linux = [json.loads(value) for value in re.findall(r"'(\[.*?\])'", matrix)]
                    default_rust = re.search(r"(?m)^        rust: \[(\w+)\]$", matrix)[1]
                    include = re.findall(r"- \{os: ([\w-]+), rust: '?([\w.]+)'?\}", matrix)
                    self.assertEqual(include, [("ubuntu-latest", floor)])
                    self.assertEqual(default_rust, "stable")
                    for group, selected in (
                        (full, expected),
                        (native, expected - {("windows-latest", "stable")}),
                        (linux, {("ubuntu-latest", "stable"), ("ubuntu-latest", floor)}),
                    ):
                        lanes = [(os_name, default_rust) for os_name in group] + include
                        self.assertEqual(set(lanes), selected)
                        self.assertEqual(len(lanes), len(selected))
                    expression = " ".join(matrix.split("${{", 1)[1].split("}}", 1)[0].split())
                    self.assertRegex(expression, r"^fromJSON\(github\.event_name == 'workflow_dispatch' && '\[.*?\]' \|\| "
                                     r"needs\.scope\.outputs\.rust_macos_required != 'false' && '\[.*?\]' \|\| '\[.*?\]'\)$")
                    self.assertIn("  workflow_dispatch:", workflow(name))
                    import validation_scope
                    paths = {"tests/integration/auth_test.go": "M"}
                    impact = validation_scope.hosted(validation_scope.affected(paths), paths)
                    self.assertTrue(impact["rust_required"])
                    self.assertTrue(impact["rust_macos_required"])
                    self.assertIn("if: ${{ !inputs.native_time_diagnostic && needs.scope.outputs.rust_required == 'true' }}", body)
                    self.assertNotRegex(matrix, r"(?m)^        exclude:")
                else:
                    lanes = re.findall(r"- \{os: ([\w-]+), rust: '?([\w.]+)'?\}", matrix)
                    self.assertEqual(set(lanes), expected)
                    self.assertEqual(len(lanes), len(expected))
                    self.assertNotRegex(matrix, r"(?m)^        (os|rust|exclude):")
                self.assertIn("fail-fast: false", body)
                self.assertNotIn("continue-on-error", body)
                for command in ("cargo xtask codegen", "cargo fmt --all -- --check",
                                "cargo clippy --workspace --locked --all-targets --all-features -- -D warnings",
                                "cargo test --locked --no-default-features smoke::native_tls_roots_are_available_by_default",
                                "cargo test --locked --all-features",
                                "cargo doc --locked --no-deps --all-features"):
                    self.assertIn(command, body)
                # Rust clients run on each OS. Production Server wire tests run on Linux.
                wire = next(step for step in body.split("      - ")
                            if "../../.github/scripts/rust_wire.py" in step)
                self.assertIn("if: matrix.rust == 'stable'", wire)
                self.assertIn("matrix.os == 'ubuntu-latest'", wire)
                for step in body.split("      - "):
                    if re.search(r"actions/setup-go|\bgo (test|build)\b|configured_time_input\.py", step):
                        self.assertIn("if: matrix.rust == 'stable' && matrix.os == 'ubuntu-latest'", step)
        sdk = workflow("rust-sdk")
        selector = job(workflow("validation-scope"), "select")
        self.assertIn("rust_macos_required: ${{ steps.scope.outputs.rust_macos_required }}", selector)
        self.assertIn("value: ${{ jobs.select.outputs.rust_macos_required }}", workflow("validation-scope"))
        diagnostic = job(sdk, "native-time-diagnostic")
        self.assertIn("if: github.event_name == 'workflow_dispatch' && inputs.native_time_diagnostic", diagnostic)
        self.assertIn("runs-on: macos-latest", diagnostic)
        aggregate = job(sdk, "selection-failure")
        self.assertIn("needs: [scope, test]", aggregate)
        self.assertIn("always() && (needs.scope.result != 'success'", aggregate)
        self.assertIn("((needs.scope.outputs.rust_required == 'true' && !inputs.native_time_diagnostic) && needs.test.result != 'success')", aggregate)
        self.assertIn("(!(needs.scope.outputs.rust_required == 'true' && !inputs.native_time_diagnostic) && needs.test.result != 'skipped')", aggregate)
        self.assertIn("exit 1", aggregate)
        self.assertNotIn("continue-on-error", aggregate)
        release = workflow("rust-release")
        self.assertIn("needs: [tag, conformance, configured-source-integration]", job(release, "preflight"))
        self.assertIn("--proof-kind configured-source-integration", job(release, "preflight"))
        self.assertIn("needs: [tag, verify-published]", job(release, "release"))
        self.assertIn('go build -o "sdks/rust/target/lantern-authfixture"', job(release, "conformance"))
        self.assertIn("../../.github/scripts/rust_wire.py", job(release, "conformance"))
        self.assertNotIn("go test ./tests/integration", job(release, "conformance"))
        self.assertNotIn("--include-scoped", workflow("current-sdk4"))
        go = workflow("go")
        self.assertIn("rust-windows]", job(go, "build"))
        self.assertIn("WINDOWS_RESULT: ${{ needs.rust-windows.result }}", job(go, "build"))
        self.assertIn("windows_native.py", job(go, "rust-windows"))
        self.assertIn("windows_required", job(go, "rust-windows"))

    def test_retained_app_wire_rejects_missing_skipped_and_incomplete_execution(self):
        body = job(workflow("dart-sdk"), "offline-sqlite")
        step = next(part for part in body.split("      - name: ")
                    if part.startswith("Test app data permissions"))
        self.assertIn('LANTERN_CURRENT_PUBLIC_GATE: "1"', step)
        self.assertIn("go test -json -tags=lantern_test_time", step)
        source = textwrap.dedent(step.split("<<'PYAPP'\n", 1)[1].split("\n          PYAPP", 1)[0])
        names = ("TestAuth_FlutterDataDemoRealConnect", "TestAuth_DartOfflineScopedChangesRealConnect")
        package = "github.com/anaregdesign/lantern/tests/integration"
        complete = [{"Package": package, "Test": name, "Action": action}
                    for name in names for action in ("run", "pass")]
        complete.append({"Package": package, "Action": "pass"})
        variants = [[], complete[:-1], complete + [complete[1]],
                    [event for event in complete if event.get("Test") != names[1]],
                    [{**event, "Action": "skip"} if event.get("Test") == names[0]
                     and event["Action"] == "pass" else event for event in complete]]
        with tempfile.TemporaryDirectory() as directory:
            events = Path(directory) / "events.jsonl"
            def verify(records):
                events.write_text("".join(json.dumps(event) + "\n" for event in records))
                with patch.object(sys, "argv", ["app-wire-events", str(events)]):
                    exec(compile(source, "<app-wire-events>", "exec"), {})
            verify(complete)
            for records in variants:
                with self.subTest(records=records), self.assertRaises(SystemExit):
                    verify(records)
        self.assertIn('"tests/integration/auth_authority_helpers_test.go": WIRE',
                      (ROOT / "sdks/dart/scripts/ci_scope.py").read_text())
        self.assertNotIn("TestAuth_OIDCNodeScopedChangesFacadeRealConnect", workflow("node-sdk"))
        self.assertNotIn("TestAuth_OIDCRustScopedChangesFacadeRealConnect", workflow("rust-sdk"))

    def test_comparison_probe_is_manual_and_retains_both_candidates(self):
        text = workflow("dart-transport-probe")
        events = text.split("on:\n", 1)[1].split("concurrency:\n", 1)[0]
        self.assertEqual(events.strip(), "workflow_dispatch:")
        self.assertIn("transport: [connect, grpc]", job(text, "ios"))
        self.assertIn("Regenerate and check drift", job(text, "dart"))
        production = workflow("dart-sdk")
        for key in ("test", "offline-test", "offline-sqlite", "android", "ios"):
            self.assertIn(key, job(production, "gate"))
        for key in ("android", "ios"):
            self.assertIn(f"needs.changes.outputs.{key} == 'true'", job(production, key))
        ios = job(production, "ios")
        self.assertIn("flutter pub get --enforce-lockfile", ios)
        checks = ios.split("- name: Check iOS-only example changes", 1)[1].split("- name:", 1)[0]
        self.assertIn("if: needs.changes.outputs.android == 'false'", checks)
        self.assertIn("flutter analyze --no-pub", checks)
        self.assertIn("flutter test --no-pub test/ios_smoke_ci_test.dart", checks)

    def test_cancellation_is_limited_to_superseded_prs(self):
        for name in ("rust-sdk", "node-sdk", "admin", "dart-sdk"):
            with self.subTest(workflow=name):
                text = workflow(name)
                group = next(line for line in text.splitlines() if line.startswith("  group:"))
                self.assertEqual(group, "  group: ${{ github.workflow }}-${{ github.event.pull_request.number || github.run_id }}")
                self.assertIn("  cancel-in-progress: ${{ github.event_name == 'pull_request' }}", text)
        # A Node tag must still qualify both runtimes and source before publishing.
        self.assertIn("needs: [test, configured-source-integration]", job(workflow("node-sdk"), "publish"))


if __name__ == "__main__":
    unittest.main()
