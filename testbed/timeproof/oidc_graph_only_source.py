#!/usr/bin/env python3
"""Prepare, run once, or verify the separate OIDC GraphOnly configured-source proof."""

import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import ssl
import subprocess
import tempfile
import threading
import urllib.error
import urllib.request

from deadline import Window, watch_deadlines
from off_source import checked_environment, environment, provision_authors, snapshot, tracked_build, write_json
from oidc_graph_only_receipt import (
    CERTIFICATE, CHILD, FIXTURE_TIMEOUT, INIT_FIELDS, INIT_PREFIX, KILL_SECONDS,
    PREPARATION_SECONDS, PROFILE, PROFILE_WIDTHS, ROSTER, SCHEMA, STOP_SECONDS,
    TERMINATE_SECONDS, TOTAL_SECONDS, WIRE_SECONDS, WORK_SECONDS, check_adoption,
    check_native, check_probe, check_wire, normal_profile, reservation_ports,
    safe_records, transcript, validated_cohort, verify,
)
from process import Child
from receipt import (
    COUNTERS, GENESIS_CERTIFICATE, GENESIS_ROSTER, NANOSECONDS, artifact_bytes, artifact_path,
    integer, receipt_capability_disabled, sha, strict_json,
)


CHILD_BINARY = "oidc-graph-only-child.test"
EXPORTER_BINARY = "oidc-authority-exporter.test"
FIXTURE_BINARY = "authfixture"
BINARIES = (CHILD_BINARY, EXPORTER_BINARY, FIXTURE_BINARY)
BUILD_LOGS = ("module-integrity.log", "build-child.log", "build-exporter.log", "build-fixture.log", "identity.stdout")
REVISION_FLAG = "-ldflags=-X github.com/anaregdesign/lantern/server/cmd.offSourceRevision="
MANIFEST_LIMIT = 8 << 20
PUBLIC_HEALTH = "/grpc.health.v1.Health/Check"
PUBLIC_CAPS = "/graph.v1.LanternSecurityService/GetAuthCapabilities"
DATA = "/graph.v1.LanternService/"


def digest_file(path):
    with artifact_path(path).open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def clean_environment():
    return {key: value for key, value in os.environ.items()
            if not key.upper().startswith(("LANTERN_", "CONTROLLED_GOOGLE_", "CONTROLLED_NATIVE_PROVIDER_",
                                           "OIDC_GRAPH_ONLY_SOURCE_CHILD_", "OFF_SOURCE_CHILD_"))}


def read_identity(raw, nonce, binary_digest, revision):
    rows = [strict_json(line[len(CHILD.prefix):]) for line in raw.splitlines() if line.startswith(CHILD.prefix)]
    if len(rows) != 1:
        raise ValueError("exactly one normal binary identity required")
    row = rows[0]
    if (not isinstance(row, dict) or row.get("event") != "identity" or row.get("nonce") != nonce
            or row.get("normal_build") is not True or row.get("binary_sha256") != binary_digest
            or row.get("revision") != revision or type(row.get("pid")) is not int or row["pid"] <= 0):
        raise ValueError("normal binary identity not established")
    return row


def prepare(root, directory, go):
    checked_environment()
    source = snapshot(root)
    if directory == root or root in directory.parents:
        raise ValueError("preparation must be outside the checkout")
    directory.mkdir(mode=0o700, exist_ok=False)
    with tracked_build(root, directory, source) as build:
        env = clean_environment() | {"GOTOOLCHAIN": "local", "GOWORK": str(build / "go.work")}
        settings = strict_json(subprocess.check_output(
            [go, "env", "-json", "GOFLAGS", "GOEXPERIMENT", "GOWORK", "GOTOOLCHAIN",
             "GOROOT", "GOMODCACHE", "CGO_ENABLED", "GOVERSION"], cwd=build, env=env, timeout=10))
        if (settings["GOFLAGS"] or settings["GOEXPERIMENT"] or settings["GOWORK"] != str(build / "go.work")
                or settings["GOTOOLCHAIN"] != "local"):
            raise ValueError("unsupported effective Go settings")
        commands = {
            "module-integrity.log": [go, "mod", "verify"],
            "build-child.log": [go, "test", "-c", REVISION_FLAG + source["head"], "-o", str(directory / CHILD_BINARY), "./server/cmd"],
            "build-exporter.log": [go, "test", "-c", "-o", str(directory / EXPORTER_BINARY), "./server/internal/security"],
            "build-fixture.log": [go, "build", "-o", str(directory / FIXTURE_BINARY), "./server/cmd/authfixture"],
        }
        for name, command in commands.items():
            with (directory / name).open("xb") as log:
                subprocess.run(command, cwd=build, env=env, stdout=log, stderr=subprocess.STDOUT, check=True,
                               timeout=120 if name == "module-integrity.log" else 300)
        binaries = {name: digest_file(directory / name) for name in BINARIES}
        nonce = secrets.token_hex(32)
        identity = subprocess.run(
            [str(directory / CHILD_BINARY), "-test.run=" + CHILD.selector, "-test.timeout=10s"],
            cwd=build, env=env | {CHILD.nonce_env: nonce, CHILD.identity_env: "1"},
            capture_output=True, check=True, timeout=15)
        row = read_identity(identity.stdout, nonce, binaries[CHILD_BINARY], source["head"])
        (directory / "identity.stdout").write_bytes(identity.stdout)
        target = [row.get("goos"), row.get("goarch")]
        pinned = re.search(r"^go (\S+)$", (build / "server/go.mod").read_text(), re.M)
        if (target not in (["linux", "arm64"], ["linux", "amd64"], ["darwin", "arm64"])
                or not pinned or row.get("go_version") != "go" + pinned[1] or settings["GOVERSION"] != row["go_version"]):
            raise ValueError("unsupported prepared target or mismatched pinned Go version")
    if snapshot(root) != source:
        raise ValueError("source changed during build")
    manifest = {
        "schema": SCHEMA, "profile": PROFILE, "source": source, "target": target, "go_version": row["go_version"],
        "go_settings": settings, "go_binary_sha256": digest_file(Path(go).resolve()), "build_commands": commands,
        "binaries": binaries, "build_logs": {name: digest_file(directory / name) for name in BUILD_LOGS},
        "identity_nonce": nonce, "owner_lifetimes_started": 0,
    }
    write_json(directory / "prepared.json", manifest)
    return digest_file(directory / "prepared.json")


def load_prepared(root, directory, trusted):
    checked_environment()
    raw = artifact_bytes(directory / "prepared.json", MANIFEST_LIMIT)
    if sha(raw) != trusted:
        raise ValueError("untrusted preparation digest")
    prepared = strict_json(raw, MANIFEST_LIMIT)
    if (not isinstance(prepared, dict) or prepared.get("schema") != SCHEMA or prepared.get("profile") != PROFILE
            or prepared.get("source") != snapshot(root) or type(prepared.get("owner_lifetimes_started")) is not int
            or prepared["owner_lifetimes_started"] != 0):
        raise ValueError("preparation belongs to another source or profile")
    for field, names in (("binaries", BINARIES), ("build_logs", BUILD_LOGS)):
        artifacts = prepared.get(field)
        if not isinstance(artifacts, dict) or set(artifacts) != set(names) or any(digest_file(directory / name) != value for name, value in artifacts.items()):
            raise ValueError("prepared executable or log changed")
    child_digest = prepared["binaries"][CHILD_BINARY]
    row = read_identity(artifact_bytes(directory / "identity.stdout", 1 << 20), prepared["identity_nonce"], child_digest, prepared["source"]["head"])
    if [row.get("goos"), row.get("goarch")] != prepared["target"] or row.get("go_version") != prepared["go_version"]:
        raise ValueError("prepared identity changed")
    return prepared | {"digest": trusted, "child_sha256": child_digest}


def initializer_log(material, index, revision):
    raw = artifact_bytes(material / f"node-{index}-init.log", 1 << 20)
    rows = [strict_json(line[len(INIT_PREFIX):]) for line in raw.splitlines() if line.startswith(INIT_PREFIX)]
    if (len(rows) != 1 or not isinstance(rows[0], dict) or set(rows[0]) != INIT_FIELDS
            or rows[0]["node"] != f"node-{index + 1}" or rows[0]["revision"] != revision or rows[0]["mode"] != "oidc"):
        raise ValueError("initializer transcript does not match prepared workload")
    row, counts = rows[0], rows[0]["counters"]
    if (not isinstance(counts, dict) or set(counts) != COUNTERS or not integer(row["pid"]) or not row["pid"]
            or type(row["ok"]) is not bool
            or not all(integer(counts[field]) for field in ("attempts", "writes", "installations"))
            or not all(type(counts[field]) is bool for field in ("in_flight", "failed", "denied"))):
        raise ValueError("invalid initializer counter record")
    return row


def failed_initializers(material, revision):
    owners = []
    for index in range(3):
        try:
            owners.append(initializer_log(material, index, revision))
        except (OSError, ValueError):
            # A missing terminal observation is unavailable, never zero.
            owners.append({"node": f"node-{index+1}", "counters_available": False})
    return owners


def setup_fixture(private, evidence, reservations, revision):
    material = private / "material"
    fixture = strict_json(artifact_bytes(private / "provision.stdout", 64 << 10))
    if not isinstance(fixture, dict) or not isinstance(fixture.get("nodes"), list) or len(fixture["nodes"]) != 3:
        raise ValueError("prepared OIDC cohort missing")
    public, peers = reservation_ports(reservations)
    configurations, checkpoints = [], set()
    for index, node in enumerate(fixture["nodes"]):
        name, member = f"node-{index}", f"node-{index + 1}"
        custody = material / "author-custody" / f"{name}.json"
        environment = node.get("environment") if isinstance(node, dict) else None
        if (not isinstance(environment, dict)
                or any(not re.fullmatch(r"LANTERN_[A-Z0-9_]+", key) or not isinstance(value, str) or "\x00" in value
                       for key, value in environment.items())):
            raise ValueError("invalid fixture environment")
        startup_path = material / "authority" / member / "startup.json"
        expected = {
            "LANTERN_AUTH_MODE": "oidc", "LANTERN_PORT": public[index],
            "LANTERN_DATA_DIR": str(material / f"{name}-graph"),
            "LANTERN_DATA_AUTHOR_CUSTODY_FILE": str(custody),
            GENESIS_CERTIFICATE: str(material / CERTIFICATE), GENESIS_ROSTER: str(material / ROSTER),
        }
        if (node.get("name") != name or node.get("public_origin") != "https://localhost:" + public[index]
                or node.get("peer_origin") != "https://localhost:" + peers[index] or node.get("startup_file") != str(startup_path)
                or any(environment.get(key) != value for key, value in expected.items())
                or environment.get("LANTERN_RECEIPT_MODE", "graph-only") != "graph-only"
                or "LANTERN_SECURITY_CONFIG_JSON" in environment
                or environment.get("LANTERN_DRAIN_DELAY_SECONDS") != "0"):
            raise ValueError("prepared configuration differs from owned GraphOnly listeners")
        checkpoint = artifact_path(custody).stat()
        identity = checkpoint.st_dev, checkpoint.st_ino
        if identity in checkpoints:
            raise ValueError("prepared author custody reused")
        checkpoints.add(identity)
        startup_raw = artifact_bytes(startup_path, 64 << 10)
        startup = strict_json(startup_raw)
        expected_nodes = [(f"node-{i+1}", reservations[i]["peer"], "https://localhost:" + peers[i]) for i in range(3)]
        startup_nodes = startup.get("nodes")
        if (startup.get("node") != member or not isinstance(startup_nodes, list)
                or [(row.get("name"), row.get("data_listen"), row.get("data_origin")) for row in startup_nodes] != expected_nodes):
            raise ValueError("startup JSON does not bind its provisioned private cohort")
        configurations.append(environment | {
            "LANTERN_SECURITY_CONFIG_JSON": startup_raw.decode(),
            "LANTERN_BACKUP_ENABLED": "false", "LANTERN_BACKUP_RESTORE_ON_START": "false",
        })
    prepared = fixture.get("oidc_graph_only_preparation")
    if not isinstance(prepared, dict) or set(prepared) != {"author_genesis_certificate_sha256", "author_genesis_roster_sha256", "graph_origins"}:
        raise ValueError("missing signed GraphOnly preparation")

    # The exporter profile is independently authored. Convert only its public
    # fixed-width fields to their protobuf JSON form; keep the source private.
    exported = strict_json(artifact_bytes(material / "authority" / "provision.json", 64 << 10))["profile"]
    profile = {"version": exported["Version"]}
    names = {"timeProfile": "Time"}
    for field, width in PROFILE_WIDTHS.items():
        value = exported[names.get(field, field.capitalize())]
        if not isinstance(value, list) or len(value) != width or not all(type(byte) is int and 0 <= byte <= 255 for byte in value):
            raise ValueError("invalid original authority profile")
        profile[field] = base64.b64encode(bytes(value)).decode()
    normal_profile(profile)

    cohort = {
        "certificate_sha256": prepared["author_genesis_certificate_sha256"],
        "roster_sha256": prepared["author_genesis_roster_sha256"],
        "graph_origins": prepared["graph_origins"], "profile": profile,
        "initializers": [initializer_log(material, index, revision) for index in range(3)],
    }
    for name, field, limit in ((CERTIFICATE, "certificate_sha256", 256 << 10), (ROSTER, "roster_sha256", 64 << 10)):
        raw = artifact_bytes(material / name, limit)
        if not raw or sha(raw) != cohort[field]:
            raise ValueError("prepared genesis bytes differ")
        (evidence / name).write_bytes(raw)
    validated_cohort(cohort, evidence, reservations, revision)
    if fixture.get("ca_file") != str(material / "ca.pem") or fixture.get("token_file") != str(material / "tokens.json"):
        raise ValueError("public fixture trust and credential must be separately provisioned")
    write_json(evidence / "provision.json", cohort)
    return fixture, configurations, cohort


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def request(opener, origin, path, deadline, payload, token=None):
    headers = {"Content-Type": "application/json", "Connect-Protocol-Version": "1"}
    if token is not None:
        headers["Authorization"] = "Bearer " + token
    request = urllib.request.Request(origin + path, data=json.dumps(payload).encode(), headers=headers)
    with opener.open(request, timeout=min(3, deadline.check())) as response:
        deadline.check()
        if response.status != 200:
            raise ValueError("unexpected public HTTP status")
        raw = response.read(65537)
        deadline.check()
        result = strict_json(raw)
        if not isinstance(result, dict):
            raise ValueError("public response must be a JSON Object")
        return result


def wire_smoke(fixture, cohort, children, deadline):
    context = ssl.create_default_context(cafile=str(artifact_path(Path(fixture["ca_file"]))))
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect(), urllib.request.HTTPSHandler(context=context))
    tokens = strict_json(artifact_bytes(Path(fixture["token_file"]), 4096))
    if not isinstance(tokens, list) or len(tokens) != 1 or not isinstance(tokens[0], str) or not re.fullmatch(r"lnt_m1_[A-Za-z0-9_-]{43}", tokens[0]):
        raise ValueError("expected one scoped fixture credential")
    token = tokens[0]
    members = []
    origins = [node["public_origin"] for node in fixture["nodes"]]
    for slot, origin in enumerate(origins, 1):
        while True:
            try:
                health = request(opener, origin, PUBLIC_HEALTH, deadline, {})
                caps = request(opener, origin, PUBLIC_CAPS, deadline, {})
            except urllib.error.HTTPError as error:
                error.close()
                if error.code != 503:
                    raise
            except urllib.error.URLError as error:
                if not isinstance(error.reason, (ConnectionError, TimeoutError)):
                    raise
            else:
                if health.get("status") == "SERVING_STATUS_SERVING" and caps.get("ready") is True:
                    break
            deadline.pause(.05)
        profile = normal_profile(caps.get("currentProfile"))
        if (health != {"status": "SERVING_STATUS_SERVING"} or caps.get("mode") != "AUTH_MODE_OIDC"
                or type(caps.get("protocolVersion")) is not int or caps["protocolVersion"] != 2
                or type(caps.get("currentMember")) is not int or caps["currentMember"] != slot or profile != cohort["profile"]):
            raise ValueError("public member does not serve its exact current OIDC profile")
        capability = request(opener, origin, DATA + "GetReceiptCapability", deadline, {}, token)
        if not receipt_capability_disabled(capability):
            raise ValueError("GraphOnly disclosed a Receipt capability or identity")
        members.append({"health": health, "mode": caps["mode"], "version": caps["protocolVersion"],
                        "ready": caps["ready"], "member": caps["currentMember"], "profile": profile, "capability": capability})

    vertex = {"key": "oidc-graph-only:" + secrets.token_hex(16), "string": "qualified"}
    put = request(opener, origins[0], DATA + "PutVertex", deadline, {"vertex": vertex}, token)
    if put != {"outcome": "PUT_OUTCOME_APPLIED_AND_LIVE"}:
        raise ValueError("GraphOnly write did not acknowledge the exact outcome")
    for origin, member in zip(origins, members, strict=True):
        while True:
            try:
                result = request(opener, origin, DATA + "GetVertex", deadline, {"key": vertex["key"]}, token)
            except urllib.error.HTTPError as error:
                with error:
                    if error.code != 404 or strict_json(error.read(65537)).get("code") != "not_found":
                        raise
                deadline.pause(.05)
                continue
            if result != {"vertex": vertex}:
                raise ValueError("replicated GraphOnly value differs from the acknowledged write")
            member["get"] = result
            break
    for child in children:
        child.send("probe", deadline)
    for child in children:
        check_probe(child.receive("probe", deadline), cohort, child.slot)
    wire = {"vertex": vertex, "put": put, "members": members}
    check_wire(wire, cohort["profile"])
    return wire


def retain_child(row, output):
    # The raw child pipes can contain diagnostics from document or credential
    # loading. Publish only fields from the normal child protocol.
    row = {key: value for key, value in row.items() if key not in {"stdout_sha256", "stderr_sha256"}}
    row["records"] = safe_records(row["records"])
    raw = transcript(row["records"])
    (output / f"child-{row['slot']}.stdout").write_bytes(raw)
    return row | {"stdout_sha256": sha(raw)}


def launch_ledger(children):
    return [{"slot": child.slot, "pid": child.process.pid, "nonce": child.nonce,
             "exit": child.process.returncode, "killed": child.killed, "launch_ns": child.launch_ns, "stop_ns": child.stop_ns,
             "final_counters_available": any(row.get("event") == "final" for row in child.records)}
            for child in children]


def run(root, directory, output, prepared):
    if output == root or root in output.parents or output == directory or directory in output.parents:
        raise ValueError("evidence must be outside the checkout and prepared artifacts")
    before = environment()  # Metadata only, never a probe or time acquisition.
    check_native(before, prepared["target"])
    output.mkdir(mode=0o700, exist_ok=False)
    with (directory / "OIDC-GRAPH-ONLY-ALLOCATION-CONSUMED").open("x") as allocation:
        allocation.write("consumed\n")

    window = Window()
    work, deadline = window.limit(WORK_SECONDS), window.limit(TOTAL_SECONDS)
    children, rows = [], []
    finished = threading.Event()
    receipt = {"schema": SCHEMA, "profile": PROFILE, "status": "FAIL", "source": prepared["source"],
               "prepared_sha256": prepared["digest"], "before": before, "children": rows}

    def stop_all():
        for child in list(children):
            if child.stop_ns is None and child.process.poll() is None:
                try:
                    child.send("stop", window.limit(STOP_SECONDS).cap(.5))
                except (OSError, TimeoutError, ValueError):
                    child.terminate()

    actions = ((WORK_SECONDS, stop_all), (TERMINATE_SECONDS, lambda: [c.terminate() for c in list(children)]),
               (KILL_SECONDS, lambda: [c.terminate(kill=True) for c in list(children)]))
    watcher = threading.Thread(target=watch_deadlines, args=(finished, window, actions), daemon=True)
    watcher.start()
    phase = "reservation"
    try:
        with tempfile.TemporaryDirectory(prefix=".oidc-graph-only-private-", dir=output.parent) as raw:
            private = Path(raw)
            try:
                for slot in range(1, 4):
                    work.check()
                    child = Child(directory / CHILD_BINARY, slot, secrets.token_hex(32), private, window.started, protocol=CHILD)
                    children.append(child)
                    child.send("reserve", work.cap(10), private=True)
                reservations = [child.receive("reserved", work.cap(10)) for child in children]
                public, peer = reservation_ports(reservations)
                phase = "preparation"
                started, boot_started = window.elapsed()
                preparation = work.cap(PREPARATION_SECONDS)
                command = [str(directory / FIXTURE_BINARY), "-directory", str(private / "material"),
                           "-qualify-oidc-graph-only", "-prepare-data-author-startup", str(directory / CHILD_BINARY),
                           "-authority-provisioner", str(directory / EXPORTER_BINARY),
                           "-mode", "oidc", "-ready-timeout", f"{FIXTURE_TIMEOUT}s",
                           "-public-ports", ",".join(public), "-peer-ports", ",".join(peer)]
                with (private / "provision.stdout").open("xb") as log, (private / "provision.stderr").open("xb") as errors:
                    provision_authors(command, clean_environment(), log, errors, preparation)
                fixture, configurations, cohort = setup_fixture(private, output, reservations, prepared["source"]["head"])
                preparation.check()
                completed, boot_completed = window.elapsed()
                receipt["author_preparation"] = {
                    "started_ns": started, "boottime_started_ns": boot_started,
                    "completed_ns": completed, "boottime_completed_ns": boot_completed,
                    "sha256": digest_file(output / "provision.json"),
                }

                phase = "adoption"
                for config, child in zip(configurations, children, strict=True):
                    child.send("configure", work.cap(5), environment=[key + "=" + value for key, value in sorted(config.items())])
                for child in children:
                    check_adoption(child.receive("adopted", window.limit(WIRE_SECONDS)), cohort, prepared, child.slot)
                phase = "wire"
                receipt["wire"] = wire_smoke(fixture, cohort, children, window.limit(WIRE_SECONDS))
                phase = "shutdown"
                stop_all()
                for child in children:
                    for event in ("stop_requested", "app_returned", "cleanup_returned", "final"):
                        child.receive(event, deadline)
                    rows.append(retain_child(child.wait(deadline, prepared["child_sha256"]), output))
                phase = "finalization"
                receipt["after"] = environment()
                if snapshot(root) != prepared["source"]:
                    raise ValueError("source changed during proof")
            except Exception as error:
                receipt["failure"] = {"phase": phase, "kind": type(error).__name__}
                if phase == "preparation":
                    receipt["initializers_observed"] = failed_initializers(private / "material", prepared["source"]["head"])
            finally:
                stop_all()
                for child in children:
                    try:
                        if child.process.poll() is None:
                            try:
                                child.process.wait(timeout=min(2, deadline.check()))
                            except (subprocess.TimeoutExpired, TimeoutError):
                                child.terminate(kill=True)
                                child.process.wait(timeout=2)
                        child.reader.join(timeout=2)
                        child.process.stdin.close()
                        child.process.stdout.close()
                        child.stderr.close()
                        if not any(row["slot"] == child.slot for row in rows):
                            rows.append(retain_child(child.failure_row(prepared["child_sha256"]), output))
                    except Exception as error:
                        receipt.setdefault("cleanup_failures", []).append({"slot": child.slot, "kind": type(error).__name__})
    except Exception as error:
        receipt.setdefault("failure", {"phase": "private_cleanup", "kind": type(error).__name__})
    finally:
        finished.set()
        watcher.join(timeout=1)
        receipt["elapsed_ns"], receipt["boottime_elapsed_ns"] = window.elapsed()
        receipt["final_elapsed_ns"] = max(window.elapsed())
        receipt["launch_ledger"] = launch_ledger(children)
        if watcher.is_alive() or receipt["final_elapsed_ns"] > TOTAL_SECONDS * NANOSECONDS:
            receipt.setdefault("failure", {"phase": "deadline", "kind": "TimeoutError"})
        if "failure" not in receipt and "cleanup_failures" not in receipt:
            try:
                receipt["status"] = "PASS"
                receipt["totals"] = verify(receipt, prepared, output, require_totals=False)
                receipt["final_elapsed_ns"] = max(window.elapsed())
                deadline.check()
            except Exception as error:
                receipt["status"] = "FAIL"
                receipt["failure"] = {"phase": "verification", "kind": type(error).__name__}
        write_json(output / "receipt.json", receipt)
    return receipt


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("prepare", "run", "verify"))
    parser.add_argument("--root", type=Path, required=True)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--go", type=Path)
    parser.add_argument("--prepared-sha256")
    parser.add_argument("--evidence", type=Path)
    parser.add_argument("--trusted-receipt-sha256")
    parser.add_argument("--execute", action="store_true")
    args = parser.parse_args()
    root, directory = args.root.resolve(), args.prepared.resolve()
    if args.action == "prepare":
        if not args.go or not args.go.is_absolute():
            parser.error("prepare requires the absolute pinned Go executable")
        print(json.dumps({"prepared_sha256": prepare(root, directory, str(args.go))}))
        return
    if not args.prepared_sha256 or not args.evidence:
        parser.error("trusted preparation digest and evidence directory required")
    evidence = args.evidence.resolve()
    prepared = load_prepared(root, directory, args.prepared_sha256)
    if args.action == "run":
        if not args.execute:
            parser.error("run starts the allocated real source owners; explicit --execute required")
        result = run(root, directory, evidence, prepared)
        print(json.dumps({"status": result["status"], "receipt_sha256": digest_file(evidence / "receipt.json")}))
        raise SystemExit(0 if result["status"] == "PASS" else 1)
    raw = artifact_bytes(evidence / "receipt.json", MANIFEST_LIMIT)
    if not args.trusted_receipt_sha256 or sha(raw) != args.trusted_receipt_sha256:
        raise ValueError("trusted same-run receipt digest required")
    receipt = strict_json(raw, MANIFEST_LIMIT)
    if environment() != receipt.get("before"):
        raise ValueError("receipt belongs to another selected environment")
    print(json.dumps(verify(receipt, prepared, evidence)))


if __name__ == "__main__":
    main()
