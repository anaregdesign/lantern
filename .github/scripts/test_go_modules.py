from contextlib import contextmanager
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time
from unittest.mock import patch
import unittest

import go_modules


ROOT = Path(__file__).resolve().parents[1]


def server_package_list(production=(), tests=(), runtime=()):
    project = go_modules.LANTERN_MODULE
    app = go_modules.GRAPHREAD_PACKAGE
    test_binary = go_modules.GRAPHREAD_TEST_BINARY
    core = go_modules.module_path("core")
    server = go_modules.module_path("server")
    logical_graph = f"{core}/graph"
    collections = f"{core}/collection/pq"
    internal_test = f"{app} [{test_binary}]"
    external_test = f"{app}_test [{test_binary}]"
    # The unrelated Query adapter can bring PB/rpcwire/Connect into the Server.
    return "\n".join("\t".join(row) for row in (
        ("", "true", "context"),
        ("", "true", "testing"),
        (core, "false", logical_graph),
        (core, "false", collections),
        (go_modules.module_path("pb"), "false", f"{project}/pb/graph/v1"),
        ("connectrpc.com/connect", "false", "connectrpc.com/connect"),
        ("github.com/anaregdesign/tarp", "false", "github.com/anaregdesign/tarp"),
        (server, "false", f"{server}/internal/rpcwire"),
        (server, "false", f"{server}/internal/dataruntime"),
        (server, "false", go_modules.DATARUNTIME_PACKAGE, "context", *runtime),
        (server, "false", f"{server}/service"),
        (server, "false", app, "context", logical_graph, collections, *production),
        (server, "false", internal_test),
        (server, "false", external_test),
        (server, "false", test_binary, "context", "testing", logical_graph, collections, internal_test, external_test, *tests),
    ))


def core_package_list(production=(), tests=()):
    core = go_modules.module_path("core")
    graph = go_modules.CORE_GRAPH_PACKAGE
    return "\n".join("\t".join(row) for row in (
        ("", "true", "context"),
        ("", "true", "testing"),
        (core, "false", graph, "context", *production),
        (core, "false", f"{graph}.test", "testing", *tests),
    ))


class GoModulesTest(unittest.TestCase):
    def execute(self, failure: str, modules=go_modules.MODULES, imports="", server_packages=None, core_packages=None):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            for module in go_modules.MODULES:
                (root / module).mkdir(exist_ok=True, parents=True)
            stub = root / "go"
            stub.write_text(f"#!{sys.executable}\n" + '''\
import json, os
from pathlib import Path
import sys
root = Path(os.environ['FIXTURE_ROOT'])
module = str(Path.cwd().relative_to(root))
args = sys.argv[1:]
with (root / 'calls.jsonl').open('a') as out:
    out.write(json.dumps([module, args]) + '\\n')
if args[0] == 'list':
    print('github.com/anaregdesign/lantern' + ('' if module == '.' else '/' + module))
    print(os.environ['FIXTURE_IMPORTS'])
    if module == 'server':
        print(os.environ['FIXTURE_SERVER_PACKAGE_LIST'])
    if module == 'core':
        print(os.environ['FIXTURE_CORE_PACKAGE_LIST'])
if args[0] == 'test':
    profile = next(a.split('=', 1)[1] for a in args if a.startswith('-coverprofile='))
    Path(profile).write_text('mode: atomic\\nfixture.go:1.1,1.2 1 1\\n')
sys.exit(1 if f"{module}:{args[0]}" in os.environ['FAILURES'].split(',') else 0)
''')
            stub.chmod(0o755)
            result = subprocess.run([sys.executable, "-B", str(ROOT / "scripts/go_modules.py")],
                                    cwd=root, capture_output=True, text=True,
                                    env=os.environ | {"PATH": f"{root}:{os.environ['PATH']}",
                                                      "FIXTURE_ROOT": str(root), "FAILURES": failure,
                                                      "FIXTURE_IMPORTS": imports,
                                                      "FIXTURE_SERVER_PACKAGE_LIST": server_package_list() if server_packages is None else server_packages,
                                                      "FIXTURE_CORE_PACKAGE_LIST": core_package_list() if core_packages is None else core_packages,
                                                      "GO_MODULES": " ".join(modules),
                                                      "GITHUB_STEP_SUMMARY": str(root / "summary.md")})
            calls = [json.loads(s) for s in (root / "calls.jsonl").read_text().splitlines()]
            records = json.loads((root / "coverage/modules.json").read_text())
            self.assertEqual(len(calls), 4 * len(modules))
            self.assertEqual(len(records), 4 * len(modules))
            self.assertEqual([(r["phase"], r["module"]) for r in records],
                             [(p, m) for p in ("list", "vet", "build", "test") for m in modules])
            for module, args in calls:
                self.assertEqual(args[-1], "./...")
                if args[0] == "list":
                    self.assertEqual(args[1:4], ["-mod=readonly", "-deps", "-test"])
                    listing = {"core": go_modules.CORE_PACKAGE_LIST, "server": go_modules.SERVER_PACKAGE_LIST}.get(module, go_modules.MODULE_LIST)
                    self.assertEqual(args[4:-1], ["-f", listing])
                if args[0] == "test":
                    self.assertEqual(args[1:5], ["-race", "-shuffle=on", "-coverpkg=./...", "-covermode=atomic"])
                    self.assertEqual([arg for arg in args if arg.startswith("-timeout=")],
                                     ["-timeout=15m"] if module in (".", "server") else [])
            if "." in modules:
                self.assertEqual((root / "coverage.out").read_bytes(), (root / "coverage/root.out").read_bytes())
            summary = (root / "summary.md").read_text()
            for module in go_modules.MODULES:
                self.assertEqual(f"| {module} | test |" in summary, module in modules)

            return result, records

    def test_root_and_middle_failures_do_not_hide_later_modules_or_phases(self):
        for failures in (".:vet", ".:build", ".:test", "core:test,sdks/go:vet,server:build"):
            with self.subTest(failures=failures):
                result, records = self.execute(failures)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertTrue(any(r["exit"] for r in records))
                self.assertIn("go test (server)", result.stdout)

    def test_two_workers_overlap_and_remain_bounded(self):
        active = maximum = 0
        lock = threading.Lock()
        def run(*args, **kwargs):
            nonlocal active, maximum
            with lock:
                active += 1
                maximum = max(active, maximum)
            time.sleep(0.01)
            with lock:
                active -= 1
            if args[0][1] == "list":
                root = kwargs["cwd"]
                module = root.relative_to(project).as_posix()
                kwargs["stdout"].write(f"{go_modules.module_path(module)}\n".encode())
                if module == "server":
                    kwargs["stdout"].write(server_package_list().encode())
                if module == "core":
                    kwargs["stdout"].write(core_package_list().encode())
            return subprocess.CompletedProcess(args[0], 0)
        with tempfile.TemporaryDirectory() as directory, patch.object(go_modules.subprocess, "run", side_effect=run):
            project = Path(directory)
            for module in go_modules.MODULES:
                (project / module).mkdir(parents=True, exist_ok=True)
            records = go_modules.collect(project)
        self.assertEqual(maximum, 2)
        self.assertEqual(len(records), 24)

    def test_root_test_waits_until_the_worker_pool_has_joined(self):
        phases = []
        pool = go_modules.ThreadPoolExecutor

        @contextmanager
        def observe_pool(**kwargs):
            with pool(**kwargs) as workers:
                yield workers
            phases.append(("pool", "joined"))

        def run(command, *, cwd, **kwargs):
            module = cwd.relative_to(project).as_posix()
            phases.append((module, command[1]))
            return subprocess.CompletedProcess(command, int((module, command[1]) == ("pb", "test")))

        with tempfile.TemporaryDirectory() as directory:
            project = Path(directory)
            modules = ("pb", ".", "mcp")
            for module in modules:
                (project / module).mkdir(exist_ok=True)
            with patch.object(go_modules, "ThreadPoolExecutor", side_effect=observe_pool), \
                    patch.object(go_modules.subprocess, "run", side_effect=run), \
                    patch.object(go_modules, "check_imports", return_value=0):
                records = go_modules.collect(project, modules)

        self.assertEqual(phases[-2:], [("pool", "joined"), (".", "test")])
        self.assertCountEqual(phases[:-2], [
            (module, phase) for module in modules for phase in go_modules.PHASES
            if (module, phase) != (".", "test")
        ])
        self.assertEqual([(record["module"], record["exit"]) for record in records if record["phase"] == "test"],
                         [("pb", 1), (".", 0), ("mcp", 0)])

    def test_selected_go_modules_run_once_with_independent_coverage(self):
        result, records = self.execute("", (".",))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([r["phase"] for r in records], ["list", "vet", "build", "test"])

    def test_server_depends_on_core_and_pb(self):
        allowed = "\n".join((go_modules.module_path("pb"), go_modules.module_path("core"), "example.org/cache"))
        result, _ = self.execute("", ("server",), imports=allowed)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"Non-standard dependencies in {go_modules.GRAPHREAD_PACKAGE} and its tests:", result.stdout)

    def test_graphread_dependency_gate_checks_production_and_tests(self):
        server = go_modules.module_path("server")
        pb = f"{go_modules.module_path('pb')}/graph/v1"
        test_imports = ("connectrpc.com/connect", "github.com/anaregdesign/tarp", f"{server}/internal/dataruntime", f"{server}/service")
        for phase in ("production", "tests"):
            with self.subTest(phase=phase):
                forbidden = (pb,) if phase == "production" else test_imports
                listings = server_package_list(**{phase: forbidden})
                result, records = self.execute("", ("server",), server_packages=listings)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertEqual([r["exit"] for r in records], [1, 0, 0, 0])
                for path in forbidden:
                    self.assertIn(f"forbidden dependency in {go_modules.GRAPHREAD_PACKAGE}: {path}", result.stdout)

    def test_server_listing_requires_graphread(self):
        result, records = self.execute("", ("server",), server_packages="")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertEqual(records[0]["exit"], 1)
        self.assertIn(f"package {go_modules.GRAPHREAD_PACKAGE} missing from the Server package dependency graph", result.stdout)

    def test_core_graph_cannot_depend_on_storage(self):
        core = go_modules.module_path("core")
        paths = (f"{core}/graphcache", f"{core}/graphstore", "github.com/anaregdesign/tarp")
        for phase in ("production", "tests"):
            with self.subTest(phase=phase):
                result, records = self.execute("", ("core",), core_packages=core_package_list(**{phase: paths}))
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertEqual([r["exit"] for r in records], [1, 0, 0, 0])
                for path in paths:
                    self.assertIn(f"forbidden dependency in {go_modules.CORE_GRAPH_PACKAGE}: {path}", result.stdout)

    def test_runtime_cannot_depend_on_composition_and_adapters(self):
        server = go_modules.module_path("server")
        paths = (f"{server}/service", f"{server}/provider", f"{server}/backup", f"{server}/cmd/worker")
        result, records = self.execute("", ("server",), server_packages=server_package_list(runtime=paths))
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertEqual([r["exit"] for r in records], [1, 0, 0, 0])
        for path in paths:
            self.assertIn(f"forbidden dependency in {go_modules.DATARUNTIME_PACKAGE}: {path}", result.stdout)

    def test_sdk_test_dependency_cannot_import_the_root_module(self):
        result, records = self.execute("", ("sdks/go",), imports=go_modules.module_path("."))
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertEqual(records[0]["exit"], 1)
        self.assertTrue(all(item["exit"] == 0 for item in records[1:]))
        self.assertIn("forbidden dependency in sdks/go: github.com/anaregdesign/lantern", result.stdout)

    def test_all_success(self):
        result, records = self.execute("")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(all(r["exit"] == 0 for r in records))

    def test_required_check_and_floor_contract_remain_blocking(self):
        workflow = (ROOT / "workflows/go.yml").read_text()
        self.assertIn("    name: Build & Test\n", workflow)
        self.assertIn('floors="root:31 core:84 mcp:84 pb:15 sdks-go:37 server:52"', workflow)
        self.assertNotIn("continue-on-error", workflow)
        self.assertIn("run: python3 -B .github/scripts/go_modules.py", workflow)
        # Coverage still runs after a failed collector, and absent profiles fail.
        for name in ("Merge per-module coverage", "Enforce coverage floors"):
            body = workflow.split(f"      - name: {name}\n", 1)[1]
            self.assertIn("!cancelled()", body.splitlines()[0])
            self.assertIn("steps.modules.outcome", body.splitlines()[0])
        floor = workflow.split("      - name: Enforce coverage floors\n", 1)[1]
        self.assertIn('if [ ! -f "$prof" ]; then', floor)
        self.assertIn('if [ "$fail" -ne 0 ]; then', floor)
        self.assertIn("exit 1", floor)


if __name__ == "__main__":
    unittest.main()
