"""Passive verification of the separate OIDC GraphOnly source receipt."""

import base64
import binascii
import json
from pathlib import Path
import re

from process import ChildProtocol
from receipt import (
    EVENTS, MAX_ATTEMPTS, MAX_WRITES, NANOSECONDS, artifact_bytes,
    check_adopted_genesis, integer, nonzero_hex, receipt_capability_disabled,
    receipt_initialization_counts, sha, strict_json, terminal_counts,
)


SCHEMA = "lantern-oidc-graph-only-source-1"
PROFILE = "oidc-graph-only"
CHILD = ChildProtocol("^TestOIDCGraphOnlyConfiguredSourceChild$", b"oidc_graph_only_source ",
                      "OIDC_GRAPH_ONLY_SOURCE_CHILD_NONCE", "OIDC_GRAPH_ONLY_SOURCE_CHILD_IDENTITY", 180)
FIXTURE_TIMEOUT = 70
PREPARATION_SECONDS = 85
WIRE_SECONDS = 155
WORK_SECONDS = 160
STOP_SECONDS = 162
TERMINATE_SECONDS = 170
KILL_SECONDS = 176
TOTAL_SECONDS = 180
CERTIFICATE = "data-author-genesis-certificate.bin"
ROSTER = "data-author-genesis-roster.json"
INIT_PREFIX = b"oidc_graph_only_init "
INIT_FIELDS = {"revision", "mode", "node", "ok", "counters", "pid"}
PROFILE_WIDTHS = {
    "domain": 32, "cohort": 32, "generation": 16, "protocol": 32,
    "timeProfile": 32, "membership": 32, "configuration": 32,
}
FRAME_COMMON = {"event", "pid", "nonce", "elapsed_ns", "received_ns"}
FRAME_FIELDS = {
    "reserved": {"public", "peer"},
    "adopted": {"mode", "node", "origin", "revision", "goos", "goarch", "initializers",
                "author_genesis_certificate_sha256", "author_genesis_roster_sha256"},
    "probe": {"ok", "origin", "peer_origins", "required_snapshot_format"},
    "stop_requested": set(),
    "app_returned": {"ok"},
    "cleanup_returned": set(),
    "final": {"mode", "origin", "counters", "repeat", "app_ok", "closed_refused"},
    "failure": {"stage", "counters_available"},
}


def normal_profile(value):
    if not isinstance(value, dict) or set(value) != {"version", *PROFILE_WIDTHS} or type(value["version"]) is not int or value["version"] != 2:
        raise ValueError("invalid public current authority profile")
    for field, width in PROFILE_WIDTHS.items():
        encoded = value[field]
        try:
            raw = base64.b64decode(encoded, validate=True)
        except (ValueError, TypeError, binascii.Error) as error:
            raise ValueError("invalid public current authority profile") from error
        if len(raw) != width or not any(raw) or encoded != base64.b64encode(raw).decode():
            raise ValueError("invalid public current authority profile")
    return value


def reservation_ports(reservations):
    public, peer = [], []
    for row in reservations:
        address = row.get("public", "")
        match = re.fullmatch(r"(?:\[::\]|0\.0\.0\.0):([1-9][0-9]{0,4})", address)
        private = re.fullmatch(r"127\.0\.0\.1:([1-9][0-9]{0,4})", row.get("peer", ""))
        if not match or not private or any(int(port) > 65535 for port in (match[1], private[1])):
            raise ValueError("invalid reserved listener address")
        public.append(match[1])
        peer.append(private[1])
    if len(public) != 3 or len(set(public + peer)) != 6:
        raise ValueError("the cohort must retain six distinct listeners")
    return public, peer


def transcript(records):
    return b"".join(CHILD.prefix + json.dumps({k: v for k, v in row.items() if k != "received_ns"},
                                             sort_keys=True, separators=(",", ":")).encode() + b"\n"
                    for row in records)


def safe_records(records):
    return [{key: value for key, value in record.items()
             if key in FRAME_COMMON | FRAME_FIELDS.get(record.get("event"), set())}
            for record in records if record.get("event") in FRAME_FIELDS]


def validated_cohort(provision, evidence, reservations, revision):
    """Check the projected public artifacts and terminal initializer records."""
    if not isinstance(provision, dict) or set(provision) != {"certificate_sha256", "roster_sha256", "graph_origins", "profile", "initializers"}:
        raise ValueError("invalid sanitized provisioning evidence")
    for name, field, limit in ((CERTIFICATE, "certificate_sha256", 256 << 10), (ROSTER, "roster_sha256", 64 << 10)):
        raw = artifact_bytes(evidence / name, limit)
        if not raw or sha(raw) != provision[field]:
            raise ValueError("signed genesis artifact differs from provisioning")
    origins = provision["graph_origins"]
    if not isinstance(origins, list) or len(origins) != 3 or not all(nonzero_hex(v, 32) for v in origins) or len(set(origins)) != 3:
        raise ValueError("invalid or reused Graph Origins")
    normal_profile(provision["profile"])
    reservation_ports(reservations)
    initializers = provision["initializers"]
    if not isinstance(initializers, list) or len(initializers) != 3:
        raise ValueError("three terminal initializers required")
    for index, record in enumerate(initializers, 1):
        if (not isinstance(record, dict) or set(record) != INIT_FIELDS or record["revision"] != revision
                or record["node"] != f"node-{index}" or record["mode"] != "oidc" or record["ok"] is not True
                or not integer(record["pid"]) or not record["pid"]):
            raise ValueError("initializer does not bind the prepared workload")
        terminal_counts(record | {"repeat": record["counters"]})
    if len({row["pid"] for row in initializers}) != 3:
        raise ValueError("initializer process identity reused")
    counts = receipt_initialization_counts(initializers)
    if counts["attempts"] > MAX_ATTEMPTS - 3 or counts["writes"] > MAX_WRITES - 3:
        raise ValueError("initializers exceeded remaining serving acquisition allowance")
    return counts


def check_adoption(row, provision, prepared, slot):
    if (row.get("origin") != provision["graph_origins"][slot - 1] or row.get("node") != f"node-{slot}"
            or row.get("mode") != "oidc" or type(row.get("initializers")) is not int or row["initializers"] != 1
            or row.get("revision") != prepared["source"]["head"]
            or [row.get("goos"), row.get("goarch")] != prepared["target"]):
        raise ValueError("adopted App does not bind the prepared OIDC GraphOnly workload")
    check_adopted_genesis(row, provision)


def check_probe(row, provision, slot):
    others = set(provision["graph_origins"]) - {provision["graph_origins"][slot - 1]}
    peers = row.get("peer_origins")
    if (row.get("ok") is not True or row.get("required_snapshot_format") != "graph-only"
            or row.get("origin") != provision["graph_origins"][slot - 1]
            or not isinstance(peers, list) or len(peers) != 2 or not all(nonzero_hex(peer, 32) for peer in peers)
            or set(peers) != others):
        raise ValueError("directed private GraphOnly workload proof incomplete")


def check_wire(wire, profile):
    if not isinstance(wire, dict) or set(wire) != {"vertex", "put", "members"}:
        raise ValueError("public OIDC GraphOnly proof incomplete")
    vertex, members = wire["vertex"], wire["members"]
    if (not isinstance(vertex, dict) or set(vertex) != {"key", "string"}
            or not isinstance(vertex["key"], str) or not re.fullmatch(r"oidc-graph-only:[0-9a-f]{32}", vertex["key"])
            or vertex["string"] != "qualified" or wire["put"] != {"outcome": "PUT_OUTCOME_APPLIED_AND_LIVE"}):
        raise ValueError("expected one acknowledged GraphOnly write")
    if not isinstance(members, list) or len(members) != 3:
        raise ValueError("exactly three public members required")
    for slot, row in enumerate(members, 1):
        if (not isinstance(row, dict) or set(row) != {"health", "mode", "version", "ready", "member", "profile", "capability", "get"}
                or row["health"] != {"status": "SERVING_STATUS_SERVING"} or row["mode"] != "AUTH_MODE_OIDC"
                or type(row["version"]) is not int or row["version"] != 2 or row["ready"] is not True
                or type(row["member"]) is not int or row["member"] != slot or normal_profile(row["profile"]) != profile
                or not receipt_capability_disabled(row["capability"]) or row["get"] != {"vertex": vertex}):
            raise ValueError("public Health, OIDC identity, disabled Receipt, or exact replicated read differs")


def check_native(native, target):
    expected = {"system", "kernel", "machine", "boot_sha256", "namespace", "offsets_sha256",
                "source_sha256", "source_path", "source_read_only", "capabilities"}
    if not isinstance(native, dict) or set(native) != expected:
        raise ValueError("missing environment provenance")
    architectures = {"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "amd64": "amd64"}
    machine = native["machine"]
    if (not isinstance(machine, str) or machine not in architectures
            or native["system"] != "Linux" or target != ["linux", architectures[machine]]
            or not isinstance(native["kernel"], str) or not 1 <= len(native["kernel"]) <= 256
            or native["source_path"] != "/etc/ntp.conf" or native["source_read_only"] is not True
            or native["source_sha256"] != sha(b"server time.asia.apple.com\n")
            or not isinstance(native["namespace"], str) or not re.fullmatch(r"time:\[[1-9][0-9]*\]", native["namespace"])
            or any(not nonzero_hex(native[k], 64) for k in ("boot_sha256", "offsets_sha256"))
            or not isinstance(native["capabilities"], list) or not 1 <= len(native["capabilities"]) <= 10
            or not all(isinstance(line, str) and len(line) <= 128 for line in native["capabilities"])):
        raise ValueError("invalid configured source/native provenance")


def verify(receipt, prepared, evidence, *, require_totals=True):
    if (not isinstance(receipt, dict) or receipt.get("schema") != SCHEMA or receipt.get("profile") != PROFILE
            or receipt.get("status") != "PASS" or receipt.get("source") != prepared["source"]
            or receipt.get("prepared_sha256") != prepared["digest"] or receipt.get("before") != receipt.get("after")):
        raise ValueError("not a successful exact-source OIDC GraphOnly receipt")
    check_native(receipt.get("before"), prepared["target"])
    elapsed, boot, final = (receipt.get(field) for field in ("elapsed_ns", "boottime_elapsed_ns", "final_elapsed_ns"))
    if not all(integer(value) for value in (elapsed, boot, final)) or not max(elapsed, boot) <= final <= TOTAL_SECONDS * NANOSECONDS:
        raise ValueError("cohort exceeded its absolute deadline")
    stage = receipt.get("author_preparation")
    expected_stage = {"started_ns", "completed_ns", "boottime_started_ns", "boottime_completed_ns", "sha256"}
    if not isinstance(stage, dict) or set(stage) != expected_stage:
        raise ValueError("missing author preparation")
    for start, end, bound in (("started_ns", "completed_ns", elapsed),
                              ("boottime_started_ns", "boottime_completed_ns", boot)):
        if (not integer(stage[start]) or not integer(stage[end])
                or not 0 <= stage[end] - stage[start] <= PREPARATION_SECONDS * NANOSECONDS
                or stage[end] > min(bound, WORK_SECONDS * NANOSECONDS)):
            raise ValueError("author preparation exceeded its window")
    rows, ledger = receipt.get("children"), receipt.get("launch_ledger")
    for collection in (rows, ledger):
        if (not isinstance(collection, list) or len(collection) != 3
                or any(not isinstance(row, dict) or type(row.get("slot")) is not int for row in collection)
                or [row["slot"] for row in collection] != [1, 2, 3]):
            raise ValueError("three exact launch and terminal slots required")
    reservations = []
    for row in rows:
        records = row.get("records")
        if (not isinstance(records, list) or any(not isinstance(record, dict) for record in records)
                or [r.get("event") for r in records] != list(EVENTS) or records != safe_records(records)):
            raise ValueError("missing, unordered, or unsanitized child phases")
        reservations.append(records[0])
    evidence = Path(evidence).resolve()
    provision_raw = artifact_bytes(evidence / "provision.json", 64 << 10)
    if sha(provision_raw) != stage["sha256"]:
        raise ValueError("provisioning summary digest changed")
    provision = strict_json(provision_raw)
    initialization = validated_cohort(provision, evidence, reservations, prepared["source"]["head"])
    check_wire(receipt.get("wire"), provision["profile"])
    pids = {row["pid"] for row in provision["initializers"]}
    nonces, attempts, writes = set(), 0, 0
    for row, launch in zip(rows, ledger, strict=True):
        slot, pid, nonce = row["slot"], row.get("pid"), row.get("nonce")
        start, stop, wait = (row.get(field) for field in ("launch_ns", "stop_ns", "wait_ns"))
        if (launch.get("final_counters_available") is not True
                or any(launch.get(key) != row.get(key) for key in ("slot", "pid", "nonce", "exit", "killed", "launch_ns", "stop_ns"))):
            raise ValueError("launch and terminal ledger differ")
        if (not integer(pid) or not pid or pid in pids or not nonzero_hex(nonce, 64) or nonce in nonces
                or type(row.get("exit")) is not int or row["exit"] != 0 or row.get("killed") is not False
                or row.get("binary_sha256") != prepared["child_sha256"]):
            raise ValueError("child identity, binary, or graceful exit not established")
        pids.add(pid)
        nonces.add(nonce)
        if (not all(integer(value) for value in (start, stop, wait))
                or not start <= stop <= wait <= elapsed or stop > STOP_SECONDS * NANOSECONDS):
            raise ValueError("child lifetime is outside its schedule")
        previous, previous_child = start, 0
        for record in row["records"]:
            received, child_ns = record.get("received_ns"), record.get("elapsed_ns")
            if (record.get("pid") != pid or record.get("nonce") != nonce
                    or not integer(received) or not previous <= received <= wait
                    or not integer(child_ns) or not previous_child <= child_ns <= received - start):
                raise ValueError("child transcript has an unbound or out-of-order phase")
            previous, previous_child = received, child_ns
        reserved, adopted, probe, _, app, _, terminal = row["records"]
        if (not reserved["received_ns"] <= stage["started_ns"] <= stage["completed_ns"] <= adopted["received_ns"]
                or probe["received_ns"] > stop
                or probe["received_ns"] > WIRE_SECONDS * NANOSECONDS):
            raise ValueError("child disagrees with the preparation or wire deadline")
        check_adoption(adopted, provision, prepared, slot)
        check_probe(probe, provision, slot)
        if (app.get("ok") is not True or terminal.get("app_ok") is not True or terminal.get("closed_refused") is not True
                or terminal.get("origin") != adopted["origin"] or terminal.get("mode") != "oidc"):
            raise ValueError("normal App failed its graceful close proof")
        counts = terminal_counts(terminal)
        if json.dumps(counts, sort_keys=True) != json.dumps(terminal["repeat"], sort_keys=True):
            raise ValueError("terminal counter types changed after join")
        attempts += counts["attempts"]
        writes += counts["writes"]
        raw = artifact_bytes(evidence / f"child-{slot}.stdout", 4 << 20)
        if raw != transcript(row["records"]) or sha(raw) != row.get("stdout_sha256"):
            raise ValueError("sanitized process transcript differs from the receipt")
    serving = {"owners": 3, "attempts": attempts, "writes": writes}
    total = {"owners": 6, "attempts": attempts + initialization["attempts"],
             "writes": writes + initialization["writes"], "initialization": initialization, "serving": serving}
    if (total["attempts"] > MAX_ATTEMPTS or total["writes"] > MAX_WRITES
            or (require_totals or "totals" in receipt) and total != receipt.get("totals")):
        raise ValueError("aggregate acquisition receipt does not fit 12/12")
    return total
