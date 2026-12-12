"""Synthetic gate contracts; these fixtures never qualify native SDK execution."""

import copy
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import current_sdk4_gate as gate
from git_test_fixture import synchronous_git_maintenance
from local_gate_plan import steps
from local_gate_session import ordinary_environment


ROOT = Path(__file__).resolve().parents[2]


def events(tests=None, kind=gate.CONFIGURED_SOURCE_INTEGRATION):
    if tests is None:
        tests = gate.required_tests(kind)[1:]
    result = [
        {"Action": "run", "Test": gate.ROOT_TEST},
        {
            "Action": "output",
            "Test": gate.ROOT_TEST,
            "Output": gate.NATIVE_MARKER if kind == gate.CONFIGURED_SOURCE_INTEGRATION else gate.FIXTURE_MARKER,
        },
    ]
    constructor_sequence = [(i, mode) for mode in ("fresh", "resume") for i in (1, 2, 3)]
    result += [
        {
            "Action": "output",
            "Test": gate.ROOT_TEST,
            "Output": f"current_constructor node={i} mode={mode} passed=true",
        }
        for i, mode in constructor_sequence
    ]
    for name in tests:
        result.append({"Action": "run", "Test": name})
        if kind == gate.CONFIGURED_SOURCE_INTEGRATION and name == gate.ENROLLED_RECEIPT_COHORT:
            result.extend(
                {
                    "Action": "output",
                    "Test": name,
                    "Output": f"    current_security_gate_test.go:620: current_data_author node={node} "
                              f"origin={node:032x} certificate={'a' * 64} roster={'b' * 64} "
                              f"receipt_epoch={'c' * 32} receipt_policy={'d' * 64}\n",
                }
                for node in (1, 2, 3)
            )
        result.append({"Action": "pass", "Test": name})
    if kind == gate.FUNCTIONAL_VALIDATION:
        result.append(
            {
                "Action": "output",
                "Test": gate.ROOT_TEST,
                "Output": "current_constructor node=2 mode=resume passed=true",
            }
        )
    if kind == gate.CONFIGURED_SOURCE_INTEGRATION:
        result += [
            {
                "Action": "output",
                "Test": gate.CONFIGURED_SOURCE_INTEGRATION_CASES[-1],
                "Output": f"source_acquisition phase={phase} node={i} attempts=1 writes=1 installations=1 in_flight=false failed=false denied=false",
            }
            for phase in ("init", "resume") for i in (1, 2, 3)
        ]
    result += [{"Action": "pass", "Test": gate.ROOT_TEST}, {"Action": "pass"}]
    return [{"Package": gate.PACKAGE, **record} for record in result]


def mechanism_events():
    return [
        {"Package": gate.MECHANISM_PACKAGE, "Action": action, "Test": name}
        for name in gate.MECHANISM_TESTS
        for action in ("run", "pass")
    ] + [{"Package": gate.MECHANISM_PACKAGE, "Action": "pass"}]


def workflow_job(name, job):
    text = (ROOT / f".github/workflows/{name}.yml").read_text()
    return re.search(rf"(?ms)^  {job}:\n(.*?)(?=^  [\w-]+:|\Z)", text).group(1)


class SDK4ReceiptTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / "source"
        self.evidence = Path(self.temp.name) / "evidence"
        self.root.mkdir()
        self.evidence.mkdir()
        script = self.root / ".github/scripts/current_sdk4_gate.py"
        script.parent.mkdir(parents=True)
        script.write_bytes(Path(gate.__file__).read_bytes())
        (self.root / "go.work").write_text("go 1.27.3\n")
        self.git("init", "-q")
        synchronous_git_maintenance(self.root)
        self.git("config", "user.name", "Fixture")
        self.git("config", "user.email", "fixture@example.test")
        self.git("add", ".")
        self.git("commit", "-qm", "fixture")
        self.source = gate.snapshot(self.root)
        self.configure(gate.CONFIGURED_SOURCE_INTEGRATION)

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.root, stderr=subprocess.STDOUT)

    def write_events(self, records, name="events.jsonl"):
        (self.evidence / name).write_text("".join(json.dumps(record) + "\n" for record in records))

    def configure(self, kind):
        self.kind = kind
        self.runtime = {
            "proof": gate.proof_contract(kind),
            "native_environment": {"system": "synthetic-test"},
            "environment": gate.execution_environment(kind).copy(),
            "source_config_sha256": "a" * 64,
            "tools": {
                name: {"version": "synthetic", "selected_sha256": "b" * 64}
                for name in ("go", "bun", "dart", "cargo", "rustc")
            },
        }
        self.write_events(events(kind=kind))
        for name in gate.log_names(kind):
            if not (self.evidence / name).exists():
                (self.evidence / name).write_bytes(b"")
        self.receipt = {
            "schema": gate.RECEIPT_SCHEMA,
            "proof": gate.proof_contract(kind),
            "status": "PASS",
            "exit": 0,
            "source": self.source,
            "runner_sha256": gate.sha(Path(gate.__file__).read_bytes()),
            "runtime": self.runtime,
            "command": gate.command(kind),
            "executed_tests": list(gate.required_tests(kind)),
        }
        if kind == gate.CONFIGURED_SOURCE_INTEGRATION:
            self.receipt["acquisition"] = gate.acquisition_counts(self.evidence / "events.jsonl")
            self.receipt["data_author_cohort"] = gate.enrolled_receipt_cohort(self.evidence / "events.jsonl")
        else:
            self.write_events(mechanism_events(), "mechanism-events.jsonl")
            self.receipt["mechanism"] = {
                "command": gate.mechanism_command(),
                "exit": 0,
                "executed_tests": list(gate.MECHANISM_TESTS),
            }
        self.save()

    def save(self):
        self.receipt["observed"] = gate.observed_execution(self.evidence)
        self.receipt["logs"] = {
            name: gate.sha((self.evidence / name).read_bytes())
            for name in gate.log_names(self.kind)
        }
        data = gate.encoded(self.receipt)
        (self.evidence / "receipt.json").write_bytes(data)
        self.trusted_digest = gate.sha(data)

    def verify(self, kind=None):
        return gate.verify(
            self.root, self.evidence, self.source["head"], self.trusted_digest, kind or self.kind
        )

    def test_complete_distinct_contracts_and_old_schema_refusal(self):
        for kind, contract in (
            (gate.FUNCTIONAL_VALIDATION, "functional-full-v5"),
            (gate.CONFIGURED_SOURCE_INTEGRATION, "source-cohort-v6"),
        ):
            self.configure(kind)
            self.assertEqual(self.receipt["proof"]["case_contract"], contract)
            self.assertEqual(self.verify()["executed_tests"], list(gate.required_tests(kind)))
            self.receipt["schema"] = 2
            self.save()
            with self.assertRaisesRegex(ValueError, "not successful"):
                self.verify()
        self.assertNotIn(gate.RETAINED_ROOT_TESTS[0], gate.required_tests(gate.CONFIGURED_SOURCE_INTEGRATION))
        self.assertIn(gate.SCOPED_TEST, gate.required_tests(gate.FUNCTIONAL_VALIDATION))

    def test_old_case_contracts_cannot_qualify_the_explicit_init_resume_lifecycle(self):
        for kind, retired in (
            (gate.FUNCTIONAL_VALIDATION, "functional-full-v3"),
            (gate.CONFIGURED_SOURCE_INTEGRATION, "source-cohort-v5"),
        ):
            self.configure(kind)
            self.receipt["proof"]["case_contract"] = retired
            self.receipt["runtime"]["proof"]["case_contract"] = retired
            self.save()
            with self.assertRaisesRegex(ValueError, "proof kind/build/source mismatch"):
                self.verify()

    def test_descriptive_names_reject_retired_cli_and_receipt_kinds(self):
        self.assertEqual(
            gate.PROOF_KINDS,
            ("functional-validation", "configured-source-integration"),
        )
        for kind, retired in zip(gate.PROOF_KINDS, ("F", "Q")):
            with self.subTest(kind=kind):
                for selector in (gate.proof_contract, gate.required_tests, gate.log_names):
                    with self.assertRaisesRegex(ValueError, "unknown proof kind"):
                        selector(retired)
                self.configure(kind)
                self.receipt["proof"]["kind"] = retired
                self.save()
                with self.assertRaisesRegex(ValueError, "proof kind"):
                    self.verify()
                rejected = subprocess.run(
                    [sys.executable, "-B", str(Path(gate.__file__)), "run",
                     "--evidence", str(self.evidence / "not-created"),
                     "--proof-kind", retired],
                    capture_output=True, text=True,
                )
                self.assertEqual(rejected.returncode, 2)
                self.assertIn("invalid choice", rejected.stderr)
                self.assertFalse((self.evidence / "not-created").exists())

    def test_combined_cli_preserves_two_distinct_named_evidence_directories(self):
        combined = self.evidence / "combined"
        args = ["current_sdk4_gate.py", "run", "--root", str(self.root),
                "--evidence", str(combined), "--with-functional-validation"]
        with patch.object(sys, "argv", args), patch.object(gate, "run") as run:
            gate.main()
        self.assertEqual(
            run.call_args_list,
            [unittest.mock.call(self.root.resolve(), combined.resolve() / "functional-validation", None,
                                "functional-validation"),
             unittest.mock.call(self.root.resolve(), combined.resolve() / "configured-source-integration", None,
                                "configured-source-integration")],
        )
        with patch.object(sys, "argv", args + ["--proof-kind", "functional-validation"]), \
                patch.object(gate, "run") as run:
            with self.assertRaises(SystemExit):
                gate.main()
            run.assert_not_called()
        rejected = subprocess.run(
            [sys.executable, "-B", str(Path(gate.__file__)), "run",
             "--evidence", str(combined), "--with-mechanism"],
            capture_output=True, text=True,
        )
        self.assertEqual(rejected.returncode, 2)
        self.assertIn("unrecognized arguments", rejected.stderr)

    def test_cli_failure_names_the_active_proof_kind(self):
        cases = (
            ("functional-first", ["--with-functional-validation"],
             [ValueError("fixture failure")], [gate.FUNCTIONAL_VALIDATION]),
            ("configured-after-functional", ["--with-functional-validation"],
             [None, ValueError("fixture failure")],
             [gate.FUNCTIONAL_VALIDATION, gate.CONFIGURED_SOURCE_INTEGRATION]),
            ("standalone-functional", ["--proof-kind", gate.FUNCTIONAL_VALIDATION],
             [ValueError("fixture failure")], [gate.FUNCTIONAL_VALIDATION]),
            ("standalone-configured", [], [ValueError("fixture failure")],
             [gate.CONFIGURED_SOURCE_INTEGRATION]),
        )
        for name, options, outcomes, kinds in cases:
            args = ["current_sdk4_gate.py", "run", "--root", str(self.root),
                    "--evidence", str(self.evidence / name), *options]
            with self.subTest(name=name), patch.object(sys, "argv", args), \
                    patch.object(gate, "run", side_effect=outcomes) as run, \
                    patch.object(sys, "stderr", new_callable=io.StringIO) as stderr:
                with self.assertRaises(SystemExit) as stopped:
                    gate.main()
                self.assertEqual(stopped.exception.code, 1)
                self.assertEqual(stderr.getvalue(), f"FAIL current authority {kinds[-1]}: fixture failure\n")
                self.assertEqual([call.args[3] for call in run.call_args_list], kinds)

    def test_standalone_functional_cli_stops_after_its_one_complete_run(self):
        args = ["current_sdk4_gate.py", "run", "--root", str(self.root), "--expected-head", self.source["head"],
                "--proof-kind", gate.FUNCTIONAL_VALIDATION, "--evidence", str(self.evidence / "functional-only")]
        with patch.object(sys, "argv", args), patch.object(gate, "run") as run:
            gate.main()
        run.assert_called_once_with(self.root.resolve(), (self.evidence / "functional-only").resolve(),
                                    self.source["head"], gate.FUNCTIONAL_VALIDATION)

    def test_missing_skip_fail_duplicate_body_and_constructor_refuse(self):
        for kind in (gate.FUNCTIONAL_VALIDATION, gate.CONFIGURED_SOURCE_INTEGRATION):
            self.configure(kind)
            complete = events(kind=kind)
            variants = [
                [],
                complete + [complete[0]],
                [r for r in complete if r.get("Action") != "output"],
            ]
            for name in gate.required_tests(kind):
                variants.append([r for r in complete if r.get("Test") != name])
                for action in ("skip", "fail"):
                    variants.append(
                        [
                            {**r, "Action": action}
                            if r.get("Test") == name and r["Action"] == "pass"
                            else r
                            for r in complete
                        ]
                    )
            for records in variants:
                self.write_events(records)
                self.save()
                with self.assertRaises(ValueError):
                    self.verify()

    def test_source_integration_counts_are_complete_bounded_and_not_lossy_trace_inferences(self):
        complete = events()
        count = [r for r in complete if "source_acquisition" in r.get("Output", "")]
        self.assertEqual(
            [(r["phase"], r["node"]) for r in self.receipt["acquisition"]],
            [(phase, node) for phase in ("init", "resume") for node in (1, 2, 3)],
        )
        variants = [
            [r for r in complete if r not in count],
            complete + [count[0]],
            [r for r in complete if r not in count[:3]],
            [r for r in complete if r not in count[3:]],
            complete + [{**count[0], "Output": "source_acquisition malformed"}],
            complete + [{**count[0], "Output": count[0]["Output"] + " " + count[0]["Output"]}],
            complete + [{**count[0], "Test": gate.ROOT_TEST}],
        ]
        reordered = list(complete)
        first, second = (reordered.index(row) for row in count[:2])
        reordered[first], reordered[second] = reordered[second], reordered[first]
        variants.append(reordered)
        variants.extend([r for r in complete if r is not missing] for missing in count)
        for old, new in (
            ("attempts=1", "attempts=5"),
            ("attempts=1", "attempts=0"),
            ("in_flight=false", "in_flight=true"),
            ("failed=false", "failed=true"),
            ("denied=false", "denied=true"),
            ("installations=1", "installations=0"),
            ("installations=1", "installations=2"),
            ("writes=1", "writes=0"),
            ("writes=1", "writes=2"),
            ("phase=init", "phase=resume"),
            ("phase=init", "phase=unknown"),
            ("phase=init ", ""),
            ("node=1", "node=4"),
            ("attempts=1", "attempts=invalid"),
            ("denied=false", "denied=invalid"),
        ):
            variants.append(
                [
                    {**r, "Output": r.get("Output", "").replace(old, new)} if r in count else r
                    for r in complete
                ]
            )
        for records in variants:
            self.write_events(records)
            self.save()
            with self.assertRaises(ValueError):
                self.verify()

    def test_proof_source_build_environment_and_command_mismatch_refuse(self):
        for kind in (gate.FUNCTIONAL_VALIDATION, gate.CONFIGURED_SOURCE_INTEGRATION):
            self.configure(kind)
            original = copy.deepcopy(self.receipt)
            for field, value in (
                ("proof", gate.proof_contract(gate.CONFIGURED_SOURCE_INTEGRATION if kind == gate.FUNCTIONAL_VALIDATION else gate.FUNCTIONAL_VALIDATION)),
                ("command", [x for x in original["command"] if x != "-count=1"]),
                ("runner_sha256", "0" * 64),
            ):
                self.receipt = copy.deepcopy(original)
                self.receipt[field] = value
                self.save()
                with self.assertRaises(ValueError):
                    self.verify()
            for field in ("environment", "tools", "source_config_sha256", "native_environment"):
                self.receipt = copy.deepcopy(original)
                self.receipt["runtime"].pop(field)
                self.save()
                with self.assertRaises(ValueError):
                    self.verify()

    def test_source_integration_budget_sums_initialization_and_resume_owners(self):
        complete = events()
        bounded = [
            {**r, "Output": r.get("Output", "").replace("attempts=1", "attempts=2").replace("writes=1", "writes=2")}
            if "source_acquisition" in r.get("Output", "") else r
            for r in complete
        ]
        self.write_events(bounded)
        counts = gate.acquisition_counts(self.evidence / "events.jsonl")
        self.assertEqual(sum(row["attempts"] for row in counts), 12)
        self.assertEqual(sum(row["writes"] for row in counts), 12)
        self.receipt["acquisition"] = counts
        self.save()
        self.assertEqual(self.verify()["acquisition"], counts)
        for phase in ("init", "resume"):
            for field in ("attempts", "writes"):
                records = copy.deepcopy(bounded)
                selected = next(r for r in records if f"source_acquisition phase={phase} node=1 " in r.get("Output", ""))
                selected["Output"] = selected["Output"].replace("attempts=2", "attempts=3")
                if field == "writes":
                    selected["Output"] = selected["Output"].replace("writes=2", "writes=3")
                self.write_events(records)
                self.save()
                with self.assertRaisesRegex(ValueError, "source acquisition budget exceeded"):
                    self.verify()

    def test_source_integration_counts_allow_go_test_subtest_output(self):
        records = events()
        budget = gate.CONFIGURED_SOURCE_INTEGRATION_CASES[-1]
        records.extend(
            {"Package": gate.PACKAGE, "Action": "output", "Test": budget, "Output": output}
            for output in (f"=== RUN   {budget}\n", f"--- PASS: {budget} (0.00s)\n")
        )
        self.write_events(records)
        self.save()
        self.assertEqual(self.verify()["acquisition"], self.receipt["acquisition"])

    def test_source_integration_requires_matching_native_receipt_members(self):
        complete = events()
        author = next(i for i, row in enumerate(complete) if "current_data_author node=3 " in row.get("Output", ""))
        cases = (
            ("missing", None, None, "three distinct Origins"),
            ("repeat origin", f"{3:032x}", f"{2:032x}", "three distinct Origins"),
            ("other certificate", "a" * 64, "e" * 64, "disagrees on certificate"),
            ("other roster", "b" * 64, "e" * 64, "disagrees on roster"),
            ("other epoch", "c" * 32, "e" * 32, "disagrees on receipt_epoch"),
            ("other policy", "d" * 64, "e" * 64, "disagrees on receipt_policy"),
            ("zero digest", "d" * 64, "0" * 64, "empty enrolled Receipt"),
        )
        for name, original, replacement, error in cases:
            with self.subTest(name=name):
                records = [row.copy() for row in complete]
                if original is None:
                    del records[author]
                else:
                    records[author]["Output"] = records[author]["Output"].replace(original, replacement)
                self.write_events(records)
                self.save()
                with self.assertRaisesRegex(ValueError, error):
                    self.verify()
        self.write_events(complete + [complete[author]])
        self.save()
        with self.assertRaisesRegex(ValueError, "evidence context"):
            self.verify()
        self.write_events(complete)
        self.receipt["data_author_cohort"] = self.receipt["data_author_cohort"][:2]
        self.save()
        with self.assertRaisesRegex(ValueError, "cohort evidence mismatch"):
            self.verify()

    def test_functional_validation_requires_all_public_bodies_after_sdk4_in_the_same_cohort(self):
        self.configure(gate.FUNCTIONAL_VALIDATION)
        complete = events(kind=gate.FUNCTIONAL_VALIDATION)
        # Independent of the producer's inventory: reproduce the old SDK4-only
        # receipt, even with a successful separate export cohort alongside it.
        public = (ROOT / "tests/integration/current_security_gate_test.go").read_text()
        names = re.findall(r'runCase\("([^"]+)"', public)
        names += ["active export grant revocation"]
        expected = {f"{gate.ROOT_TEST}/{name.replace(' ', '_')}" for name in names}
        self.assertEqual(len(expected), 14)
        self.assertEqual(set(gate.FUNCTIONAL_VALIDATION_CASES), expected)
        self.assertEqual(len(gate.FUNCTIONAL_VALIDATION_PROTOCOLS), 5)
        omitted = expected | set(gate.FUNCTIONAL_VALIDATION_PROTOCOLS)
        self.write_events([r for r in complete if r.get("Test") not in omitted])
        self.write_events(
            events((f"{gate.ROOT_TEST}/active_export_grant_revocation",), gate.FUNCTIONAL_VALIDATION),
            "export-events.jsonl",
        )
        self.save()
        with self.assertRaisesRegex(ValueError, "absent, duplicated or incomplete"):
            self.verify()
        self.assertNotIn("export-events.jsonl", gate.log_names(gate.FUNCTIONAL_VALIDATION))

    def test_global_edge_mode_and_restart_are_mandatory_only_in_the_controlled_cohort(self):
        required = gate.required_tests(gate.FUNCTIONAL_VALIDATION)
        cases = (
            f"{gate.ROOT_TEST}/global_Edge_mode_shared_across_the_current_cohort",
            gate.FUNCTIONAL_VALIDATION_EDGE_RESTART,
            "TestAuth_OIDCReadWriteTypedResourcesRealConnect",
            "TestAuth_OIDCBrowserEnrollmentRealConnect",
            "TestAuth_OIDCVerifiedEmailBrowserRealConnect",
        )
        self.configure(gate.FUNCTIONAL_VALIDATION)
        complete = events(kind=gate.FUNCTIONAL_VALIDATION)
        for name in cases:
            with self.subTest(name=name):
                self.assertEqual(required.count(name), 1)
                self.assertNotIn(name, gate.required_tests(gate.CONFIGURED_SOURCE_INTEGRATION))
                self.write_events([row for row in complete if row.get("Test") != name])
                self.save()
                with self.assertRaisesRegex(ValueError, "absent, duplicated or incomplete"):
                    self.verify()
        self.assertEqual(len(gate.CONFIGURED_SOURCE_INTEGRATION_CASES), 8)

    def test_functional_validation_requires_actual_export_and_mechanism_bodies(self):
        for logfile, name in (
            ("events.jsonl", f"{gate.ROOT_TEST}/active_export_grant_revocation"),
            ("mechanism-events.jsonl", gate.MECHANISM_TESTS[0]),
        ):
            self.configure(gate.FUNCTIONAL_VALIDATION)
            complete = [
                json.loads(line) for line in (self.evidence / logfile).read_text().splitlines()
            ]
            for records in (
                [],
                [r for r in complete if r.get("Test") != name],
                complete + [complete[0]],
            ):
                self.write_events(records, logfile)
                self.save()
                with self.assertRaises(ValueError):
                    self.verify()
        self.configure(gate.FUNCTIONAL_VALIDATION)
        with self.assertRaisesRegex(ValueError, "proof kind"):
            self.verify(gate.CONFIGURED_SOURCE_INTEGRATION)

    def test_functional_validation_selects_both_receipt_probe_parents_and_requires_edge_add_body(self):
        parents = (
            "TestReceiptProbeFourFamilies_RealConnectWire",
            "TestReceiptProbeProtectedEdgeAddIntent_RealConnectWire",
        )
        child = "TestReceiptProbeFourFamilies_RealConnectWire/receipt_edge_add"
        self.assertEqual(gate.RECEIPT_PROBE_TESTS, parents)
        self.assertEqual(gate.RECEIPT_PROBE_EDGE_ADD_TEST, child)
        command = gate.command(gate.FUNCTIONAL_VALIDATION)
        selector = command[command.index("-run") + 1]
        required = gate.required_tests(gate.FUNCTIONAL_VALIDATION)
        for parent in parents:
            self.assertEqual(gate.RETAINED_ROOT_TESTS.count(parent), 1)
            self.assertIsNotNone(re.fullmatch(selector, parent))
            self.assertEqual(required.count(parent), 1)
        self.assertEqual(required.count(child), 1)
        self.assertIn("-tags=lantern_test_time", command)
        self.configure(gate.FUNCTIONAL_VALIDATION)
        verified = self.verify()
        for name in (*parents, child):
            self.assertIn(name, verified["executed_tests"])

    def test_functional_validation_refuses_missing_skipped_failed_or_incomplete_receipt_edge_add(self):
        self.configure(gate.FUNCTIONAL_VALIDATION)
        child = "TestReceiptProbeFourFamilies_RealConnectWire/receipt_edge_add"
        complete = events(kind=gate.FUNCTIONAL_VALIDATION)
        run = {"Package": gate.PACKAGE, "Action": "run", "Test": child}
        passed = {"Package": gate.PACKAGE, "Action": "pass", "Test": child}
        variants = [
            ("missing child despite passing parents", [r for r in complete if r.get("Test") != child]),
            ("run without pass", [r for r in complete if r != passed]),
            ("pass without run", [r for r in complete if r != run]),
            ("duplicate run", complete + [run]),
            ("duplicate pass", complete + [passed]),
            ("duplicate complete body", complete + [run, passed]),
        ]
        for action in ("skip", "fail"):
            variants.append(
                (
                    action,
                    [{**r, "Action": action} if r == passed else r for r in complete],
                )
            )
        for label, records in variants:
            with self.subTest(label=label):
                self.write_events(records)
                self.save()
                reason = "failed/skipped" if label in ("skip", "fail") else "absent, duplicated or incomplete"
                with self.assertRaisesRegex(ValueError, reason):
                    self.verify()

    def test_configured_source_does_not_select_or_require_receipt_probe_execution(self):
        parents = (
            "TestReceiptProbeFourFamilies_RealConnectWire",
            "TestReceiptProbeProtectedEdgeAddIntent_RealConnectWire",
        )
        child = "TestReceiptProbeFourFamilies_RealConnectWire/receipt_edge_add"
        command = gate.command(gate.CONFIGURED_SOURCE_INTEGRATION)
        selector = command[command.index("-run") + 1]
        self.assertEqual(selector, "^(TestCurrentSecurityPublicNativeGate)$")
        self.assertNotIn("-tags=lantern_test_time", command)
        required = gate.required_tests(gate.CONFIGURED_SOURCE_INTEGRATION)
        self.assertEqual(required, (gate.ROOT_TEST, *gate.SDK_TESTS, *gate.CONFIGURED_SOURCE_INTEGRATION_CASES))
        for name in (*parents, child):
            self.assertIsNone(re.fullmatch(selector, name))
            self.assertNotIn(name, required)
        self.configure(gate.CONFIGURED_SOURCE_INTEGRATION)
        self.assertEqual(self.verify()["executed_tests"], list(required))

    def test_functional_validation_requires_the_intact_resume_and_source_integration_forbids_an_extra_owner(self):
        for kind in (gate.FUNCTIONAL_VALIDATION, gate.CONFIGURED_SOURCE_INTEGRATION):
            self.configure(kind)
            complete = events(kind=kind)
            constructors = [r for r in complete if "current_constructor" in r.get("Output", "")]
            self.assertEqual(
                [r["Output"] for r in constructors],
                [f"current_constructor node={node} mode={mode} passed=true"
                 for mode in ("fresh", "resume") for node in (1, 2, 3)]
                + (["current_constructor node=2 mode=resume passed=true"]
                   if kind == gate.FUNCTIONAL_VALIDATION else []),
            )
            for row in constructors:
                for replacement in (
                    None,
                    {**row, "Output": row["Output"].replace("true", "false")},
                ):
                    records = [r for r in complete if r is not row]
                    if replacement is not None:
                        records.append(replacement)
                    self.write_events(records)
                    self.save()
                    with self.assertRaises(ValueError):
                        self.verify()
            self.write_events(complete + [constructors[-1]])
            self.save()
            with self.assertRaises(ValueError):
                self.verify()
            for output in (
                "current_constructor node=1 mode=unknown passed=true",
                "current_constructor node=invalid mode=resume passed=true",
            ):
                self.write_events(complete + [{**constructors[0], "Output": output}])
                self.save()
                with self.assertRaisesRegex(ValueError, "invalid per-owner constructor"):
                    self.verify()
            reordered = list(complete)
            first, second = (reordered.index(row) for row in constructors[:2])
            reordered[first], reordered[second] = reordered[second], reordered[first]
            self.write_events(reordered)
            self.save()
            with self.assertRaisesRegex(ValueError, "required per-owner constructor"):
                self.verify()

    def test_receipt_logs_exact_source_and_trusted_digest_are_bound(self):
        with self.assertRaisesRegex(ValueError, "untrusted"):
            gate.verify(self.root, self.evidence, self.source["head"], "")
        (self.evidence / "receipt.json").write_text("{}")
        with self.assertRaisesRegex(ValueError, "untrusted"):
            self.verify()
        self.save()
        (self.evidence / "events.jsonl").write_text("")
        with self.assertRaisesRegex(ValueError, "log mismatch"):
            self.verify()
        self.configure(gate.CONFIGURED_SOURCE_INTEGRATION)
        for key in ("head", "tree", "tracked_inputs_sha256"):
            self.receipt["source"] = {**self.source, key: "0" * len(self.source[key])}
            self.save()
            with self.assertRaisesRegex(ValueError, "another candidate"):
                self.verify()
        self.receipt["source"] = self.source
        self.save()
        (self.root / "go.work").write_text("go 1.27.4\n")
        with self.assertRaisesRegex(ValueError, "clean"):
            self.verify()

    def test_runner_source_integration_uses_one_cohort_and_retains_failure(self):
        for failure in (False, True):
            evidence = Path(self.temp.name) / f"run-configured-source-integration-{failure}"

            def execute(cmd, **kwargs):
                self.assertEqual(cmd, gate.command(gate.CONFIGURED_SOURCE_INTEGRATION))
                for key, value in gate.CONFIGURED_SOURCE_INTEGRATION_ENVIRONMENT.items():
                    self.assertEqual(kwargs["env"][key], value)
                records = events()
                if failure:
                    records[-1]["Action"] = "fail"
                for record in records:
                    kwargs["stdout"].write((json.dumps(record) + "\n").encode())
                return subprocess.CompletedProcess(cmd, 1 if failure else 0)

            with (
                patch.dict(os.environ, ordinary_environment(os.environ), clear=True),
                patch.object(gate, "snapshot", return_value=self.source),
                patch.object(gate, "environment", return_value=self.runtime),
                patch.object(gate.subprocess, "run", side_effect=execute) as run,
            ):
                if failure:
                    with self.assertRaises(ValueError):
                        gate.run(self.root, evidence)
                else:
                    gate.run(self.root, evidence)
                self.assertEqual(run.call_count, 1)
            receipt = json.loads((evidence / "receipt.json").read_text())
            self.assertNotIn("export", receipt)
            self.assertEqual(receipt["status"], "FAIL" if failure else "PASS")

    def test_runner_functional_validation_keeps_mechanism_full_behavior_and_export(self):
        self.configure(gate.FUNCTIONAL_VALIDATION)
        evidence = Path(self.temp.name) / "run-functional-validation"
        calls = []

        def execute(cmd, **kwargs):
            expected = (
                gate.mechanism_command(),
                gate.command(gate.FUNCTIONAL_VALIDATION),
            )[len(calls)]
            self.assertEqual(cmd, expected)
            for key, value in gate.FUNCTIONAL_VALIDATION_ENVIRONMENT.items():
                self.assertEqual(kwargs["env"][key], value)
            records = (mechanism_events(), events(kind=gate.FUNCTIONAL_VALIDATION))[len(calls)]
            calls.append(cmd)
            for record in records:
                kwargs["stdout"].write((json.dumps(record) + "\n").encode())
            return subprocess.CompletedProcess(cmd, 0)

        with (
            patch.dict(os.environ, ordinary_environment(os.environ), clear=True),
            patch.object(gate, "snapshot", return_value=self.source),
            patch.object(gate, "environment", return_value=self.runtime),
            patch.object(gate.subprocess, "run", side_effect=execute),
        ):
            gate.run(self.root, evidence, kind=gate.FUNCTIONAL_VALIDATION)
        self.assertEqual(len(calls), 2)
        self.assertNotIn("export", json.loads((evidence / "receipt.json").read_text()))

    def test_ineligible_environment_never_starts_a_native_process(self):
        evidence = Path(self.temp.name) / "failed-environment"
        with (
            patch.object(gate, "snapshot", return_value=self.source),
            patch.object(gate, "environment", side_effect=ValueError("source unavailable")),
            patch.object(gate.subprocess, "run") as execute,
        ):
            with self.assertRaisesRegex(ValueError, "source unavailable"):
                gate.run(self.root, evidence)
            execute.assert_not_called()

    def test_unsupported_platform_missing_tools_or_substitute_binary_refuse(self):
        with patch.object(gate.platform, "system", return_value="Windows"):
            with self.assertRaisesRegex(ValueError, "unsupported native"):
                gate.environment(self.root, {})
        with (
            patch.object(gate.platform, "system", return_value="Linux"),
            patch.object(gate.platform, "machine", return_value="x86_64"),
            patch.object(gate.shutil, "which", return_value=None),
        ):
            with self.assertRaisesRegex(ValueError, "tool missing"):
                gate.environment(self.root, {})
            with self.assertRaisesRegex(ValueError, "unsupported qualification override"):
                gate.environment(self.root, {"GOFLAGS": "-overlay=foreign"})
            for kind in gate.PROOF_KINDS:
                with self.assertRaisesRegex(ValueError, "LANTERN_CURRENT_CONTROLLED_RECEIPT_COHORT"):
                    gate.environment(self.root, {"LANTERN_CURRENT_CONTROLLED_RECEIPT_COHORT": "1"}, kind)


class SDK4WiringTest(unittest.TestCase):
    def test_stable_branch_required_check_names_are_preserved(self):
        for job, name in (("build", "Build & Test"), ("lint", "Lint"),
                          ("proto", "Proto (buf)"), ("govulncheck", "govulncheck")):
            self.assertIn(f"name: {name}\n", workflow_job("go", job))

    def test_normal_and_fixture_builds_have_no_runtime_clock_selector(self):
        normal = (ROOT / "server/internal/security/control_time_composition.go").read_text()
        fixture = (ROOT / "server/internal/security/control_time_fixture.go").read_text()
        composition = (ROOT / "server/internal/security/control_current_owner.go").read_text()
        self.assertTrue(normal.startswith("//go:build !lantern_test_time"))
        self.assertTrue(fixture.startswith("//go:build lantern_test_time && (darwin || linux)"))
        self.assertIn("return newNativeAuthorityTimeOwner()", normal)
        self.assertIn("if !testing.Testing()", fixture)
        self.assertNotIn("os.Getenv", normal + fixture)
        self.assertIn("if c.timeOwner != nil", composition)
        for boundary in (
            "newCurrentAuthorityTimeOwner()",
            "bindAuthorityNetworkTime(&c, clock)",
            "custody.running()",
            "openS3AOwner(c, fresh, floors)",
            "attachAuthorityOrigin(n, key, browserOrigin)",
        ):
            self.assertIn(boundary, composition)

    def test_functional_validation_and_modules_run_independently_of_source_integration_but_required_result_binds_both(self):
        for job in ("functional-validation", "modules", "configured-source-integration"):
            self.assertIn("needs: scope\n", workflow_job("go", job))
        self.assertIn("proof_kind: functional-validation", workflow_job("go", "functional-validation"))
        self.assertIn("proof_kind: configured-source-integration", workflow_job("go", "configured-source-integration"))
        self.assertIn("configured_source_integration_required != 'false'", workflow_job("go", "configured-source-integration"))
        build = workflow_job("go", "build")
        for obligation in ("current_qualification_result.py", "--proof-kind functional-validation", "--proof-kind configured-source-integration"):
            self.assertIn(obligation, build)
        self.assertIn("go_modules.py", workflow_job("go", "modules"))

    def test_publication_paths_require_exact_normal_build_source_integration(self):
        wrapper = (ROOT / ".github/workflows/current-source-release.yml").read_text()
        self.assertIn("proof_kind: configured-source-integration", wrapper)
        self.assertIn('verify --expected-head "$GITHUB_SHA" --proof-kind configured-source-integration', wrapper)
        self.assertIn("needs.qualify.outputs.receipt_sha256", wrapper)
        for workflow in ("_verify", "admin-publish", "node-sdk", "dart-sdk"):
            self.assertIn(
                "uses: ./.github/workflows/current-source-release.yml",
                workflow_job(workflow, "configured-source-integration"),
            )
        for workflow, job in (
            ("admin-publish", "build"),
            ("node-sdk", "publish"),
            ("dart-sdk", "release-preflight"),
            ("dart-sdk", "offline-release-preflight"),
        ):
            needs = next(
                line
                for line in workflow_job(workflow, job).splitlines()
                if line.strip().startswith("needs:")
            )
            self.assertIn("configured-source-integration", needs)

    def test_local_acceptance_runs_sdk4_and_scoped_without_receipt_import(self):
        plan = steps(Path("/tmp/qualification"))
        self.assertEqual(len(plan), 78)
        step = next(step for step in plan if step.name == "current-functional-wire")
        self.assertIn(".github/scripts/current_sdk4_gate.py", step.command)
        for flag in ("run", "--proof-kind", "functional-validation", "--fresh-child"):
            self.assertIn(flag, step.command)
        self.assertNotIn("verify", step.command)
        self.assertNotIn("--with-functional-validation", step.command)
        self.assertNotIn("configured-source-integration", step.command)
        args = [*step.command[2:], "--root", str(ROOT)]
        with patch.object(sys, "argv", args), patch.object(gate, "run") as run:
            gate.main()
        run.assert_called_once()
        self.assertEqual(run.call_args.args[0], ROOT.resolve())
        self.assertEqual(run.call_args.args[3], gate.FUNCTIONAL_VALIDATION)

    def test_required_pr_main_build_checks_same_run_native_receipt(self):
        build = workflow_job("go", "build")
        prerequisites = next(line for line in build.splitlines() if line.strip().startswith("needs: ["))
        names = set(prerequisites.partition("[")[2].removesuffix("]").split(", "))
        self.assertTrue({"scope", "modules", "functional-validation", "configured-source-integration",
                         "rust-windows", "fuzz", "native-deployment"} <= names)
        self.assertIn("run: python3 -B .github/scripts/current_qualification_result.py", build)
        self.assertIn("needs.configured-source-integration.outputs.artifact_id", build)
        self.assertIn("needs.configured-source-integration.outputs.receipt_sha256", build)
        self.assertIn('verify --expected-head "$GITHUB_SHA"', build)
        self.assertIn(
            "uses: ./.github/workflows/current-sdk4.yml", workflow_job("go", "configured-source-integration")
        )

    def test_release_archive_and_publish_require_the_tag_native_lane(self):
        native = workflow_job("rust-release", "configured-source-integration")
        self.assertIn("needs: tag", native)
        self.assertIn("uses: ./.github/workflows/current-sdk4.yml", native)
        preflight = workflow_job("rust-release", "preflight")
        self.assertIn("needs: [tag, conformance, configured-source-integration]", preflight)
        self.assertIn("needs.configured-source-integration.outputs.artifact_id", preflight)
        self.assertIn("needs.configured-source-integration.outputs.receipt_sha256", preflight)
        self.assertLess(
            preflight.index('verify --expected-head "$GITHUB_SHA"'),
            preflight.index("Package and inspect the exact-tag candidate"),
        )
        self.assertIn(
            "needs: [tag, preflight, configured-source-integration]", workflow_job("rust-release", "publish")
        )

    def test_native_lane_cannot_conditionally_omit_execution_or_hide_failure(self):
        native = workflow_job("current-sdk4", "native")
        self.assertNotIn("continue-on-error", native)
        # This pure-Dart lane does not provision the separate Flutter example.
        self.assertIn("dart pub get --enforce-lockfile --no-example", native)
        self.assertIn('git config --global --add safe.directory "$GITHUB_WORKSPACE"', native)
        self.assertNotIn('safe.directory "*"', native)
        qualify = native.split("- name: Require exact candidate native SDK4 execution", 1)[1].split(
            "- name:", 1
        )[0]
        self.assertNotIn("if:", qualify)
        self.assertIn('run --expected-head "$GITHUB_SHA"', qualify)
        self.assertIn("if-no-files-found: error", native)


if __name__ == "__main__":
    unittest.main()
