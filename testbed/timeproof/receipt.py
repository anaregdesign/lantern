"""Passive verification for the separate OFF source proof; never starts a process."""

import hashlib
import json
import re
import stat
from pathlib import Path
from typing import NamedTuple


SCHEMA = "lantern-off-source-2"
RECEIPT_SCHEMA = "lantern-off-receipt-source-1"
GRAPH_ONLY = "graph-only"
RECEIPT = "receipt"
PROFILE_SCHEMAS = {GRAPH_ONLY: SCHEMA, RECEIPT: RECEIPT_SCHEMA}
COUNTERS = {"attempts", "writes", "installations", "in_flight", "failed", "denied"}
EVENTS = ("reserved", "adopted", "probe", "stop_requested", "app_returned", "cleanup_returned", "final")
GENESIS_CERTIFICATE = "LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE"
GENESIS_ROSTER = "LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE"


class ProfileLimits(NamedTuple):
    fixture_timeout: int
    preparation: int
    wire: int
    work: int
    stop: int
    terminate: int


PROFILE_LIMITS = {
    GRAPH_ONLY: ProfileLimits(8, 10, 85, 89, 90, 105),
    RECEIPT: ProfileLimits(50, 52, 98, 100, 102, 108),
}
NANOSECONDS = 1_000_000_000
TOTAL_SECONDS = 120
MAX_ATTEMPTS = MAX_WRITES = 12


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


def strict_json(raw, limit=65536):
    def pairs(items):
        result = {}
        for key, value in items:
            if key in result:
                raise ValueError("duplicate JSON field")
            result[key] = value
        return result
    if len(raw) > limit:
        raise ValueError("oversize JSON record")
    return json.loads(raw, object_pairs_hook=pairs)


def integer(value):
    return type(value) is int and 0 <= value < 2**64


def artifact_path(path):
    try:
        if path.resolve(strict=True) == path and stat.S_ISREG(path.lstat().st_mode):
            return path
    except (OSError, RuntimeError) as error:
        raise ValueError("author preparation requires original regular artifacts") from error
    raise ValueError("author preparation requires original regular artifacts")


def artifact_bytes(path, limit):
    with artifact_path(path).open("rb") as stream:
        raw = stream.read(limit + 1)
    if len(raw) > limit:
        raise ValueError("author preparation artifact exceeded its bound")
    return raw


def read_author_preparation(evidence, reservations, profile=GRAPH_ONLY):
    """Match the exact prepared OFF cohort to the three owned listeners."""
    evidence = Path(evidence).resolve()
    material = evidence / "material"
    certificate = material / "data-author-genesis-certificate.bin"
    roster = material / "data-author-genesis-roster.json"
    stdout = artifact_bytes(evidence / "provision.log", 64 << 10)
    stderr = artifact_bytes(evidence / "provision.stderr", 64 << 10)
    fixture = strict_json(stdout)
    if not isinstance(fixture, dict) or not isinstance(fixture.get("nodes"), list) or len(fixture["nodes"]) != 3:
        raise ValueError("author preparation requires the three-node fixture")
    if len(reservations) != 3:
        raise ValueError("author preparation requires three listener reservations")
    checkpoints = set()
    for index, (node, reserved) in enumerate(zip(fixture["nodes"], reservations, strict=True)):
        name = f"node-{index}"
        environment = node.get("environment") if isinstance(node, dict) else None
        if not isinstance(environment, dict) or any(not isinstance(value, str) for value in environment.values()):
            raise ValueError("invalid author preparation environment")
        custody = material / "author-custody" / f"{name}.json"
        expected = {
            GENESIS_CERTIFICATE: str(certificate),
            GENESIS_ROSTER: str(roster),
            "LANTERN_DATA_AUTHOR_CUSTODY_FILE": str(custody),
            "LANTERN_DATA_DIR": str(material / f"{name}-graph"),
            "LANTERN_PEER_WORKLOAD_ID": f"spiffe://lantern.fixture/{name}",
            "LANTERN_PORT": reserved.get("public", "").rsplit(":", 1)[-1],
            "LANTERN_PEER_LISTEN_ADDR": reserved.get("peer"),
        }
        peer_port = (expected["LANTERN_PEER_LISTEN_ADDR"] or "").rsplit(":", 1)[-1]
        if (node.get("name") != name or any(environment.get(key) != value for key, value in expected.items())
                or environment.get("LANTERN_AUTH_MODE", "off") != "off"
                or environment.get("LANTERN_RECEIPT_MODE", "graph-only") != ("restart" if profile == RECEIPT else "graph-only")
                or not peer_port or node.get("peer_origin") != f"https://localhost:{peer_port}"
                or not expected["LANTERN_PORT"] or node.get("public_origin") != "https://localhost:" + expected["LANTERN_PORT"]):
            raise ValueError("author preparation differs from the owned OFF cohort")
        checkpoint = artifact_path(custody).stat()
        custody_identity = checkpoint.st_dev, checkpoint.st_ino
        if custody_identity in checkpoints:
            raise ValueError("author preparation reused a custody checkpoint")
        checkpoints.add(custody_identity)
    certificate_raw = artifact_bytes(certificate, 256 << 10)
    roster_raw = artifact_bytes(roster, 64 << 10)
    if not certificate_raw or not roster_raw:
        raise ValueError("missing signed author genesis artifacts")
    artifacts = {
        "stdout_sha256": sha(stdout),
        "stderr_sha256": sha(stderr),
        "certificate_sha256": sha(certificate_raw),
        "roster_sha256": sha(roster_raw),
    }
    if profile == RECEIPT:
        artifacts["receipt_profile"] = read_receipt_initialization(material, fixture["nodes"])
    return fixture, artifacts


def nonzero_hex(value, width):
    return isinstance(value, str) and re.fullmatch(f"[0-9a-f]{{{width}}}", value) is not None and int(value, 16) != 0


def retention_millis(value):
    if not isinstance(value, str):
        raise ValueError("invalid reviewed Receipt retention")
    match = re.fullmatch(r"([0-9]{1,3})h(?:([0-9]{1,2})m(?:([0-9]{1,2})(?:\.([0-9]{1,3}))?s)?)?", value)
    if match is None:
        raise ValueError("invalid reviewed Receipt retention")
    hours, minutes, seconds, millis = match.groups()
    hours, minutes, seconds = int(hours), int(minutes or 0), int(seconds or 0)
    total = ((hours * 60 + minutes) * 60 + seconds) * 1000 + int((millis or "").ljust(3, "0"))
    if minutes > 59 or seconds > 59 or not 3_600_000 <= total <= 720 * 3_600_000:
        raise ValueError("invalid reviewed Receipt retention")
    return total


def terminal_counts(record):
    counts = record.get("counters")
    if not isinstance(counts, dict) or set(counts) != COUNTERS or counts != record.get("repeat"):
        raise ValueError("incomplete/unstable final counters")
    if (not all(integer(counts[k]) for k in ("attempts", "writes", "installations"))
            or not 0 < counts["installations"] <= counts["writes"] <= counts["attempts"]
            or any(counts[k] is not False for k in ("in_flight", "failed", "denied"))):
        raise ValueError("invalid final producer evidence")
    return counts


def receipt_initialization_counts(initializers):
    return {"owners": 3, **{field: sum(row["counters"][field] for row in initializers) for field in ("attempts", "writes")}}


def read_receipt_initialization(material, nodes):
    plan_raw = artifact_bytes(material / "data-author-genesis-plan.json", 64 << 10)
    plan = strict_json(plan_raw)
    policy = plan.get("receipt") if isinstance(plan, dict) else None
    if (not isinstance(policy, dict) or plan.get("format") != RECEIPT
            or set(policy) != {"epoch", "retention", "max_entries", "max_bytes"}
            or not nonzero_hex(policy.get("epoch"), 32)
            or not all(integer(policy[key]) and 0 < policy[key] < 2**63 for key in ("max_entries", "max_bytes"))):
        raise ValueError("missing or invalid reviewed Receipt profile")
    retained_ms = retention_millis(policy["retention"])
    # Same immutable policy encoding as core/mutationreceipt.newStore.
    fingerprint = sha(b"lantern-receipt-policy-v1\x00" + b"".join(
        value.to_bytes(8, "big") for value in (retained_ms, policy["max_entries"], policy["max_bytes"])))
    authors = plan.get("authors")
    if not isinstance(authors, list) or len(authors) != 3 or any(not isinstance(author, dict) for author in authors):
        raise ValueError("Receipt plan does not specify exactly three authors")
    origins = [author.get("origin") for author in authors]
    if not all(nonzero_hex(origin, 32) for origin in origins) or len(set(origins)) != 3:
        raise ValueError("Receipt plan has missing or reused Origins")
    initializers = []
    for index, (node, origin) in enumerate(zip(nodes, origins, strict=True)):
        env = node["environment"]
        if (env.get("LANTERN_RECEIPT_EPOCH") != policy["epoch"]
                or retention_millis(env.get("LANTERN_RECEIPT_RETENTION")) != retained_ms
                or env.get("LANTERN_RECEIPT_MAX_ENTRIES") != str(policy["max_entries"])
                or env.get("LANTERN_RECEIPT_MAX_BYTES") != str(policy["max_bytes"])):
            raise ValueError("Receipt environment differs from the reviewed policy")
        raw = artifact_bytes(material / f"node-{index}-author-init.log", 4096)
        initial = strict_json(raw, 4096)
        if (not isinstance(initial, dict) or initial.get("kind") != "receipt_init_time" or initial.get("origin") != origin
                or not integer(initial.get("qualified_upper_millis")) or initial["qualified_upper_millis"] == 0):
            raise ValueError("Receipt initializer differs from the exact author plan")
        terminal_counts(initial)
        initializers.append(initial | {"sha256": sha(raw)})
    initialization = receipt_initialization_counts(initializers)
    if initialization["attempts"] > MAX_ATTEMPTS - 3 or initialization["writes"] > MAX_WRITES - 3:
        raise ValueError("Receipt initialization exhausted the serving owners' acquisition allowance")
    return {"epoch": policy["epoch"], "policy_sha256": fingerprint, "plan_sha256": sha(plan_raw), "initializers": initializers}


def check_adopted_genesis(adopted, stage):
    if (adopted.get("author_genesis_certificate_sha256") != stage["certificate_sha256"]
            or adopted.get("author_genesis_roster_sha256") != stage["roster_sha256"]):
        raise ValueError("app did not adopt the exact prepared author genesis")


def check_receipt_app(record, stage, slot, minimum, probe=False):
    profile = stage["receipt_profile"]
    expected = profile["initializers"][slot - 1]
    high_water = record.get("receipt_high_water_millis")
    if (record.get("physical_same_pin") is not True
            or record.get("origin") != expected["origin"]
            or record.get("receipt_epoch") != profile["epoch"]
            or record.get("receipt_policy_sha256") != profile["policy_sha256"]
            or not integer(high_water) or high_water < minimum
            or any(not integer(record.get(field)) or record[field] == 0 for field in ("native_generation", "native_revision"))):
        raise ValueError("app did not certify the exact selected Receipt profile")
    check_adopted_genesis(record, stage)
    if probe:
        origins = sorted(row["origin"] for row in profile["initializers"] if row["origin"] != expected["origin"])
        peers = record.get("peer_origins")
        if (not isinstance(peers, list) or not all(nonzero_hex(peer, 32) for peer in peers) or sorted(peers) != origins
                or record.get("required_snapshot_format") != RECEIPT
                or record.get("public_receipt_capability_disabled") is not True):
            raise ValueError("OFF Receipt probe did not certify peer identities and capabilities")
    return high_water


def receipt_capability_disabled(value):
    return value == {} or (isinstance(value, dict) and set(value) == {"enabled"} and value["enabled"] is False)


def verify(receipt, prepared, evidence):
    """Caller must separately trust the exact prepared/receipt digests."""
    profile = prepared.get("profile", GRAPH_ONLY)
    if (not isinstance(profile, str) or profile not in PROFILE_LIMITS or receipt.get("profile", GRAPH_ONLY) != profile
            or receipt.get("schema") != PROFILE_SCHEMAS[profile] or receipt.get("status") != "PASS"):
        raise ValueError("not a successful OFF receipt")
    limits = PROFILE_LIMITS[profile]
    if receipt.get("source") != prepared["source"] or receipt.get("prepared_sha256") != prepared["digest"]:
        raise ValueError("source/preparation mismatch")
    if receipt.get("before") != receipt.get("after") or not receipt.get("before"):
        raise ValueError("environment/source changed")
    native = receipt["before"]
    expected_fields = {"system", "kernel", "machine", "boot_sha256", "namespace", "offsets_sha256", "source_sha256", "source_path", "source_read_only", "capabilities"}
    if set(native) != expected_fields or native["system"] != "Linux" or not isinstance(native["kernel"], str) or not 1 <= len(native["kernel"]) <= 256 or native["machine"] not in ("aarch64", "arm64", "x86_64", "amd64") or native["source_path"] != "/etc/ntp.conf" or native["source_sha256"] != sha(b"server time.asia.apple.com\n") or native["source_read_only"] is not True or not isinstance(native["namespace"], str) or not re.fullmatch(r"time:\[[1-9][0-9]*\]", native["namespace"]):
        raise ValueError("invalid configured source/native provenance")
    if any(not isinstance(native[k], str) or not re.fullmatch(r"[0-9a-f]{64}", native[k]) for k in ("boot_sha256", "offsets_sha256")) or not isinstance(native["capabilities"], list) or not 1 <= len(native["capabilities"]) <= 10 or any(not isinstance(line, str) or len(line) > 128 for line in native["capabilities"]):
        raise ValueError("missing native provenance")
    arch = "arm64" if native["machine"] in ("aarch64", "arm64") else "amd64"
    if prepared["target"] != ["linux", arch]:
        raise ValueError("receipt belongs to another target")
    if not integer(receipt.get("elapsed_ns")) or receipt["elapsed_ns"] > TOTAL_SECONDS * NANOSECONDS:
        raise ValueError("cohort exceeded120 seconds")
    if not integer(receipt.get("boottime_elapsed_ns")) or receipt["boottime_elapsed_ns"] > TOTAL_SECONDS * NANOSECONDS:
        raise ValueError("suspend-inclusive cohort exceeded120 seconds")
    if not integer(receipt.get("final_elapsed_ns")) or not receipt["elapsed_ns"] <= receipt["final_elapsed_ns"] <= TOTAL_SECONDS * NANOSECONDS:
        raise ValueError("final completion exceeded120 seconds")
    observed_wire = receipt.get("wire")
    if not isinstance(observed_wire, dict):
        raise ValueError("wire checks incomplete")
    wire = {"public_off": True, "replication": True, "private": True}
    if profile == RECEIPT:
        capabilities = observed_wire.get("public_receipt_capabilities")
        if (not isinstance(capabilities, list) or len(capabilities) != 3
                or not all(receipt_capability_disabled(value) for value in capabilities)):
            raise ValueError("OFF Receipt public capability proof incomplete")
        wire["public_receipt_capabilities"] = capabilities
    if observed_wire != wire:
        raise ValueError("wire checks incomplete")
    rows = receipt.get("children", [])
    if len(rows) != 3 or any(type(r.get("slot")) is not int for r in rows) or [r.get("slot") for r in rows] != [1, 2, 3]:
        raise ValueError("exactly three child slots required")
    ledger = receipt.get("launch_ledger", [])
    if len(ledger) != 3 or any(type(r.get("slot")) is not int for r in ledger) or [r.get("slot") for r in ledger] != [1, 2, 3]:
        raise ValueError("complete three-attempt launch ledger required")
    stage = receipt.get("author_preparation", {})
    completed = stage.get("completed_ns")
    boot_completed = stage.get("boottime_completed_ns")
    if (not integer(completed) or not integer(boot_completed) or completed > min(receipt["elapsed_ns"], limits.work * NANOSECONDS)
            or boot_completed > min(receipt["boottime_elapsed_ns"], limits.work * NANOSECONDS)):
        raise ValueError("author preparation missing or outside the work window")
    reservations = [next((event for event in row.get("records", []) if event.get("event") == "reserved"), {}) for row in rows]
    _, artifacts = read_author_preparation(evidence, reservations, profile)
    expected_stage = artifacts | {"fixture_sha256": prepared["fixture_sha256"], "completed_ns": completed, "boottime_completed_ns": boot_completed}
    if profile == RECEIPT:
        started, boot_started = stage.get("started_ns"), stage.get("boottime_started_ns")
        if (not integer(started) or not integer(boot_started)
                or not 0 <= completed - started <= limits.preparation * NANOSECONDS
                or not 0 <= boot_completed - boot_started <= limits.preparation * NANOSECONDS
                or receipt["final_elapsed_ns"] < receipt["boottime_elapsed_ns"]):
            raise ValueError("Receipt initialization exceeded its separate window")
        expected_stage.update(started_ns=started, boottime_started_ns=boot_started)
    if stage != expected_stage:
        raise ValueError("author preparation provenance does not match the retained artifacts")
    pids, nonces, attempts, writes = set(), set(), 0, 0
    for row in rows:
        launch = ledger[row["slot"] - 1]
        if launch.get("final_counters_available") is not True or any(launch.get(k) != row.get(k) for k in ("slot", "pid", "nonce", "exit", "killed", "launch_ns", "stop_ns")):
            raise ValueError("launch/exit ledger does not match final rows")
        pid, nonce = row.get("pid"), row.get("nonce", "")
        if type(pid) is not int or pid <= 0 or pid in pids or not re.fullmatch(r"[0-9a-f]{64}", nonce) or int(nonce, 16) == 0 or nonce in nonces:
            raise ValueError("invalid/reused child identity")
        pids.add(pid)
        nonces.add(nonce)
        if type(row.get("exit")) is not int or row["exit"] != 0 or row.get("killed") is not False or row.get("binary_sha256") != prepared["child_sha256"]:
            raise ValueError("child exit/binary mismatch")
        if not integer(row.get("stop_ns")) or row["stop_ns"] > limits.stop * NANOSECONDS:
            raise ValueError("work was not canceled within the profile deadline")
        if not integer(row.get("wait_ns")) or row["wait_ns"] > receipt["elapsed_ns"]:
            raise ValueError("missing/late process wait")
        records = row.get("records", [])
        if [r.get("event") for r in records] != list(EVENTS):
            raise ValueError("missing/duplicate/out-of-order phase")
        previous, child_elapsed = row["launch_ns"], 0
        if not integer(previous):
            raise ValueError("invalid launch offset")
        for record in records:
            offset, elapsed = record.get("received_ns"), record.get("elapsed_ns")
            if record.get("nonce") != nonce or record.get("pid") != pid or not integer(offset) or not previous <= offset <= row["wait_ns"] or not integer(elapsed) or elapsed < child_elapsed:
                raise ValueError("unbound phase or invalid ordering")
            previous, child_elapsed = offset, elapsed
        adopted, probe, app, final = records[1], records[2], records[4], records[-1]
        if adopted.get("mode") != "off" or type(adopted.get("initializers")) is not int or adopted["initializers"] != 1 or adopted.get("revision") != prepared["source"]["head"] or (adopted.get("goos"), adopted.get("goarch")) != tuple(prepared["target"]):
            raise ValueError("not the expected one-owner OFF composition")
        if not records[0]["received_ns"] <= completed <= adopted["received_ns"]:
            raise ValueError("author preparation is outside the reservation-to-adoption interval")
        if probe.get("ok") is not True or app.get("ok") is not True or final.get("mode") != "off" or final.get("closed_refused") is not True or final.get("app_ok") is not True:
            raise ValueError("probe/closed capability/cleanup failed")
        if profile == RECEIPT:
            if records[0]["received_ns"] > started or probe["received_ns"] > limits.wire * NANOSECONDS:
                raise ValueError("Receipt initialization or wire is outside its owned window")
            minimum = stage["receipt_profile"]["initializers"][row["slot"] - 1]["qualified_upper_millis"]
            high_water = check_receipt_app(adopted, stage, row["slot"], minimum)
            high_water = check_receipt_app(probe, stage, row["slot"], high_water, probe=True)
            check_receipt_app(final, stage, row["slot"], high_water)
            if (not adopted["native_generation"] <= probe["native_generation"] <= final["native_generation"]
                    or not adopted["native_revision"] < probe["native_revision"] <= final["native_revision"]):
                raise ValueError("Receipt native cut moved backward or missed the replicated write")
        else:
            check_adopted_genesis(adopted, stage)
        counts = terminal_counts(final)
        attempts += counts["attempts"]
        writes += counts["writes"]
        for stream in ("stdout", "stderr"):
            name = f"child-{row['slot']}.{stream}"
            raw = (Path(evidence) / name).read_bytes()
            if len(raw) > 4 << 20 or sha(raw) != row.get(stream + "_sha256"):
                raise ValueError("raw transcript changed/oversize")
            if stream == "stdout":
                decoded = [strict_json(line[len(b"off_source "):]) for line in raw.splitlines() if line.startswith(b"off_source ")]
                stripped = [{k: v for k, v in r.items() if k != "received_ns"} for r in records]
                if decoded != stripped:
                    raise ValueError("phase record differs from raw child output")
    totals = {"owners": 3, "attempts": attempts, "writes": writes}
    if profile == RECEIPT:
        initial = stage["receipt_profile"]["initializers"]
        initialization = receipt_initialization_counts(initial)
        totals = {"owners": 6, "attempts": attempts + initialization["attempts"], "writes": writes + initialization["writes"],
                  "initialization": initialization, "serving": totals}
        if "totals" in receipt and receipt["totals"] != totals:
            raise ValueError("Receipt owner totals differ from the retained terminal evidence")
    if totals["attempts"] > MAX_ATTEMPTS or totals["writes"] > MAX_WRITES:
        raise ValueError("aggregate acquisition budget exceeded")
    return totals
