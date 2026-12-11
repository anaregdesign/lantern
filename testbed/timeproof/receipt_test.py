import copy
import json
from pathlib import Path
import tempfile
import unittest

from receipt import (
    EVENTS, GENESIS_CERTIFICATE, GENESIS_ROSTER, GRAPH_ONLY, RECEIPT, RECEIPT_SCHEMA, SCHEMA,
    read_author_preparation, sha, strict_json, verify,
)


def author_preparation_fixture(directory, public_ports, peer_ports, profile=GRAPH_ONLY):
    material = directory / "material"
    custody = material / "author-custody"
    custody.mkdir(parents=True)
    certificate = material / "data-author-genesis-certificate.bin"
    roster = material / "data-author-genesis-roster.json"
    certificate.write_bytes(b"synthetic genesis")
    roster.write_bytes(b"synthetic roster")
    nodes = []
    for index, (public, peer) in enumerate(zip(public_ports, peer_ports, strict=True)):
        name = f"node-{index}"
        checkpoint = custody / f"{name}.json"
        checkpoint.write_bytes(b"synthetic custody")
        nodes.append({
            "name": name, "public_origin": f"https://localhost:{public}", "peer_origin": f"https://localhost:{peer}",
            "environment": {
                GENESIS_CERTIFICATE: str(certificate), GENESIS_ROSTER: str(roster),
                "LANTERN_DATA_AUTHOR_CUSTODY_FILE": str(checkpoint),
                "LANTERN_DATA_DIR": str(material / f"{name}-graph"), "LANTERN_PORT": str(public),
                "LANTERN_PEER_LISTEN_ADDR": f"127.0.0.1:{peer}", "LANTERN_PEER_WORKLOAD_ID": f"spiffe://lantern.fixture/{name}",
            },
        })
    fixture = {"nodes": nodes}
    if profile == RECEIPT:
        receipt_fixture(directory, fixture)
    return json.dumps(fixture).encode()


def receipt_fixture(directory, fixture):
    material = directory / "material"
    policy = {"epoch": "a1" * 16, "retention": "1h0m0s", "max_entries": 64, "max_bytes": 1048576}
    counts = {"attempts": 1, "writes": 1, "installations": 1, "in_flight": False, "failed": False, "denied": False}
    authors = []
    for index, node in enumerate(fixture["nodes"]):
        node["environment"].update(LANTERN_RECEIPT_MODE="restart", LANTERN_RECEIPT_EPOCH=policy["epoch"],
                                   LANTERN_RECEIPT_RETENTION="1h", LANTERN_RECEIPT_MAX_ENTRIES="64", LANTERN_RECEIPT_MAX_BYTES="1048576")
        origin = f"{index + 1:032x}"
        authors.append({"origin": origin})
        initial = {"kind": "receipt_init_time", "origin": origin, "qualified_upper_millis": 1_800_000_000_000 + index,
                   "counters": counts, "repeat": counts.copy()}
        (material / f"node-{index}-author-init.log").write_text(json.dumps(initial))
    (material / "data-author-genesis-plan.json").write_text(json.dumps({"format": RECEIPT, "receipt": policy, "authors": authors}))


def receipt_app_fields(stage, slot, event):
    profile = stage["receipt_profile"]
    initial = profile["initializers"][slot - 1]
    fields = {"origin": initial["origin"], "receipt_epoch": profile["epoch"], "receipt_policy_sha256": profile["policy_sha256"],
              "receipt_high_water_millis": initial["qualified_upper_millis"], "physical_same_pin": True, "native_generation": 1,
              "native_revision": 1 if event == "adopted" else 2,
              "author_genesis_certificate_sha256": stage["certificate_sha256"], "author_genesis_roster_sha256": stage["roster_sha256"]}
    if event == "probe":
        fields.update(peer_origins=[owner["origin"] for owner in profile["initializers"] if owner != initial],
                      required_snapshot_format=RECEIPT, public_receipt_capability_disabled=True)
    return fields


class ReceiptTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.directory = Path(self.temp.name).resolve()
        self.prepared = {"digest": "preparation", "source": {"head": "a" * 40}, "target": ["linux", "arm64"], "child_sha256": "binary", "fixture_sha256": "fixture"}
        native = {"system": "Linux", "kernel": "synthetic-unit-fixture", "machine": "aarch64", "boot_sha256": "a" * 64, "namespace": "time:[1]", "offsets_sha256": "b" * 64, "source_path": "/etc/ntp.conf", "source_sha256": sha(b"server time.asia.apple.com\n"), "source_read_only": True, "capabilities": ["CapEff:\t0"]}
        self.receipt = {"schema": SCHEMA, "status": "PASS", "source": self.prepared["source"], "prepared_sha256": "preparation", "before": native, "after": native.copy(), "elapsed_ns": 2000, "final_elapsed_ns": 2500, "boottime_elapsed_ns": 3000, "wire": {"public_off": True, "replication": True, "private": True}, "children": []}
        public_ports, peer_ports = range(1001, 1004), range(2001, 2004)
        fixture = author_preparation_fixture(self.directory, public_ports, peer_ports)
        (self.directory / "provision.log").write_bytes(fixture)
        (self.directory / "provision.stderr").write_bytes(b"")
        for slot in range(1, 4):
            nonce = f"{slot:064x}"
            records = [{"event": event, "nonce": nonce, "pid": slot, "elapsed_ns": 10 * i, "received_ns": 100 + 10 * slot + 50 * i} for i, event in enumerate(EVENTS)]
            records[0].update(public=f"[::]:{public_ports[slot - 1]}", peer=f"127.0.0.1:{peer_ports[slot - 1]}")
            records[1].update(mode="off", initializers=1, revision="a" * 40, goos="linux", goarch="arm64",
                              author_genesis_certificate_sha256=sha(b"synthetic genesis"), author_genesis_roster_sha256=sha(b"synthetic roster"))
            records[2]["ok"] = records[4]["ok"] = True
            counts = {"attempts": 1, "writes": 1, "installations": 1, "in_flight": False, "failed": False, "denied": False}
            records[-1].update(mode="off", counters=counts, repeat=counts.copy(), closed_refused=True, app_ok=True)
            self.receipt["children"].append({"slot": slot, "pid": slot, "nonce": nonce, "exit": 0, "killed": False, "binary_sha256": "binary", "stop_ns": 500, "wait_ns": 1000, "launch_ns": 0, "records": records})
        self.receipt["launch_ledger"] = [{k: v for k, v in row.items() if k in ("slot", "pid", "nonce", "exit", "killed", "launch_ns", "stop_ns")} | {"final_counters_available": True} for row in self.receipt["children"]]
        self.reservations = [row["records"][0] for row in self.receipt["children"]]
        self.receipt["author_preparation"] = {
            "stdout_sha256": sha(fixture), "stderr_sha256": sha(b""), "certificate_sha256": sha(b"synthetic genesis"),
            "roster_sha256": sha(b"synthetic roster"), "fixture_sha256": "fixture", "completed_ns": 150, "boottime_completed_ns": 150,
        }
        self.raw(self.receipt)

    def raw(self, receipt):
        for row in receipt["children"]:
            records = [{k: v for k, v in r.items() if k != "received_ns"} for r in row["records"]]
            stdout = b"".join(b"off_source " + json.dumps(r).encode() + b"\n" for r in records)
            for stream, value in (("stdout", stdout), ("stderr", b"")):
                (self.directory / f"child-{row['slot']}.{stream}").write_bytes(value)
                row[stream + "_sha256"] = sha(value)

    def test_complete_final_joined_rows(self):
        self.assertEqual(verify(self.receipt, self.prepared, self.directory), {"owners": 3, "attempts": 3, "writes": 3})

    def receipt_profile(self):
        log = self.directory / "provision.log"
        fixture = json.loads(log.read_bytes())
        receipt_fixture(self.directory, fixture)
        log.write_text(json.dumps(fixture))
        _, stage = read_author_preparation(self.directory, self.reservations, RECEIPT)
        self.prepared.update(profile=RECEIPT, schema=RECEIPT_SCHEMA)
        self.receipt.update(profile=RECEIPT, schema=RECEIPT_SCHEMA, final_elapsed_ns=3000)
        self.receipt["wire"]["public_receipt_capabilities"] = [{}, {"enabled": False}, {}]
        self.receipt["author_preparation"].update(stage, started_ns=145, boottime_started_ns=145)
        for child in self.receipt["children"]:
            for event in (child["records"][1], child["records"][2], child["records"][-1]):
                event.update(receipt_app_fields(stage, child["slot"], event["event"]))
        self.raw(self.receipt)

    def test_receipt_profile_requires_six_actual_terminal_owners(self):
        self.receipt_profile()
        phase = {"owners": 3, "attempts": 3, "writes": 3}
        self.assertEqual(verify(self.receipt, self.prepared, self.directory),
                         {"owners": 6, "attempts": 6, "writes": 6, "initialization": phase, "serving": phase})

    def test_receipt_profile_rejects_mismatched_physical_and_wire_evidence(self):
        self.receipt_profile()
        cases = {
            "profile substitution": lambda r: r.pop("profile"),
            "policy substitution": lambda r: r["children"][0]["records"][1].update(receipt_policy_sha256="a" * 64),
            "origin substitution": lambda r: r["children"][0]["records"][1].update(origin="b" * 32),
            "unproved physical cut": lambda r: r["children"][0]["records"][1].update(physical_same_pin=False),
            "initial HWM regression": lambda r: r["children"][0]["records"][1].update(receipt_high_water_millis=1),
            "probe HWM regression": lambda r: r["children"][0]["records"][2].update(receipt_high_water_millis=1),
            "final HWM regression": lambda r: r["children"][0]["records"][-1].update(receipt_high_water_millis=1),
            "missing replicated revision": lambda r: r["children"][0]["records"][2].update(native_revision=1),
            "peer format contradiction": lambda r: r["children"][0]["records"][2].update(required_snapshot_format=GRAPH_ONLY),
            "peer Origin duplication": lambda r: r["children"][0]["records"][2].update(peer_origins=["a" * 32, "a" * 32]),
            "public capability enabled": lambda r: r["wire"]["public_receipt_capabilities"].__setitem__(0, {"enabled": True}),
            "public capability leaks identity": lambda r: r["wire"]["public_receipt_capabilities"].__setitem__(0, {"policy": {}}),
            "public capability missing": lambda r: r["wire"]["public_receipt_capabilities"].pop(),
            "forged reported totals": lambda r: r.update(totals={"owners": 6, "writes": 1, "attempts": 1}),
        }
        for label, mutate in cases.items():
            with self.subTest(label):
                evidence = copy.deepcopy(self.receipt)
                mutate(evidence)
                self.raw(evidence)
                with self.assertRaises(ValueError):
                    verify(evidence, self.prepared, self.directory)

    def test_receipt_profile_keeps_total_time_and_acquisition_limits(self):
        self.receipt_profile()
        # A successful Receipt run can use its own longer prep window. The
        # identical evidence remains incompatible with the GraphOnly schema.
        evidence = copy.deepcopy(self.receipt)
        started_ns, completed_ns = 1_000_000_000, 50_000_000_000
        evidence.update(elapsed_ns=106_000_000_000, boottime_elapsed_ns=106_000_000_000, final_elapsed_ns=106_000_000_000)
        evidence["author_preparation"].update(started_ns=started_ns, boottime_started_ns=started_ns,
                                                completed_ns=completed_ns, boottime_completed_ns=completed_ns)
        for child, launch in zip(evidence["children"], evidence["launch_ledger"], strict=True):
            times = [500_000_000, 88_000_000_000, 96_000_000_000, 100_000_000_000, 103_000_000_000, 104_000_000_000, 105_000_000_000]
            child.update(stop_ns=100_000_000_000, wait_ns=106_000_000_000)
            launch.update(stop_ns=child["stop_ns"])
            for record, received in zip(child["records"], times, strict=True):
                record["received_ns"] = received
        self.raw(evidence)
        self.assertEqual(verify(evidence, self.prepared, self.directory)["owners"], 6)
        with self.assertRaises(ValueError):
            verify(evidence, self.prepared | {"profile": GRAPH_ONLY, "schema": SCHEMA}, self.directory)
        cases = {
            "prep timeout": lambda r: r["author_preparation"].update(completed_ns=53_000_000_001),
            "suspend in prep": lambda r: r["author_preparation"].update(boottime_completed_ns=53_000_000_001),
            "wire deadline": lambda r: r["children"][0]["records"][2].update(received_ns=98_000_000_001),
            "whole deadline": lambda r: r.update(final_elapsed_ns=120_000_000_001),
            "whole suspend deadline": lambda r: r.update(boottime_elapsed_ns=120_000_000_001),
            "aggregate time budget": lambda r: [child["records"][-1][field].update(attempts=4, writes=4)
                                                  for child in r["children"] for field in ("counters", "repeat")],
        }
        for label, mutate in cases.items():
            with self.subTest(label):
                invalid = copy.deepcopy(evidence)
                mutate(invalid)
                self.raw(invalid)
                with self.assertRaises(ValueError):
                    verify(invalid, self.prepared, self.directory)

    def test_receipt_initializer_logs_are_required_and_fit_serving_allowance(self):
        self.receipt_profile()
        log = self.directory / "material/node-0-author-init.log"
        original = log.read_bytes()
        initial = json.loads(original)
        for label, changed in (
            ("unavailable", {k: v for k, v in initial.items() if k != "counters"}),
            ("changed origin", initial | {"origin": "f" * 32}),
            ("no serving allowance", initial | {key: initial[key] | {"attempts": 8, "writes": 8} for key in ("counters", "repeat")}),
        ):
            with self.subTest(label):
                log.write_text(json.dumps(changed))
                with self.assertRaises(ValueError):
                    read_author_preparation(self.directory, self.reservations, RECEIPT)
        log.write_bytes(original + b" ")
        with self.assertRaises(ValueError):
            verify(self.receipt, self.prepared, self.directory)

    def test_refusal_vectors(self):
        def child(receipt): return receipt["children"][0]
        def final(receipt): return child(receipt)["records"][-1]
        def alter_counts(receipt, key, value):
            final(receipt)["counters"][key] = value
            final(receipt)["repeat"][key] = value
        cases = {
            "failed receipt": lambda r: r.update(status="FAIL"),
            "wrong source": lambda r: r.update(source={"head": "b" * 40}),
            "untrusted preparation": lambda r: r.update(prepared_sha256="other"),
            "source drift": lambda r: r.update(after={}),
            "invented environment": lambda r: r.update(before={"invalid": True}, after={"invalid": True}),
            "late cohort": lambda r: r.update(elapsed_ns=120_000_000_001),
            "sleep time omitted": lambda r: r.update(boottime_elapsed_ns=120_000_000_001),
            "late final completion": lambda r: r.update(final_elapsed_ns=120_000_000_001),
            "missing wire": lambda r: r.update(wire={}),
            "missing owner": lambda r: r["children"].pop(),
            "extra owner": lambda r: r["children"].append(copy.deepcopy(child(r))),
            "missing launch ledger": lambda r: r.update(launch_ledger=[]),
            "hidden fourth launch": lambda r: r["launch_ledger"].append(copy.deepcopy(r["launch_ledger"][0])),
            "unavailable failed counts": lambda r: r["launch_ledger"][0].update(final_counters_available=False),
            "reused PID": lambda r: r["children"][1].update(pid=1),
            "invalid nonce": lambda r: child(r).update(nonce="0" * 64),
            "killed": lambda r: child(r).update(killed=True),
            "failed exit": lambda r: child(r).update(exit=-9),
            "boolean exit": lambda r: child(r).update(exit=False),
            "wrong binary": lambda r: child(r).update(binary_sha256="other"),
            "late stop": lambda r: child(r).update(stop_ns=90_000_000_001),
            "missing wait": lambda r: child(r).update(wait_ns=None),
            "late wait": lambda r: child(r).update(wait_ns=3000),
            "missing cleanup": lambda r: child(r)["records"].pop(5),
            "duplicate phase": lambda r: child(r)["records"].append(copy.deepcopy(final(r))),
            "different mode": lambda r: child(r)["records"][1].update(mode="oidc"),
            "wrong target": lambda r: child(r)["records"][1].update(goarch="386"),
            "missing author preparation": lambda r: r.pop("author_preparation"),
            "old schema": lambda r: r.update(schema="lantern-off-source-1"),
            "swapped adopted certificate": lambda r: child(r)["records"][1].update(author_genesis_certificate_sha256="a" * 64),
            "missing adopted roster": lambda r: child(r)["records"][1].pop("author_genesis_roster_sha256"),
            "wrong fixture identity": lambda r: r["author_preparation"].update(fixture_sha256="another binary"),
            "before reservation": lambda r: r["author_preparation"].update(completed_ns=129),
            "after adoption": lambda r: r["author_preparation"].update(completed_ns=161),
            "suspend during preparation": lambda r: r["author_preparation"].update(boottime_completed_ns=89_000_000_001),
            "two initializers": lambda r: child(r)["records"][1].update(initializers=2),
            "boolean initializer": lambda r: child(r)["records"][1].update(initializers=True),
            "probe failure": lambda r: child(r)["records"][2].update(ok=False),
            "App failure": lambda r: child(r)["records"][4].update(ok=False),
            "capability survived": lambda r: final(r).update(closed_refused=False),
            "unstable counts": lambda r: final(r)["repeat"].update(attempts=2),
            "missing counters": lambda r: final(r).update(counters={}),
            "zero anchor": lambda r: alter_counts(r, "installations", 0),
            "more installations": lambda r: alter_counts(r, "installations", 2),
            "boolean counter": lambda r: alter_counts(r, "attempts", True),
            "in flight": lambda r: alter_counts(r, "in_flight", True),
            "denied": lambda r: alter_counts(r, "denied", True),
            "failed owner": lambda r: alter_counts(r, "failed", True),
            "aggregate budget": lambda r: [row["records"][-1][field].update(attempts=5, writes=5) for row in r["children"] for field in ("counters", "repeat")],
            "phase time reversal": lambda r: child(r)["records"][3].update(received_ns=0),
        }
        for label, mutate in cases.items():
            with self.subTest(label):
                receipt = copy.deepcopy(self.receipt)
                mutate(receipt)
                self.raw(receipt)
                with self.assertRaises(ValueError):
                    verify(receipt, self.prepared, self.directory)

    def test_complete_raw_output_is_required(self):
        (self.directory / "child-1.stdout").write_bytes(b"changed")
        with self.assertRaises(ValueError):
            verify(self.receipt, self.prepared, self.directory)

    def test_portable_genesis_and_preparation_logs_are_retained(self):
        for artifact in ("provision.log", "provision.stderr", "material/data-author-genesis-certificate.bin",
                         "material/data-author-genesis-roster.json"):
            with self.subTest(artifact=artifact):
                path = self.directory / artifact
                raw = path.read_bytes()
                path.write_bytes(raw + b" ")
                with self.assertRaises(ValueError):
                    verify(self.receipt, self.prepared, self.directory)
                path.write_bytes(raw)

    def test_wrong_or_aliased_custody_refused_before_app_adoption(self):
        log = self.directory / "provision.log"
        fixture = json.loads(log.read_bytes())
        node = fixture["nodes"][0]
        checkpoint = Path(node["environment"]["LANTERN_DATA_AUTHOR_CUSTODY_FILE"])
        node["environment"]["LANTERN_DATA_AUTHOR_CUSTODY_FILE"] = fixture["nodes"][1]["environment"]["LANTERN_DATA_AUTHOR_CUSTODY_FILE"]
        log.write_text(json.dumps(fixture))
        with self.assertRaises(ValueError):
            read_author_preparation(self.directory, self.reservations)
        node["environment"]["LANTERN_DATA_AUTHOR_CUSTODY_FILE"] = str(checkpoint)
        log.write_text(json.dumps(fixture))
        checkpoint.unlink()
        checkpoint.symlink_to(fixture["nodes"][1]["environment"]["LANTERN_DATA_AUTHOR_CUSTODY_FILE"])
        with self.assertRaises(ValueError):
            read_author_preparation(self.directory, self.reservations)
        checkpoint.unlink()
        checkpoint.hardlink_to(fixture["nodes"][1]["environment"]["LANTERN_DATA_AUTHOR_CUSTODY_FILE"])
        with self.assertRaises(ValueError):
            read_author_preparation(self.directory, self.reservations)

    def test_json_rejects_duplicate_and_oversize_fields(self):
        for value in (b'{"event":"final","event":"identity"}', b" " * 65537):
            with self.assertRaises(ValueError):
                strict_json(value)
