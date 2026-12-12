"""The Dart workflow's package and native-platform selection contract."""

import ast
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import ci_scope


def release_condition(job):
    workflow = Path(__file__).resolve().parents[3] / '.github/workflows/dart-sdk.yml'
    body = re.search(
        rf'(?ms)^  {re.escape(job)}:\n(.*?)(?=^  [\w-]+:\n|\Z)',
        workflow.read_text(),
    ).group(1).splitlines()
    index = next(i for i, line in enumerate(body) if line.startswith('    if:'))
    expression = body[index].partition(':')[2].strip()
    if expression in ('>-', '|'):
        parts = []
        for line in body[index + 1:]:
            if not line.startswith('      '):
                break
            parts.append(line.strip())
        expression = ' '.join(parts)
    return expression.removeprefix('${{').removesuffix('}}').strip()


def release_job_runs(expression, context, *, canceled=False):
    # GitHub's implicit success() includes skipped indirect ancestors. Model
    # the actual release chain: evidence-only skipped -> Gate succeeded.
    if not re.search(r'\b(?:success|failure|always|cancelled)\(', expression):
        return False
    expression = re.sub(r'needs\.([\w-]+)', r"needs['\1']", expression)
    expression = re.sub(r'!(?!=)', 'not ', expression)
    parsed = ast.parse(expression.replace('&&', ' and ').replace('||', ' or '), mode='eval')

    def value(node):
        if isinstance(node, ast.Constant):
            return node.value
        if isinstance(node, ast.Name):
            return context[node.id]
        if isinstance(node, ast.Attribute):
            return value(node.value)[node.attr]
        if isinstance(node, ast.Subscript):
            return value(node.value)[value(node.slice)]
        if isinstance(node, ast.BoolOp) and isinstance(node.op, ast.And):
            return all(value(item) for item in node.values)
        if isinstance(node, ast.BoolOp) and isinstance(node.op, ast.Or):
            return any(value(item) for item in node.values)
        if isinstance(node, ast.UnaryOp) and isinstance(node.op, ast.Not):
            return not value(node.operand)
        if isinstance(node, ast.Compare) and len(node.ops) == 1 and isinstance(node.ops[0], ast.Eq):
            return value(node.left) == value(node.comparators[0])
        if isinstance(node, ast.Compare) and len(node.ops) == 1 and isinstance(node.ops[0], ast.NotEq):
            return value(node.left) != value(node.comparators[0])
        if isinstance(node, ast.Call) and isinstance(node.func, ast.Name):
            if node.func.id == 'cancelled' and not node.args:
                return canceled
            if node.func.id == 'startsWith' and len(node.args) == 2:
                return value(node.args[0]).startswith(value(node.args[1]))
        raise AssertionError(f'unsupported release expression: {ast.dump(node)}')

    return value(parsed.body)


class ResourceProfileTest(unittest.TestCase):
    def test_only_exact_package_publication_pushes_measure_resources(self):
        parent = "refs/tags/sdks/dart/v0.5.0"
        child = "refs/tags/sdks/dart/offline/v0.6.0"
        for event in ("push", "pull_request", "workflow_dispatch", "schedule", ""):
            for ref in (parent, child, "refs/heads/main", parent + "-extra", ""):
                with self.subTest(event=event, ref=ref):
                    expected = {parent: "parent-contracts", child: "full"}.get(ref) if event == "push" else None
                    self.assertEqual(ci_scope.resource_profile(event, ref), expected or "unit-contracts")

    def test_both_resource_jobs_consume_classified_profile(self):
        workflow = (Path(__file__).resolve().parents[3] / '.github/workflows/dart-sdk.yml').read_text()
        self.assertIn('resource_profile: ${{ steps.scope.outputs.resource_profile }}', workflow)
        self.assertEqual(workflow.count('RESOURCE_PROFILE: ${{ needs.changes.outputs.resource_profile }}'), 2)
        self.assertEqual(workflow.count('dart run tool/performance_probe.dart --profile "$RESOURCE_PROFILE"'), 2)
        self.assertEqual(workflow.count("if: needs.changes.outputs.resource_profile == 'full' || needs.changes.outputs.resource_profile == 'parent-contracts'"), 4)
        diagnostic = workflow.split('  sqlite-diagnostic:', 1)[1].split('  offline-sqlite:', 1)[0]
        self.assertNotIn('--profile', diagnostic)


class ReleaseConditionsTest(unittest.TestCase):
    def test_preflight_survives_skipped_ancestor_and_requires_qualified_push(self):
        for job, prefix, other in (
            ('release-preflight', 'refs/tags/sdks/dart/v', 'refs/tags/sdks/dart/offline/v'),
            ('offline-release-preflight', 'refs/tags/sdks/dart/offline/v', 'refs/tags/sdks/dart/v'),
        ):
            expression = release_condition(job)
            for result, event, ref, canceled, expected in (
                ('success', 'push', prefix + '0.4.1', False, True),
                ('failure', 'push', prefix + '0.4.1', False, False),
                ('cancelled', 'push', prefix + '0.4.1', False, False),
                ('skipped', 'push', prefix + '0.4.1', False, False),
                ('success', 'push', prefix + '0.4.1', True, False),
                ('success', 'workflow_dispatch', prefix + '0.4.1', False, False),
                ('success', 'pull_request', prefix + '0.4.1', False, False),
                ('success', 'push', 'refs/heads/main', False, False),
                ('success', 'push', other + '0.4.1', False, False),
            ):
                with self.subTest(job=job, result=result, event=event, ref=ref, canceled=canceled):
                    context = {'needs': {'configured-source-integration': {'result': 'success'}, 'gate': {'result': result},
                                        'offline-hosted': {'result': 'success', 'outputs': {'qualified': 'true'}}},
                               'github': {'event_name': event, 'ref': ref}}
                    self.assertEqual(release_job_runs(expression, context, canceled=canceled), expected)

    def test_parent_and_offline_release_refuse_failed_or_missing_source_integration(self):
        for job, tag in (("release-preflight", "sdks/dart/v0.5.0"),
                         ("offline-release-preflight", "sdks/dart/offline/v0.6.0")):
            for source_result in ("failure", "cancelled", "skipped", ""):
                context = {"needs": {"gate": {"result": "success"},
                                     "configured-source-integration": {"result": source_result},
                                     "offline-hosted": {"result": "success", "outputs": {"qualified": "true"}}},
                           "github": {"event_name": "push", "ref": "refs/tags/" + tag}}
                self.assertFalse(release_job_runs(release_condition(job), context))

    def test_hosted_qualification_waits_for_parent_equality_and_survives_expected_skips(self):
        expression = release_condition('offline-hosted')
        parent = 'refs/tags/sdks/dart/v0.5.0'
        for event, ref, verification, expected in (
            ('push', parent, 'success', True),
            ('push', parent, 'failure', False),
            ('push', parent, 'cancelled', False),
            ('push', parent, 'skipped', False),
            ('push', 'refs/tags/sdks/dart/offline/v0.6.0', 'skipped', True),
            ('push', 'refs/heads/main', 'skipped', True),
            ('pull_request', 'refs/pull/1/merge', 'skipped', True),
            ('workflow_dispatch', parent, 'skipped', True),
            ('workflow_dispatch', 'refs/tags/sdks/dart/offline/v0.6.0', 'skipped', True),
            ('workflow_dispatch', 'refs/heads/main', 'skipped', True),
        ):
            for gate, full, canceled in (('success', 'true', False), ('failure', 'true', False),
                                         ('skipped', 'true', False), ('success', 'false', False),
                                         ('success', 'true', True)):
                with self.subTest(event=event, ref=ref, verification=verification, gate=gate, full=full):
                    context = {'github': {'event_name': event, 'ref': ref}, 'needs': {
                        'gate': {'result': gate}, 'changes': {'outputs': {'full': full, 'offline': 'true'}},
                        'verify-published': {'result': verification}}}
                    self.assertEqual(release_job_runs(expression, context, canceled=canceled),
                                     expected and gate == 'success' and full == 'true' and not canceled)

    def test_offline_preflight_never_accepts_pending_failed_or_skipped_hosted_proof(self):
        expression = release_condition('offline-release-preflight')
        for result, qualified in (('failure', 'true'), ('cancelled', 'true'),
                                  ('skipped', 'true'), ('success', 'false'), ('success', None)):
            with self.subTest(result=result, qualified=qualified):
                context = {'github': {'event_name': 'push', 'ref': 'refs/tags/sdks/dart/offline/v0.6.0'},
                           'needs': {'configured-source-integration': {'result': 'success'}, 'gate': {'result': 'success'}, 'offline-hosted': {
                               'result': result, 'outputs': {'qualified': qualified}}}}
                self.assertFalse(release_job_runs(expression, context))

    def test_published_verification_rejects_failed_publish_and_unexpected_skips(self):
        for job, preflight, publish in (
            ('verify-published', 'release-preflight', 'publish'),
            ('verify-offline-published', 'offline-release-preflight', 'publish-offline'),
        ):
            for result, required, expected in (
                ('success', 'true', True), ('skipped', 'false', True),
                ('skipped', 'true', False), ('failure', 'false', False),
                ('cancelled', 'true', False), ('skipped', None, False),
            ):
                with self.subTest(job=job, result=result, required=required):
                    context = {'needs': {preflight: {'result': 'success', 'outputs': {'publish_required': required}},
                                         publish: {'result': result}}}
                    self.assertEqual(release_job_runs(release_condition(job), context), expected)

    def test_publish_survives_skipped_ancestor_and_requires_verified_artifact(self):
        for job, preflight in (
            ('publish', 'release-preflight'),
            ('publish-offline', 'offline-release-preflight'),
        ):
            expression = release_condition(job)
            for result, required, canceled, expected in (
                ('success', 'true', False, True),
                ('failure', 'true', False, False),
                ('cancelled', 'true', False, False),
                ('skipped', 'true', False, False),
                ('success', 'true', True, False),
                ('success', 'false', False, False),
                ('success', None, False, False),
            ):
                with self.subTest(job=job, result=result, required=required, canceled=canceled):
                    context = {'needs': {preflight: {
                        'result': result, 'outputs': {'publish_required': required}}}}
                    self.assertEqual(release_job_runs(expression, context, canceled=canceled), expected)


class ScopeTest(unittest.TestCase):
    def test_native_jobs_follow_platform_local_and_shared_inputs(self):
        android = "sdks/dart/example/android/app/build.gradle.kts"
        ios = "sdks/dart/example/ios/Runner/Info.plist"
        smoke = "sdks/dart/example/integration_test/mobile_smoke_test.dart"
        for paths, expected in (
            ([android], {"android"}),
            ([ios], {"ios"}),
            ([android, ios], ci_scope.MOBILE),
            ([android, "sdks/dart/example/tool/ios_smoke_ci.sh"], ci_scope.MOBILE),
            (["sdks/dart/example/tool/ios_smoke_attach.py"], {"ios"}),
            ([ios, smoke], ci_scope.MOBILE),
            ([android, "sdks/dart/example/lib/main.dart"], ci_scope.MOBILE | {"sqlite", "full"}),
            ([ios, "proto/graph/v1/service.proto"], ci_scope.JOBS),
            ([android, ".github/workflows/unmapped.yml"], ci_scope.JOBS),
        ):
            with self.subTest(paths=paths):
                changes = dict.fromkeys(paths, "M")
                impact = ci_scope.validation_scope.affected(changes)
                self.assertEqual(ci_scope.selected_jobs(changes, impact, pull_request=True)[0], expected)

    def test_core_storage_pr_keeps_dart_wire_and_defers_only_sqlite(self):
        core = "core/graphcache/edge_causal.go"
        fixture = "tests/integration/peer_pump_test.go"
        native = "server/replication/snapshot_stage.go"
        for changes, pr, main in (
            ({core: "A"}, {"parent", "offline"}, ci_scope.WIRE),
            ({core: "M", "core/graphstore/edge.go": "D"}, {"parent", "offline"}, ci_scope.WIRE),
            ({core: "M", fixture: "M"}, ci_scope.WIRE, ci_scope.WIRE),
            ({core: "M", native: "M"}, ci_scope.WIRE, ci_scope.WIRE),
            ({core: "M", "tests/integration/unmapped_test.go": "M"}, ci_scope.JOBS, ci_scope.JOBS),
            ({core: "M", "sdks/dart/offline_sqlite/lib/store.dart": "M"},
             ci_scope.WIRE | ci_scope.MOBILE | {"full"}, ci_scope.WIRE | ci_scope.MOBILE | {"full"}),
        ):
            with self.subTest(changes=changes):
                impact = ci_scope.validation_scope.affected(changes)
                self.assertEqual(ci_scope.selected_jobs(changes, impact, pull_request=True)[0], pr)
                self.assertEqual(ci_scope.selected_jobs(changes, impact)[0], main)

    def test_snapshot_go_fixtures_keep_wire_jobs_without_emulators(self):
        changes = dict.fromkeys((
            "core/graphcache/storage_compare.go",
            "server/internal/dataruntime/tarp_snapshot.go",
            "server/replication/snapshot_stage.go",
            "tests/integration/client_test.go",
            "tests/integration/helpers_test.go",
            "tests/integration/peer_pump_test.go",
            "tests/integration/peer_security_gate_test.go",
            "tests/integration/receipt_gate_test.go",
        ), "M")
        impact = ci_scope.validation_scope.affected(changes)
        self.assertEqual(ci_scope.selected_jobs(changes, impact, pull_request=True)[0], ci_scope.WIRE)
        self.assertEqual(ci_scope.selected_jobs(changes, impact)[0], ci_scope.WIRE)

    def test_modified_go_host_inputs_keep_other_consumers(self):
        host_tools = dict.fromkeys(("testbed/bench/run.sh", "testbed/bench/scenarios_gate_test.go",
                                    ".github/scripts/go_modules.py", ".github/scripts/test_go_modules.py"), "M")
        for extra, pr, main in (
            ({}, set(), set()),
            ({"core/graphcache/cache.go": "M"}, {"parent", "offline"}, ci_scope.WIRE),
            ({"server/replication/snapshot_stage.go": "M"}, ci_scope.WIRE, ci_scope.WIRE),
            ({"sdks/dart/example/ios/Runner/Info.plist": "M"}, {"ios"}, {"ios"}),
            ({"sdks/dart/example/evidence/2026/os.json": "M"}, ci_scope.WIRE | {"full"}, ci_scope.WIRE | {"full"}),
            ({"sdks/dart/lib/transport.dart": "M"}, ci_scope.JOBS, ci_scope.JOBS),
            ({"testbed/bench/unmapped.sh": "M"}, ci_scope.JOBS, ci_scope.JOBS),
        ):
            with self.subTest(extra=extra):
                changes = host_tools | extra
                impact = ci_scope.validation_scope.affected(changes)
                self.assertEqual(ci_scope.selected_jobs(changes, impact, pull_request=True)[0], pr)
                self.assertEqual(ci_scope.selected_jobs(changes, impact)[0], main)

    def test_go_host_exclusion_only_accepts_regular_file_modifications(self):
        for path in ci_scope.GO_HOST_TOOLS:
            for status in ("A", "D", "R100"):
                with self.subTest(path=path, status=status):
                    changes = {path: status}
                    impact = ci_scope.validation_scope.affected(changes)
                    self.assertEqual(ci_scope.selected_jobs(changes, impact)[0], ci_scope.JOBS)
        unavailable = ci_scope.validation_scope.full("classification unavailable: ValueError")
        self.assertEqual(ci_scope.selected_jobs({"testbed/bench/run.sh": "M"}, unavailable)[0],
                         ci_scope.JOBS)

    def test_benchmark_host_edits_preserve_verified_release_and_lockfile_routing(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)

            def git(*args):
                return subprocess.check_output(
                    ["git", "-c", "user.name=CI test", "-c", "user.email=ci@example.test",
                     "-c", "commit.gpgsign=false", *args],
                    cwd=root,
                    stderr=subprocess.PIPE,
                    text=True,
                ).strip()

            git("init", "-q")
            runner = root / "testbed/bench/run.sh"
            lock = root / "sdks/dart/example/pubspec.lock"
            release = root / "sdks/dart/offline/tool/physical_release_source.py"
            git("config", "core.fileMode", "true")
            for path in (runner, lock, release):
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text("original\n")
            runner.chmod(0o755)
            git("add", ".")
            git("commit", "-qm", "base")
            base = git("rev-parse", "HEAD")
            for path in (runner, lock):
                path.write_text("updated\n")
            git("add", ".")
            git("commit", "-qm", "benchmark and example lock")

            scope = ci_scope.validation_scope
            changes = scope.changed(root, base)
            self.assertTrue(scope.classify_revisions(root, base, "HEAD")["full"])
            impact = scope.classify_revisions(root, base, "HEAD", ignore_modified=ci_scope.GO_HOST_TOOLS)
            jobs, _ = ci_scope.selected_jobs(changes, impact, pull_request=True)
            self.assertEqual(jobs, ci_scope.MOBILE | {"example_lock", "full", "sqlite"})

            previous = git("rev-parse", "HEAD")
            for path in (runner, release):
                path.write_text("next update\n")
            git("add", ".")
            git("commit", "-qm", "benchmark and physical release tool")
            impact = scope.classify_revisions(root, previous, "HEAD", ignore_modified=ci_scope.GO_HOST_TOOLS)
            jobs, _ = ci_scope.selected_jobs(scope.changed(root, previous), impact, pull_request=True)
            self.assertEqual(jobs, {"release_host"})

            runner.chmod(0o644)
            git("add", "testbed/bench/run.sh")
            git("commit", "-qm", "change runner mode")
            impact = scope.classify_revisions(root, base, "HEAD", ignore_modified=ci_scope.GO_HOST_TOOLS)
            self.assertTrue(impact["reason"].startswith("classification unavailable"))
            self.assertEqual(ci_scope.selected_jobs(changes, impact)[0], ci_scope.JOBS)

    @unittest.skipUnless(shutil.which("yq"), "workflow structure requires yq")
    def test_verified_rust_routing_excludes_only_its_own_changes_on_pr_and_main(self):
        rust = ".github/workflows/rust-sdk.yml"
        shared = ".github/workflows/validation-scope.yml"
        contract = ".github/scripts/test_ci_efficiency.py"
        server = "server/internal/dataruntime/tarp_snapshot.go"
        ios = "sdks/dart/example/ios/Runner/Info.plist"
        source = Path(__file__).resolve().parents[3]
        before = {path: (source / path).read_text() for path in (rust, shared, contract)}
        before |= {server: "package dataruntime\n", ios: "base\n"}
        verified = {
            rust: before[rust].replace('        rust: [stable]', '        rust: [stable, nightly]'),
            shared: before[shared],
            contract: before[contract].replace('        manifest = tomllib.loads((ROOT / "sdks/rust/Cargo.toml").read_text())',
                                               '        manifest = tomllib.loads((ROOT / "sdks/rust/Cargo.toml").read_text())\n'
                                               '        assert manifest["package"]'),
        }
        before[shared] = "\n".join(line for line in before[shared].splitlines()
                                   if "rust_macos_required" not in line) + "\n"
        for path, text in verified.items():
            self.assertNotEqual(text, before[path], path)
        with tempfile.TemporaryDirectory() as directory:
            scratch = Path(directory)
            root = scratch / "repo"
            root.mkdir()

            def git(*args):
                return subprocess.check_output(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
                                                "-c", "commit.gpgsign=false", *args], cwd=root, text=True).strip()

            def commit(content, message):
                for path, text in content.items():
                    file = root / path
                    file.parent.mkdir(parents=True, exist_ok=True)
                    file.write_text(text)
                git("add", ".")
                git("commit", "-qm", message)
                return git("rev-parse", "HEAD")

            def scope_jobs(event, base, head, ref="refs/heads/main"):
                output = scratch / "outputs"
                output.unlink(missing_ok=True)
                env = dict(os.environ, GITHUB_EVENT_NAME=event, GITHUB_REF=ref, GITHUB_SHA=head,
                           PR_BASE_SHA=base, PR_HEAD_SHA=head, PUSH_BEFORE_SHA=base,
                           GITHUB_OUTPUT=str(output), GITHUB_STEP_SUMMARY=str(scratch / "summary"))
                subprocess.run([sys.executable, "-B", str(Path(ci_scope.__file__).resolve())], cwd=root, env=env,
                               check=True, capture_output=True)
                return {key for key, value in (line.split("=", 1) for line in output.read_text().splitlines())
                        if key in ci_scope.JOBS and value == "true"}

            git("init", "-q")
            for key in ("maintenance.autoDetach", "gc.autoDetach"):
                git("config", key, "false")
            base = commit(before, "base")
            rust_only = commit(verified, "Rust matrix and its scope contract")
            backend = commit({server: before[server] + "// storage changed\n"}, "Backend change")
            native = commit({ios: "changed Apple bundle settings\n"}, "An actual iOS input")
            self.assertTrue(ci_scope.validation_scope.classify_revisions(root, base, rust_only)["rust_macos_required"])
            for event in ("pull_request", "push"):
                with self.subTest(event=event):
                    self.assertEqual(scope_jobs(event, base, rust_only), set())
                    self.assertEqual(scope_jobs(event, base, backend), ci_scope.WIRE)
                    self.assertEqual(scope_jobs(event, base, native), ci_scope.WIRE | {"ios"})
            self.assertEqual(scope_jobs("workflow_dispatch", base, backend), ci_scope.JOBS)
            self.assertEqual(scope_jobs("push", base, backend, "refs/tags/sdks/dart/v0.5.0"), ci_scope.JOBS)

            for path, changed in (
                (rust, verified[rust].replace('actions/setup-go@v7', 'actions/setup-go@different')),
                (shared, verified[shared].replace('runs-on: ubuntu-latest', 'runs-on: windows-latest')),
                (shared, verified[shared].replace('steps.scope.outputs.rust_macos_required', 'steps.scope.outputs.rust_required')),
                (contract, verified[contract].replace('    def test_cancellation_is_limited_to_superseded_prs(self):',
                                                      '    def test_cancellation_is_limited_to_superseded_prs(self):\n'
                                                      '        assert False')),
            ):
                with self.subTest(unrelated=path):
                    git("reset", "--hard", native)
                    mixed = commit({path: changed}, "Another input changed in the same file")
                    self.assertEqual(scope_jobs("pull_request", base, mixed), ci_scope.JOBS)

            git("reset", "--hard", backend)
            git("mv", rust, ".github/workflows/unmapped.yml")
            git("commit", "-qm", "Rename a scoped workflow")
            self.assertEqual(scope_jobs("push", backend, git("rev-parse", "HEAD")), ci_scope.JOBS)

    def test_rust_scope_parser_failure_and_unrecognized_diff_status_stay_broad(self):
        workflow = ".github/workflows/validation-scope.yml"
        changes = {workflow: "M"}

        def no_parser(command, **kwargs):
            if command[0] == "yq":
                raise FileNotFoundError("missing yq")
            return b"name: Scope\n"

        with patch.object(ci_scope.subprocess, "check_output", side_effect=no_parser):
            ignored = ci_scope.verified_rust_routing(("before", "after"), changes)
        self.assertEqual(ignored, set())
        self.assertEqual(ci_scope.selected_jobs(changes, ci_scope.validation_scope.affected(changes), rust_routing=ignored)[0], ci_scope.JOBS)
        for status in ("A", "D", "R100"):
            with self.subTest(status=status), patch.object(ci_scope.subprocess, "check_output") as command:
                self.assertEqual(ci_scope.verified_rust_routing(("before", "after"), {workflow: status}), set())
                command.assert_not_called()

    def test_modified_host_reader_does_not_hide_deleted_or_renamed_release_tool(self):
        reader = "sdks/dart/offline/tool/physical_release_source.py"
        removed = "sdks/dart/offline/tool/physical_receipt_attestation.py"
        for status in ("D", "A"):
            changes = {reader: "M", removed: status}
            scope = ci_scope.validation_scope.affected(changes)
            jobs, _ = ci_scope.selected_jobs(changes, scope)
            self.assertEqual(jobs, {"release_host", "offline", "sqlite", "full"} | ci_scope.MOBILE)

    def test_routing_contracts_do_not_schedule_native_jobs_or_hide_native_inputs(self):
        routing = dict.fromkeys(ci_scope.validation_scope.CI_ROUTING | {ci_scope.DART_WORKFLOW}, "M")
        kinds = {ci_scope.DART_WORKFLOW: "ci-routing"}
        for extra, expected in (
            ({}, set()),
            ({"docs/specification.md": "M"}, set()),
            ({"sdks/dart/example/integration_test/mobile_smoke_test.dart": "M",
              "sdks/dart/example/test/direct_launch_test.dart": "M"}, ci_scope.MOBILE),
            ({"sdks/dart/example/lib/main.dart": "M"}, {"sqlite", "full"} | ci_scope.MOBILE),
            ({"sdks/dart/lib/src/gen/graph.pb.dart": "M"}, ci_scope.JOBS),
            ({"tests/integration/dart_identity_offline_sqlite_test.dart": "M"}, {"sqlite"}),
            ({".github/workflows/unmapped.yml": "M"}, ci_scope.JOBS),
        ):
            with self.subTest(extra=extra):
                changes = {**routing, **extra}
                impact = ci_scope.validation_scope.affected(changes, kinds)
                # classify_revisions retains verified semantics on a shared fallback.
                self.assertEqual(ci_scope.selected_jobs(changes, {**impact, "semantic": kinds})[0], expected)
        # With no verified two-revision workflow classification, its other jobs can be affected.
        impact = ci_scope.validation_scope.affected(routing)
        self.assertEqual(ci_scope.selected_jobs(routing, impact)[0], ci_scope.JOBS)

    def test_skill_markdown_does_not_schedule_dart_or_hide_mobile_inputs(self):
        skill = ".github/skills/react-router-app-architecture/SKILL.md"
        for additional, expected in (
            ({}, set()),
            ({"sdks/dart/example/integration_test/mobile_smoke_test.dart": "M"}, ci_scope.MOBILE),
            ({".github/workflows/unmapped.yml": "M"}, ci_scope.JOBS),
        ):
            with self.subTest(additional=additional):
                changes = {skill: "M"} | additional
                scope = ci_scope.validation_scope.affected(changes)
                self.assertEqual(ci_scope.selected_jobs(changes, scope)[0], expected)

    def test_routing_selects_only_the_owning_jobs(self):
        action = ci_scope.DART_WORKFLOW
        reused = ".github/workflows/current-sdk4.yml"
        semantic = {action: "setup-dart", reused: "setup-dart", "go.mod": "cli-dependency", "go.sum": "cli-dependency"}
        for paths, expected in (
            (["go.mod", "go.sum"], set()),
            ([action, reused], {"parent", "offline", "full"}),
            ([reused], set()),
            ([action, "sdks/dart/example/lib/view.dart"], {"parent", "offline", "full", "sqlite"} | ci_scope.MOBILE),
            (["README.md", "server/service/edge.go"], ci_scope.WIRE),
            (["sdks/dart/offline/lib/session.dart"], {"offline", "sqlite", "full"} | ci_scope.MOBILE),
            (["sdks/dart/.pubignore"], {"parent", "offline", "full"}),
            (["sdks/dart/scripts/release.py"], {"release_host", "parent", "offline", "full"}),
            (["sdks/dart/scripts/release.py", "sdks/dart/offline/tool/physical_release_source.py"],
             {"release_host", "parent", "offline", "full"}),
            (["sdks/dart/offline/tool/release_contract_test.py", action],
             {"release_host", "parent", "offline", "full"}),
            (["sdks/dart/example/evidence/2026/os.json"], ci_scope.WIRE | {"full"}),
            (["sdks/dart/offline/test/mutations_test.dart"], {"offline", "full"}),
            (["sdks/dart/offline/test/mutations_test.dart", "admin/app.ts"], {"offline", "full"}),
            (["tests/integration/dart_identity_offline_sqlite_test.dart", "sdks/dart/offline/test/test.dart"],
             {"sqlite", "offline", "full"}),
            (["sdks/dart/offline_sqlite/test/store_test.dart"], {"sqlite"}),
            (["tests/integration/dart_identity_offline_sqlite_test.dart"], {"sqlite"}),
            (["tests/integration/dart_data_client_test.dart"], {"parent"}),
            (["tests/integration/dart_contribution_delete_test.dart"], {"parent"}),
            (["sdks/dart/offline/test/support/traversal_contract.dart"],
             {"offline", "sqlite", "full"} | ci_scope.MOBILE),
            (["sdks/dart/offline_sqlite/test/support/confirmation_wire.dart"],
             {"sqlite", "full"} | ci_scope.MOBILE),
            (["sdks/dart/lib/transport.dart"], ci_scope.JOBS),
            (["proto/graph/v1/service.proto"], ci_scope.JOBS),
            (["sdks/dart/example/lib/view.dart"], {"sqlite", "full"} | ci_scope.MOBILE),
            (["buf.gen.yaml"], ci_scope.JOBS),
            (["docs/decisions/0001-dart-mobile-transport.md"], set()),
            ([".github/workflows/unmapped.yml"], ci_scope.JOBS),
        ):
            with self.subTest(paths=paths):
                relevant = {p: semantic[p] for p in paths if p in semantic}
                change = ci_scope.validation_scope.affected(dict.fromkeys(paths, "M"), relevant)
                self.assertEqual(ci_scope.selected_jobs(dict.fromkeys(paths, "M"), change)[0], expected)
        for path, owners, expected in (
            ("server/go.mod", {"server"}, ci_scope.WIRE),
            ("mcp/go.mod", {"mcp"}, set()),
            ("sdks/dart/offline/pubspec.lock", set(), {"offline", "sqlite", "full"} | ci_scope.MOBILE),
            ("admin/bun.lock", set(), set()),
        ):
            with self.subTest(path=path):
                kind = "go-dependency" if owners else "package-dependency"
                change = ci_scope.validation_scope.affected({path: "M"}, {path: kind}, owners)
                self.assertEqual(ci_scope.selected_jobs({path: "M"}, change)[0], expected)
        unknown = ci_scope.validation_scope.full("classification unavailable: ValueError")
        self.assertEqual(ci_scope.selected_jobs({"go.sum": "M"}, unknown)[0], ci_scope.JOBS)

    def test_example_lock_preflight_precedes_all_consumers(self):
        workflow = (Path(__file__).resolve().parents[3] / ci_scope.DART_WORKFLOW).read_text()
        changes = workflow.split("  changes:\n", 1)[1].split("  documentation:\n", 1)[0]
        condition = "if: steps.scope.outputs.example_lock == 'true'"
        setup, resolve = changes.split("      - name: Check frozen example dependencies", 1)
        self.assertIn(condition, setup.split("      - name: Set up Flutter for example", 1)[1])
        self.assertIn(condition, resolve.split("      - name:", 1)[0])
        self.assertIn("working-directory: sdks/dart/example\n        run: flutter pub get --enforce-lockfile", resolve)
        for name, flag in (("android", "android"), ("ios", "ios"), ("offline-sqlite", "sqlite")):
            consumer = workflow.split(f"  {name}:\n", 1)[1].split("    steps:\n", 1)[0]
            self.assertIn("    needs: changes\n", consumer)
            self.assertEqual(release_condition(name), f"needs.changes.outputs.{flag} == 'true'")

    def test_documentation_gate_checks_actual_results_and_classification_failure(self):
        workflow = Path(__file__).resolve().parents[3] / '.github/workflows/dart-sdk.yml'
        gate = workflow.read_text().split('  gate:\n')[1].split('  release-preflight:\n')[0]
        script = gate.split('        run: |\n')[1]
        script = '\n'.join(line[10:] for line in script.splitlines())
        with tempfile.TemporaryDirectory() as directory:
            env = os.environ.copy()
            env.update(FULL='false', ANDROID='false', IOS='false', EVIDENCE_ONLY='false',
                       DOCS_ONLY='true', DOCS_RESULT='success', CHANGES_RESULT='success',
                       GITHUB_STEP_SUMMARY=str(Path(directory) / 'summary'))
            for name in ('EVIDENCE_RESULT', 'TEST_RESULT', 'MINIMUM_DART_RESULT',
                         'OFFLINE_TEST_RESULT', 'OFFLINE_MINIMUM_DART_RESULT',
                         'OFFLINE_SQLITE_RESULT', 'ANDROID_RESULT', 'IOS_RESULT'):
                env[name] = 'skipped'
            self.assertEqual(subprocess.run(['bash', '-c', script], env=env,
                                           capture_output=True).returncode, 0)
            for name in ('CHANGES_RESULT', 'DOCS_RESULT', 'TEST_RESULT', 'IOS_RESULT'):
                for result in ('failure', 'cancelled'):
                    failed = dict(env, **{name: result})
                    self.assertNotEqual(subprocess.run(['bash', '-c', script], env=failed,
                                                       capture_output=True).returncode, 0)

    def test_source_gate_keeps_package_native_and_paired_jobs_mandatory(self):
        workflow = Path(__file__).resolve().parents[3] / '.github/workflows/dart-sdk.yml'
        gate = workflow.read_text().split('  gate:\n')[1].split('  release-preflight:\n')[0]
        script = '\n'.join(line[10:] for line in gate.split('        run: |\n')[1].splitlines())
        with tempfile.TemporaryDirectory() as directory:
            env = dict(os.environ, FULL='true', ANDROID='true', IOS='true', PARENT='true',
                       OFFLINE='true', SQLITE='true', EVIDENCE_ONLY='false', DOCS_ONLY='false',
                       DOCS_RESULT='skipped', EVIDENCE_RESULT='skipped',
                       GITHUB_STEP_SUMMARY=str(Path(directory) / 'summary'))
            required = ('CHANGES_RESULT', 'TEST_RESULT', 'MINIMUM_DART_RESULT', 'OFFLINE_TEST_RESULT',
                        'OFFLINE_MINIMUM_DART_RESULT', 'OFFLINE_SQLITE_RESULT', 'ANDROID_RESULT', 'IOS_RESULT')
            env.update(dict.fromkeys(required, 'success'))
            self.assertEqual(subprocess.run(['bash', '-c', script], env=env, capture_output=True).returncode, 0)
            for name in required:
                for result in ('failure', 'cancelled', 'skipped'):
                    with self.subTest(name=name, result=result):
                        self.assertNotEqual(subprocess.run(['bash', '-c', script],
                            env=dict(env, **{name: result}), capture_output=True).returncode, 0)

    def test_pr_and_main_route_every_diff_through_classifier(self):
        workflow = Path(__file__).resolve().parents[3] / ".github/workflows/dart-sdk.yml"
        events = workflow.read_text().split("permissions:", 1)[0]
        self.assertIn("  pull_request:\n", events)
        self.assertIn("    branches: [main]", events)
        self.assertNotRegex(events, r"(?m)^\s+paths(?:-ignore)?:")
        self.assertEqual(ci_scope.selected_jobs({}, ci_scope.validation_scope.full("empty"))[0], ci_scope.JOBS)

    def test_partial_scope_refuses_extra_or_missing_jobs(self):
        path = Path(__file__).resolve().parents[3] / ".github/workflows/dart-sdk.yml"
        gate = path.read_text().split("  gate:\n")[1].split("  release-preflight:\n")[0]
        script = "\n".join(line[10:] for line in gate.split("        run: |\n")[1].splitlines())
        with tempfile.TemporaryDirectory() as directory:
            env = dict(os.environ, DOCS_ONLY="false", EVIDENCE_ONLY="false",
                       CHANGES_RESULT="success", DOCS_RESULT="skipped", EVIDENCE_RESULT="skipped",
                       FULL="true", ANDROID="false", IOS="false", PARENT="true", OFFLINE="true", SQLITE="false",
                       TEST_RESULT="success", MINIMUM_DART_RESULT="success",
                       OFFLINE_TEST_RESULT="success", OFFLINE_MINIMUM_DART_RESULT="success",
                       OFFLINE_SQLITE_RESULT="skipped", ANDROID_RESULT="skipped", IOS_RESULT="skipped",
                       GITHUB_STEP_SUMMARY=str(Path(directory) / "summary"))
            self.assertEqual(subprocess.run(["bash", "-c", script], env=env, capture_output=True).returncode, 0)
            for job, wrong in (("OFFLINE_TEST_RESULT", "skipped"), ("IOS_RESULT", "success"),
                               ("TEST_RESULT", "cancelled"), ("OFFLINE_SQLITE_RESULT", "failure")):
                with self.subTest(job=job):
                    self.assertNotEqual(subprocess.run(["bash", "-c", script], env={**env, job: wrong},
                                                       capture_output=True).returncode, 0)

            # Host-only and mobile-only selections both require a successful
            # Linux classifier and reject any unexpected package execution.
            for platforms in (set(), {"android"}, {"ios"}, ci_scope.MOBILE):
                android, ios = "android" in platforms, "ios" in platforms
                selected = dict(env, FULL="false", PARENT="false", OFFLINE="false",
                                ANDROID=str(android).lower(), IOS=str(ios).lower(), TEST_RESULT="skipped",
                                MINIMUM_DART_RESULT="skipped", OFFLINE_TEST_RESULT="skipped",
                                OFFLINE_MINIMUM_DART_RESULT="skipped",
                                ANDROID_RESULT="success" if android else "skipped",
                                IOS_RESULT="success" if ios else "skipped")
                self.assertEqual(subprocess.run(["bash", "-c", script], env=selected,
                                                capture_output=True).returncode, 0)
                for wrong in ({"CHANGES_RESULT": "failure"}, {"OFFLINE_SQLITE_RESULT": "success"},
                              {"ANDROID_RESULT": "skipped" if android else "success"},
                              {"IOS_RESULT": "skipped" if ios else "success"},
                              {"ANDROID": ""}, {"IOS": ""}):
                    self.assertNotEqual(subprocess.run(["bash", "-c", script], env=selected | wrong,
                                                       capture_output=True).returncode, 0)

    def test_event_routing_manual_tag_evidence_and_unavailable_base(self):
        example = dict.fromkeys(ci_scope.EXAMPLE_DEPENDENCIES, "M")
        semantic = dict.fromkeys(example, "package-dependency")
        consumers = {"sqlite", "full"} | ci_scope.MOBILE
        for event, ref, ranges, paths, evidence, expected, profile in (
            ("pull_request", "refs/pull/1/merge", ("a", "b"), example, False,
             consumers | {"example_lock"}, "unit-contracts"),
            ("push", "refs/heads/main", ("a", "b"), {**example, "README.md": "M"}, False,
             consumers | {"example_lock"}, "unit-contracts"),
            ("push", "refs/heads/main", ("a", "b"), {**example, "sdks/dart/example/lib/view.dart": "M"},
             False, consumers, "unit-contracts"),
            ("workflow_dispatch", "refs/heads/main", None, {}, False, ci_scope.JOBS, "unit-contracts"),
            ("push", "refs/tags/sdks/dart/offline/v0.6.0", None, {}, False, ci_scope.JOBS, "full"),
            ("push", "refs/tags/sdks/dart/v0.5.0", None, {}, False, ci_scope.JOBS, "parent-contracts"),
            ("pull_request", "refs/pull/1/merge", ("a", "b"),
             {"core/graphcache/cache.go": "M"}, False, {"parent", "offline"}, "unit-contracts"),
            ("push", "refs/heads/main", ("a", "b"),
             {"core/graphcache/cache.go": "M"}, False, ci_scope.WIRE, "unit-contracts"),
            ("pull_request", "refs/pull/1/merge", ("a", "b"),
             dict.fromkeys(ci_scope.evidence_only_pr.REQUIRED, "A"), True, set(), "unit-contracts"),
            ("push", "refs/heads/main", None, {}, False, ci_scope.JOBS, "unit-contracts"),
            ("pull_request", "refs/pull/1/merge", None, {}, False, ci_scope.JOBS, "unit-contracts"),
        ):
            with self.subTest(event=event, ref=ref), tempfile.TemporaryDirectory() as directory:
                output = Path(directory) / "output"
                with patch.dict(os.environ, GITHUB_REF=ref, GITHUB_EVENT_NAME=event,
                                GITHUB_OUTPUT=str(output), GITHUB_STEP_SUMMARY=str(Path(directory) / "summary")), \
                     patch.object(ci_scope.ci_docs, "change_range", return_value=ranges), \
                     patch.object(ci_scope.evidence_only_pr, "changed_files", return_value=paths), \
                     patch.object(ci_scope.validation_scope, "classify_revisions",
                                  return_value=ci_scope.validation_scope.affected(paths, semantic)):
                    ci_scope.main()
                flags = dict(line.split("=") for line in output.read_text().splitlines())
                self.assertEqual({k for k in ci_scope.JOBS | {"example_lock"} if flags[k] == "true"}, expected)
                self.assertEqual(flags["resource_profile"], profile)
                self.assertEqual(flags["evidence_only"], str(evidence).lower())


if __name__ == "__main__":
    unittest.main()
