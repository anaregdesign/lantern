#!/usr/bin/env python3
"""Select the Dart workflow jobs that consume a change."""

from __future__ import annotations

import ast
import json
import os
from pathlib import Path
import re
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / ".github/scripts"))
import ci_docs
import evidence_only_pr
import validation_scope


MOBILE = {"android", "ios"}
JOBS = {"parent", "offline", "sqlite", "full"} | MOBILE
DART_WORKFLOW = ".github/workflows/dart-sdk.yml"
EXAMPLE_DEPENDENCIES = {"sdks/dart/example/pubspec.yaml", "sdks/dart/example/pubspec.lock"}
WIRE = {"parent", "offline", "sqlite"}
# These Core packages have no Flutter platform inputs. Their consumer-visible
# behavior still runs against the Dart parent and Offline real-wire clients on PRs.
CORE_STORAGE = ("core/graphcache/", "core/graphstore/")
# These Go benchmark and coverage runners have no Dart job consumers.
GO_HOST_TOOLS = {
    ".github/scripts/go_modules.py",
    ".github/scripts/test_go_modules.py",
    "testbed/bench/run.sh",
    "testbed/bench/scenarios_gate_test.go",
}
RUST_ROUTING_INPUTS = {
    ".github/scripts/test_ci_efficiency.py",
    ".github/workflows/rust-sdk.yml",
    ".github/workflows/validation-scope.yml",
}
IOS_HARNESS = {
    "sdks/dart/example/test/ios_smoke_ci_test.dart",
    "sdks/dart/example/tool/ios_backend_observation.py",
    "sdks/dart/example/tool/ios_smoke_attach.py",
    "sdks/dart/example/tool/ios_smoke_attach_test.py",
    "sdks/dart/example/tool/ios_smoke_ci.sh",
    "sdks/dart/example/tool/ios_smoke_log.py",
}
# Exact test entry points and fixtures consumed by the hosted Dart jobs.
# Unmapped integration tests still use their package closure or the broad fallback.
HOST_FIXTURES = {
    "sdks/dart/example/integration_test/mobile_smoke_test.dart": MOBILE,
    "sdks/dart/example/test/direct_launch_test.dart": MOBILE,
    "tests/integration/dart_offline_sqlite_test.dart": {"sqlite"},
    "tests/integration/dart_identity_offline_sqlite_test.dart": {"sqlite"},
    "tests/integration/dart_data_client_test.dart": {"parent"},
    "tests/integration/dart_contribution_delete_test.dart": {"parent"},
    "testbed/scripts/dart_identity_fixture.sh": {"sqlite"},
    "testbed/scripts/native_head_fixture.sh": {"sqlite"},
    "testbed/scripts/dart_receipt_fixture.sh": WIRE,
    "testbed/scripts/native_receipt_fixture.sh": WIRE,
    "tests/integration/auth_test.go": WIRE,
    "tests/integration/auth_authority_helpers_test.go": WIRE,
    # These Go test files can be linked into the SQLite host integration
    # test binary. The emulators instead build and run server/cmd.
    "tests/integration/client_test.go": WIRE,
    "tests/integration/helpers_test.go": WIRE,
    "tests/integration/peer_pump_test.go": WIRE,
    "tests/integration/peer_security_gate_test.go": WIRE,
    "tests/integration/receipt_gate_test.go": WIRE,
    ".github/scripts/configured_time_input.py": WIRE,
}


def outside_rust_routing(path, source):
    if path == ".github/scripts/test_ci_efficiency.py":
        tree = ast.parse(source)
        tests = [method for cls in tree.body if isinstance(cls, ast.ClassDef) and cls.name == "RepresentativeCoverageTest"
                 for method in cls.body if isinstance(method, ast.FunctionDef)
                 and method.name == "test_rust_source_and_release_cover_msrv_and_every_native_platform"]
        if len(tests) != 1 or tests[0].decorator_list:
            raise ValueError("unknown Rust CI test contract")
        test = tests[0]
        lines = source.splitlines(keepends=True)
        return lines[:test.lineno - 1], lines[test.end_lineno:]

    query = ('[([... | select(kind == "alias" or anchor != "")] | length), '
             '([... | select(kind == "map") | keys | select(length != (unique | length))] | length), .]')
    raw = subprocess.check_output(["yq", "-o=json", query, "-"], input=source, stderr=subprocess.DEVNULL)
    aliases, duplicates, workflow = json.loads(raw)
    if aliases or duplicates or not isinstance(workflow, dict):
        raise ValueError("ambiguous workflow input")
    if path == ".github/workflows/rust-sdk.yml":
        strategy = workflow["jobs"]["test"]["strategy"]
        if not isinstance(strategy, dict) or not isinstance(strategy.pop("matrix"), dict):
            raise ValueError("unknown Rust matrix structure")
    elif path == ".github/workflows/validation-scope.yml":
        caller = workflow["on"]["workflow_call"]["outputs"]
        selector = workflow["jobs"]["select"]["outputs"]
        key = "rust_macos_required"
        if not isinstance(caller, dict) or not isinstance(selector, dict):
            raise ValueError("unknown scope output structure")
        if (key in caller) != (key in selector):
            raise ValueError("incomplete Rust scope output")
        if key in caller:
            if (caller.pop(key) != {"value": "${{ jobs.select.outputs.rust_macos_required }}"}
                    or selector.pop(key) != "${{ steps.scope.outputs.rust_macos_required }}"):
                raise ValueError("unknown Rust scope output")
    else:
        raise ValueError("unknown Rust routing workflow")
    return json.dumps(workflow, sort_keys=True)


def verified_rust_routing(revisions, changes):
    ignored = set()
    for path in RUST_ROUTING_INPUTS:
        if changes.get(path) != "M":
            continue
        try:
            before, after = (outside_rust_routing(path, subprocess.check_output(["git", "show", f"{ref}:{path}"]))
                             for ref in revisions)
        except (KeyError, OSError, SyntaxError, TypeError, ValueError, subprocess.CalledProcessError):
            continue
        if before == after:
            ignored.add(path)
    return ignored


def selected_jobs(changes, impact, *, pull_request=False, rust_routing=()):
    if not changes or impact["reason"].startswith("classification unavailable"):
        return JOBS.copy(), "unavailable change range"
    paths = {path for path in changes if not ci_docs.is_document(path)}
    if not paths:
        return set(), "documentation"
    semantics = impact.get("semantic", {})
    jobs = WIRE.copy() if impact.get("backend_dependencies") else set()
    paths.difference_update(path for path in validation_scope.CI_ROUTING if changes.get(path) == "M")
    paths.difference_update(path for path, kind in semantics.items() if kind in {"ci-routing", "workflow-steps"})
    paths.difference_update(rust_routing)
    if not paths:
        return jobs, "host workflow and routing contracts"
    paths.difference_update(path for path in GO_HOST_TOOLS if changes.get(path) == "M")
    if not paths:
        return jobs, "Go host tooling"
    if paths <= EXAMPLE_DEPENDENCIES and all(semantics.get(path) == "package-dependency" for path in paths):
        jobs.add("example_lock")
    if "release-host" in impact.get("fixture_contracts", ()):
        jobs.add("release_host")
        paths.difference_update(path for path in validation_scope.RELEASE_HOST if changes.get(path) == "M")
    if semantics.get(DART_WORKFLOW) == "setup-dart":
        # The standard Dart, minimum-version and hosted-archive jobs invoke
        # this action. Flutter-owned jobs use a separate installation.
        jobs.update(("parent", "offline", "full"))
    paths.difference_update(path for path, kind in semantics.items() if kind != "package-dependency")
    if not paths:
        reason = "release host contracts" if "release_host" in jobs else "verified dependency and Action consumers"
        return jobs, reason

    # Keep exact-source physical evidence, distribution tools and isolated
    # package tests separate from app-source changes selected for simulators.
    for path in sorted(paths.copy()):
        if path.startswith("sdks/dart/example/android/"):
            jobs.add("android")
        elif path.startswith("sdks/dart/example/ios/") or path in IOS_HARNESS:
            jobs.add("ios")
        elif path.startswith("sdks/dart/example/evidence/"):
            jobs.update(WIRE | {"full"})
        elif path == "sdks/dart/.pubignore" or path in validation_scope.RELEASE_ARCHIVE:
            jobs.update({"parent", "offline", "full"})
        elif "/test/support/" in path or path.endswith("/test/real_wire_test.dart"):
            # Host integration and multiple packages import these fixtures.
            # Keep their normal package closure, including SQLite and example.
            continue
        elif path.startswith("sdks/dart/test/"):
            jobs.update({"parent", "full"})
        elif path.startswith("sdks/dart/offline/test/"):
            jobs.update({"offline", "full"})
        elif path.startswith("sdks/dart/offline_sqlite/test/"):
            jobs.add("sqlite")
        else:
            continue
        paths.remove(path)
    for path in sorted(paths.intersection(HOST_FIXTURES)):
        jobs.update(HOST_FIXTURES[path])
        paths.remove(path)
    if not paths:
        return jobs, "package tests, archive or fixture consumers"
    # Release tools, tests, fixtures and action pins above have more precise
    # consumers. Apply the shared module map to the remaining inputs so that
    # adding an unrelated file cannot broaden a known test-only change.
    residual = validation_scope.affected(
        {p: changes[p] for p in paths}, {p: semantics[p] for p in paths if p in semantics}
    )
    if residual["full"]:
        return jobs | JOBS, "shared or unclassified inputs"

    reason = "affected modules and SDK consumers"
    if "server" in residual["go_modules"] or "controlled-native-provider" in residual["fixture_contracts"]:
        if pull_request and all(path.startswith(CORE_STORAGE) and path.endswith(".go") for path in paths):
            jobs.update(WIRE - {"sqlite"})
            if "sqlite" not in jobs:
                reason = "Core storage wire checks with SQLite deferred to main"
        else:
            jobs.update(WIRE)
    for family in residual["families"]:
        if family in {"dart", "offline", "sqlite", "example"}:
            if family == "example":
                jobs.update(MOBILE)
            else:
                jobs.add("parent" if family == "dart" else family)
            jobs.add("full")
    if "example" in residual["families"] and any(path.startswith("sdks/dart/example/") for path in paths):
        # The SQLite real-wire job also runs the maintained example application.
        jobs.add("sqlite")
    return jobs, reason


def resource_profile(event, ref):
    if event == "push" and re.fullmatch(r"refs/tags/sdks/dart/v[0-9]+\.[0-9]+\.[0-9]+", ref):
        return "parent-contracts"
    if event == "push" and re.fullmatch(r"refs/tags/sdks/dart/offline/v[0-9]+\.[0-9]+\.[0-9]+", ref):
        return "full"
    return "unit-contracts"


def main():
    env = dict(os.environ)
    jobs, reason = JOBS.copy(), "release, manual run, or unavailable change range"
    docs_only = evidence_only = False
    try:
        revisions = ci_docs.change_range(env)
        if revisions is not None:
            paths = evidence_only_pr.changed_files(*revisions)
            docs_only = ci_docs.documentation_only(list(paths))
            evidence_only = env["GITHUB_EVENT_NAME"] == "pull_request" and evidence_only_pr.is_candidate(paths)
            if docs_only or evidence_only:
                jobs, reason = set(), "documentation or physical evidence"
            else:
                rust_routing = verified_rust_routing(revisions, paths)
                impact = validation_scope.classify_revisions(Path.cwd(), *revisions, ignore_modified=GO_HOST_TOOLS | rust_routing)
                jobs, reason = selected_jobs(paths, impact, pull_request=env["GITHUB_EVENT_NAME"] == "pull_request",
                                             rust_routing=rust_routing)
    except (KeyError, UnicodeError, ValueError, OSError, subprocess.CalledProcessError):
        jobs, reason = JOBS.copy(), "unavailable change range"
        docs_only = evidence_only = False
    if docs_only:
        ci_docs.validate(revisions)

    profile = resource_profile(env["GITHUB_EVENT_NAME"], env["GITHUB_REF"])
    flags = {name: name in jobs for name in sorted(JOBS | {"release_host", "example_lock"})}
    flags.update(evidence_only=evidence_only, docs_only=docs_only)
    output = f"resource_profile={profile}\n" + "".join(
        f"{name}={str(selected).lower()}\n" for name, selected in flags.items()
    )
    with Path(env["GITHUB_OUTPUT"]).open("a", encoding="utf-8") as stream:
        stream.write(output)
    with Path(env["GITHUB_STEP_SUMMARY"]).open("a", encoding="utf-8") as stream:
        print(f"Dart jobs ({reason}): {', '.join(sorted(jobs)) or 'none'}. "
              f"Resource profile: {profile}.", file=stream)
    print(output, end="")


if __name__ == "__main__":
    main()
