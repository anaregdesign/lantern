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
GRAPHREAD_PACKAGE = f"{LANTERN_MODULE}/server/internal/application/graphread"
GRAPHREAD_TEST_BINARY = f"{GRAPHREAD_PACKAGE}.test"
# Retain the Server package classification and the two graphread closures in
# the same Go listing used for the module dependency check. Go includes both
# same-package and external tests in the generated test binary's dependencies.
SERVER_PACKAGE_LIST = (
    MODULE_LIST + '{{printf "\\t%t\\t%s" .Standard .ImportPath}}'
    f'{{{{if or (eq .ImportPath "{GRAPHREAD_PACKAGE}") (eq .ImportPath "{GRAPHREAD_TEST_BINARY}")}}}}'
    '{{range .Deps}}{{printf "\\t%s" .}}{{end}}{{end}}'
)


def module_path(module: str) -> str:
    return LANTERN_MODULE if module == "." else f"{LANTERN_MODULE}/{module}"


def check_graphread_imports(records: list[list[str]]) -> tuple[list[str], list[str]]:
    packages = {parts[2]: parts for parts in records if len(parts) >= 3}
    standard = {path for path, parts in packages.items() if parts[1] == "true"}
    dependencies = set()
    for root in (GRAPHREAD_PACKAGE, GRAPHREAD_TEST_BINARY):
        if root in packages:
            dependencies.update(packages[root][3:])

    # Query's Search adapter owns its PB/Connect/rpcwire surface. This stricter
    # logical dependency boundary belongs to graphread and its tests.
    local_tests = {
        f"{GRAPHREAD_PACKAGE} [{GRAPHREAD_TEST_BINARY}]",
        f"{GRAPHREAD_PACKAGE}_test [{GRAPHREAD_TEST_BINARY}]",
    }
    nonstandard = dependencies - standard - local_tests - {GRAPHREAD_PACKAGE}
    summary = [f"Non-standard dependencies in {GRAPHREAD_PACKAGE} and its tests:"]
    summary.extend(f"  {path}" for path in sorted(nonstandard))
    errors = [f"forbidden dependency in {GRAPHREAD_PACKAGE}: {path}" for path in sorted(nonstandard)
              if path != f"{LANTERN_MODULE}/core/graph" and not path.startswith(f"{LANTERN_MODULE}/core/collection/")]
    if GRAPHREAD_PACKAGE not in packages:
        errors.append(f"package {GRAPHREAD_PACKAGE} missing from the Server package dependency graph")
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
    if module == "server":
        package_summary, package_errors = check_graphread_imports(records)
        summary.extend(package_summary)
        errors.extend(package_errors)
    log.write_text("\n".join(summary + errors) + "\n")
    return int(bool(errors))


def collect(root: Path, modules=MODULES) -> list[dict]:
    coverage = root / "coverage"
    coverage.mkdir(exist_ok=True)
    # Never consume a profile left by an earlier attempt.
    for slug in ("root", "core", "mcp", "pb", "sdks-go", "server", "merged"):
        (coverage / f"{slug}.out").unlink(missing_ok=True)
    (root / "coverage.out").unlink(missing_ok=True)
    def module_phases(module):
        slug = "root" if module == "." else module.replace("/", "-")
        outcomes = []
        for phase in PHASES:
            command = ["go", phase]
            if phase == "list":
                template = SERVER_PACKAGE_LIST if module == "server" else MODULE_LIST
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
    with ThreadPoolExecutor(max_workers=2) as workers:
        collected = list(workers.map(module_phases, modules))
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
