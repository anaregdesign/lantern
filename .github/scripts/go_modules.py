#!/usr/bin/env python3
"""Collect every Go module/phase outcome, then fail the existing build job."""

from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import subprocess
import time


LANTERN_MODULE = "github.com/anaregdesign/lantern"
MODULES = (".", "core", "mcp", "pb", "sdks/go", "server")
PHASES = ("list", "vet", "build", "test")
# Include transitive local dependencies so an external or internal package
# cannot introduce a forbidden dependency indirectly.
MODULE_DEPENDENCIES = {
    ".": set(MODULES),
    "core": {"core"},
    "mcp": {"mcp", "pb", "sdks/go"},
    "pb": {"pb"},
    "sdks/go": {"sdks/go", "pb"},
    "server": {"server", "core", "pb"},
}
MODULE_LIST = "{{with .Module}}{{.Path}}{{end}}"
CORE_GRAPH_PACKAGE = f"{LANTERN_MODULE}/core/graph"
GRAPHREAD_PACKAGE = f"{LANTERN_MODULE}/server/internal/application/graphread"
GRAPHREAD_TEST_BINARY = f"{GRAPHREAD_PACKAGE}.test"
DATARUNTIME_PACKAGE = f"{LANTERN_MODULE}/server/internal/dataruntime"


def package_list(*roots: str) -> str:
    # .Deps includes both same-package and external tests for test binaries.
    condition = " ".join(f'(eq .ImportPath "{root}")' for root in roots)
    return (MODULE_LIST + '{{printf "\\t%t\\t%s" .Standard .ImportPath}}'
            f'{{{{if or {condition}}}}}' + '{{range .Deps}}{{printf "\\t%s" .}}{{end}}{{end}}')


CORE_PACKAGE_LIST = package_list(CORE_GRAPH_PACKAGE, f"{CORE_GRAPH_PACKAGE}.test")
SERVER_PACKAGE_LIST = package_list(GRAPHREAD_PACKAGE, GRAPHREAD_TEST_BINARY, DATARUNTIME_PACKAGE)


def module_path(module: str) -> str:
    return LANTERN_MODULE if module == "." else f"{LANTERN_MODULE}/{module}"


def check_graph_port_imports(packages: dict, package: str, include_core_graph: bool) -> tuple[list[str], list[str]]:
    standard = {path for path, parts in packages.items() if parts[1] == "true"}
    dependencies = set()
    test_binary = f"{package}.test"
    for root in (package, test_binary):
        if root in packages:
            dependencies.update(packages[root][3:])

    local_tests = {f"{package} [{test_binary}]", f"{package}_test [{test_binary}]"}
    nonstandard = dependencies - standard - local_tests - {package}
    summary = [f"Non-standard dependencies in {package} and its tests:"]
    summary.extend(f"  {path}" for path in sorted(nonstandard))
    errors = [f"forbidden dependency in {package}: {path}" for path in sorted(nonstandard)
              if not (include_core_graph and path == CORE_GRAPH_PACKAGE)
              and not path.startswith(f"{LANTERN_MODULE}/core/collection/")]
    return summary, errors


def check_imports(module: str, log: Path) -> int:
    records = [line.split("\t") for line in log.read_text().splitlines()]
    recorded = {parts[0] for parts in records}
    uses = {path for path in recorded if path == LANTERN_MODULE or path.startswith(f"{LANTERN_MODULE}/")}
    allowed = {module_path(dependency) for dependency in MODULE_DEPENDENCIES[module]}
    summary = [f"Lantern modules in the package and test dependency graph for {module}:"]
    summary.extend(f"  {path}" for path in sorted(uses))
    errors = [f"forbidden dependency in {module}: {path}" for path in sorted(uses - allowed)]
    if module_path(module) not in uses:
        errors.append(f"module {module} missing from its own package dependency graph")
    if module in ("core", "server"):
        packages = {parts[2]: parts for parts in records if len(parts) >= 3}
        port = CORE_GRAPH_PACKAGE if module == "core" else GRAPHREAD_PACKAGE
        package_summary, package_errors = check_graph_port_imports(packages, port, module == "server")
        summary.extend(package_summary)
        errors.extend(package_errors)
        for package in ((port,) if module == "core" else (port, DATARUNTIME_PACKAGE)):
            if package not in packages:
                errors.append(f"package {package} missing from the {module.capitalize()} package dependency graph")
        if module == "server" and DATARUNTIME_PACKAGE in packages:
            shell = tuple(f"{LANTERN_MODULE}/server/{part}" for part in ("backup", "cmd", "provider", "service"))
            errors.extend(f"forbidden dependency in {DATARUNTIME_PACKAGE}: {path}"
                          for path in packages[DATARUNTIME_PACKAGE][3:]
                          if any(path == name or path.startswith(f"{name}/") for name in shell))
    log.write_text("\n".join(summary + errors) + "\n")
    return int(bool(errors))


def collect(root: Path, modules=MODULES) -> list[dict]:
    coverage = root / "coverage"
    coverage.mkdir(exist_ok=True)
    # Never consume a profile left by an earlier attempt.
    for slug in ("root", "core", "mcp", "pb", "sdks-go", "server", "merged"):
        (coverage / f"{slug}.out").unlink(missing_ok=True)
    (root / "coverage.out").unlink(missing_ok=True)
    def module_phases(module, phases):
        slug = "root" if module == "." else module.replace("/", "-")
        outcomes = []
        for phase in phases:
            command = ["go", phase]
            if phase == "list":
                template = {"server": SERVER_PACKAGE_LIST, "core": CORE_PACKAGE_LIST}.get(module, MODULE_LIST)
                command += ["-mod=readonly", "-deps", "-test", "-f", template]
            if phase == "build":
                command += ["-v"]
            if phase == "test":
                command += ["-race", "-shuffle=on", "-coverpkg=./...",
                            "-covermode=atomic", f"-coverprofile={coverage / (slug + '.out')}"]
                # Root integrates the normal-build child and controlled OFF
                # lifecycle. Its package timeout also covers the other
                # shuffled integration cases. Give it the existing Server
                # envelope and keep each fixture's own deadline.
                if module in (".", "server"):
                    command.append("-timeout=15m")
            command += ["./..."]
            log = coverage / f"{slug}-{phase}.log"
            print(f"RUN go {phase} ({module})", flush=True)
            started = time.monotonic()
            with log.open("wb") as output:
                try:
                    code = subprocess.run(command, cwd=root / module, check=False,
                                          stdout=output, stderr=subprocess.STDOUT).returncode
                except OSError as error:
                    output.write(f"could not start: {error}\n".encode())
                    code = 127
            if phase == "list" and code == 0:
                code = check_imports(module, log)
            outcomes.append({"module": module, "phase": phase, "exit": code,
                             "seconds": round(time.monotonic() - started, 3), "log": str(log)})
        return outcomes

    # Install/generate shared inputs before this collector. Each module owns its
    # log/profile; collect all phases even if another worker or phase fails.
    # Root integration runs deadline-bound App and native Snapshot fixtures.
    # Let the other module processes finish before starting that test command.
    with ThreadPoolExecutor(max_workers=2) as workers:
        collected = list(workers.map(
            lambda module: module_phases(module, PHASES[:-1] if module == "." else PHASES),
            modules,
        ))
    if "." in modules:
        collected.append(module_phases(".", ("test",)))
    by_key = {(item["phase"], item["module"]): item for group in collected for item in group}
    results = [by_key[phase, module] for phase in PHASES for module in modules]
    for item in results:
        print(f"::group::go {item['phase']} ({item['module']})", flush=True)
        print(Path(item["log"]).read_text(errors="replace"), end="", flush=True)
        print("::endgroup::", flush=True)
        if item["exit"]:
            print(f"::error::go {item['phase']} ({item['module']}) failed ({item['exit']})", flush=True)
    if (coverage / "root.out").is_file():
        (root / "coverage.out").write_bytes((coverage / "root.out").read_bytes())
    return results


def main() -> int:
    root = Path.cwd().resolve()
    selected = os.environ.get("GO_MODULES")
    modules = MODULES if selected is None else selected.split()
    if not modules or not set(modules) <= set(MODULES) or len(modules) != len(set(modules)):
        raise ValueError("invalid affected Go module selection")
    results = collect(root, modules)
    (root / "coverage/modules.json").write_text(json.dumps(results, indent=2) + "\n")
    summary = "| Module | Phase | Exit |\n| --- | --- | --- |\n" + "".join(
        f"| {item['module']} | {item['phase']} | {item['exit']} |\n" for item in results)
    if path := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(path, "a") as output:
            output.write(summary)
    return int(any(item["exit"] != 0 for item in results))


if __name__ == "__main__":
    raise SystemExit(main())
