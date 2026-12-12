"""Network-free checks for the independent normal OIDC GraphOnly receipt."""

import base64
from copy import deepcopy
import json
from pathlib import Path
import tempfile
import time
import unittest
from unittest.mock import patch

import oidc_graph_only_source as source
from deadline import Window
from oidc_graph_only_receipt import CERTIFICATE, CHILD, INIT_PREFIX, PROFILE_WIDTHS, ROSTER, verify
from receipt import GENESIS_CERTIFICATE, GENESIS_ROSTER, sha


REVISION = "f" * 40
ORIGINS = [f"{i:032x}" for i in (1, 2, 3)]
COUNTS = {"attempts": 2, "writes": 2, "installations": 1, "in_flight": False, "failed": False, "denied": False}
PROFILE = {"version": 2, **{key: base64.b64encode(bytes([i]) * width).decode()
                          for i, (key, width) in enumerate(PROFILE_WIDTHS.items(), 1)}}
NATIVE = {"system": "Linux", "kernel": "synthetic", "machine": "arm64", "boot_sha256": "a" * 64,
          "namespace": "time:[1]", "offsets_sha256": "b" * 64, "source_sha256": sha(b"server time.asia.apple.com\n"),
          "source_path": "/etc/ntp.conf", "source_read_only": True, "capabilities": ["CapEff:\t0"]}
MANIFEST = {"source": {"head": REVISION}, "digest": "a" * 64, "target": ["linux", "arm64"], "child_sha256": "b" * 64}
SECRETS = ("sample-private-startup-material", "lnt_m1_" + "f" * 43, "sample-private-process-detail")


class StubProcess:
    def __init__(self, slot):
        self.pid = 500 + slot
        self.returncode = None
        self.stdin = self.stdout = self

    def close(self):
        pass

    def poll(self):
        return self.returncode

    def wait(self, timeout):
        self.returncode = 0

    def join(self, timeout):
        pass


class StubChild:
    def __init__(self, binary, slot, nonce, directory, started, protocol):
        if binary.name != source.CHILD_BINARY or protocol != CHILD:
            raise ValueError("incorrect synthetic profile invocation")
        self.started, self.slot, self.nonce = started, slot, nonce
        self.launch_ns = 0
        self.stop_ns, self.killed = None, False
        self.process = StubProcess(slot)
        self.reader = self.stderr = self.process
        self.records = []
        self.certificate, self.roster = None, None
        (directory / f"child-{slot}.stderr").write_text(SECRETS[2])

    def send(self, event, deadline, **body):
        deadline.check()
        if event == "configure":
            material = dict(item.split("=", 1) for item in body["environment"])
            assert SECRETS[0] in material["LANTERN_SECURITY_CONFIG_JSON"]
            self.certificate = sha(Path(material[GENESIS_CERTIFICATE]).read_bytes())
            self.roster = sha(Path(material[GENESIS_ROSTER]).read_bytes())
        if event == "stop":
            self.stop_ns = time.monotonic_ns() - self.started

    def receive(self, event, deadline):
        deadline.check()
        slot = self.slot
        specific = {
            "reserved": {"public": f"[::]:51{slot:03}", "peer": f"127.0.0.1:52{slot:03}"},
            "adopted": {"mode": "oidc", "revision": REVISION, "goos": "linux", "goarch": "arm64",
                        "initializers": 1, "node": f"node-{slot}", "origin": ORIGINS[slot - 1],
                        "author_genesis_certificate_sha256": self.certificate, "author_genesis_roster_sha256": self.roster},
            "probe": {"ok": True, "origin": ORIGINS[slot - 1], "required_snapshot_format": "graph-only",
                      "peer_origins": [value for value in ORIGINS if value != ORIGINS[slot - 1]], "error": SECRETS[2]},
            "app_returned": {"ok": True},
            "final": {"mode": "oidc", "app_ok": True, "closed_refused": True,
                      "counters": COUNTS, "repeat": COUNTS, "origin": ORIGINS[slot - 1]},
        }.get(event, {})
        row = {"event": event, "pid": self.process.pid, "nonce": self.nonce, "elapsed_ns": len(self.records),
               "received_ns": time.monotonic_ns() - self.started} | specific
        self.records.append(row)
        return row

    def wait(self, deadline, digest):
        self.process.wait(timeout=deadline.check())
        return self.row(digest)

    def failure_row(self, digest):
        return self.row(digest)

    def row(self, digest):
        return {"slot": self.slot, "nonce": self.nonce, "pid": self.process.pid, "launch_ns": self.launch_ns,
                "stop_ns": self.stop_ns, "wait_ns": time.monotonic_ns() - self.started, "exit": self.process.returncode,
                "killed": self.killed, "binary_sha256": digest, "records": self.records,
                "stdout_sha256": sha(b""), "stderr_sha256": sha(SECRETS[2].encode())}


def provision(command, environment, log, errors, deadline):
    deadline.check()
    if command[command.index("-authority-provisioner") + 1].split("/")[-1] != source.EXPORTER_BINARY or "-serve" in command:
        raise ValueError("prep used external or serving executable")
    material = Path(command[command.index("-directory") + 1])
    material.mkdir()
    (material / "authority").mkdir()
    (material / "author-custody").mkdir()
    (material / CERTIFICATE).write_bytes(b"signed certificate (synthetic)")
    (material / ROSTER).write_bytes(b"signed roster (synthetic)")
    source.write_json(material / "tokens.json", [SECRETS[1]])
    (material / "ca.pem").write_bytes(b"synthetic public certificate")
    names = {"timeProfile": "Time"}
    exported = {"Version": 2, **{names.get(key, key.capitalize()): list(base64.b64decode(PROFILE[key])) for key in PROFILE_WIDTHS}}
    source.write_json(material / "authority" / "provision.json", {"profile": exported, "private": SECRETS[0]})
    public = command[command.index("-public-ports") + 1].split(",")
    peers = command[command.index("-peer-ports") + 1].split(",")
    startup_nodes = [{"name": f"node-{index+1}", "data_listen": f"127.0.0.1:{port}", "data_origin": f"https://localhost:{port}"}
                     for index, port in enumerate(peers)]
    nodes = []
    for i, public_port in enumerate(public):
        name, node = f"node-{i}", f"node-{i+1}"
        startup = material / "authority" / node / "startup.json"
        startup.parent.mkdir()
        source.write_json(startup, {"node": node, "nodes": startup_nodes, "private": SECRETS[0]})
        custody = material / "author-custody" / (name + ".json")
        custody.write_text(SECRETS[0])
        nodes.append({"name": name, "public_origin": f"https://localhost:{public_port}", "peer_origin": startup_nodes[i]["data_origin"],
                      "startup_file": str(startup), "environment": {"LANTERN_AUTH_MODE": "oidc", "LANTERN_PORT": public_port,
                      "LANTERN_DATA_DIR": str(material / f"{name}-graph"), "LANTERN_DRAIN_DELAY_SECONDS": "0",
                      "LANTERN_DATA_AUTHOR_CUSTODY_FILE": str(custody), GENESIS_CERTIFICATE: str(material / CERTIFICATE),
                      GENESIS_ROSTER: str(material / ROSTER)}})
        init = {"revision": REVISION, "mode": "oidc", "node": node, "ok": True, "counters": COUNTS, "pid": 300 + i}
        (material / (name + "-init.log")).write_bytes(SECRETS[2].encode() + b"\n" + INIT_PREFIX + json.dumps(init).encode() + b"\n")
    result = {"nodes": nodes, "ca_file": str(material / "ca.pem"), "token_file": str(material / "tokens.json"),
              "oidc_graph_only_preparation": {"author_genesis_certificate_sha256": sha((material / CERTIFICATE).read_bytes()),
                                              "author_genesis_roster_sha256": sha((material / ROSTER).read_bytes()),
                                              "graph_origins": ORIGINS}}
    log.write(json.dumps(result).encode())
    errors.write(SECRETS[2].encode())


class OIDCGraphOnlySourceTest(unittest.TestCase):
    def test_synthetic_cohort_and_passive_receipt(self):
        with tempfile.TemporaryDirectory() as temp:
            base = Path(temp).resolve()
            root, prepared, output = (base / part for part in ("source", "prepared", "evidence"))
            root.mkdir()
            prepared.mkdir()
            puts, gets = [], []

            def request(_opener, origin, path, deadline, payload, token=None):
                deadline.check()
                slot = int(origin[-1])
                if path == source.PUBLIC_HEALTH:
                    self.assertIsNone(token)
                    return {"status": "SERVING_STATUS_SERVING"}
                if path == source.PUBLIC_CAPS:
                    self.assertIsNone(token)
                    return {"ready": True, "mode": "AUTH_MODE_OIDC", "protocolVersion": 2,
                            "currentMember": slot, "currentProfile": PROFILE}
                self.assertEqual(token, SECRETS[1])
                if path == source.DATA + "GetReceiptCapability":
                    return {}
                if path == source.DATA + "PutVertex":
                    self.assertEqual(slot, 1)
                    puts.append(payload["vertex"])
                    return {"outcome": "PUT_OUTCOME_APPLIED_AND_LIVE"}
                if path == source.DATA + "GetVertex":
                    self.assertEqual(payload, {"key": puts[0]["key"]})
                    gets.append(slot)
                    return {"vertex": puts[0]}
                raise ValueError("unexpected public request")

            with (patch.object(source, "environment", return_value=NATIVE),
                  patch.object(source, "snapshot", return_value=MANIFEST["source"]),
                  patch.object(source, "Window", return_value=Window(time.monotonic_ns, time.monotonic_ns)),
                  patch.object(source, "Child", StubChild), patch.object(source, "provision_authors", side_effect=provision),
                  patch.object(source, "request", side_effect=request), patch.object(source.ssl, "create_default_context")):
                receipt = source.run(root, prepared, output, MANIFEST)
                self.assertEqual(receipt["status"], "PASS", receipt.get("failure"))
                with self.assertRaises(FileExistsError):
                    source.run(root, prepared, base / "retry", MANIFEST)
            self.assertEqual(gets, [1, 2, 3])
            self.assertEqual(len(puts), 1)
            self.assertEqual(receipt["totals"], {"owners": 6, "attempts": 12, "writes": 12,
                                               "initialization": {"owners": 3, "attempts": 6, "writes": 6},
                                               "serving": {"owners": 3, "attempts": 6, "writes": 6}})
            self.assertEqual(verify(receipt, MANIFEST, output), receipt["totals"])
            self.assertFalse(list(base.glob(".oidc-graph-only-private-*")))
            observed = b"".join(path.read_bytes() for path in output.iterdir())
            for private in SECRETS:
                self.assertNotIn(private.encode(), observed)
            self.assertFalse(any(path.suffix == ".stderr" for path in output.iterdir()))

            rejects = {
                "changed target": lambda r: r["before"].update(machine="amd64"),
                "missing wire": lambda r: r["wire"]["members"].pop(),
                "wrong current member": lambda r: r["wire"]["members"][0].update(member=2),
                "enabled Receipt": lambda r: r["wire"]["members"][0].update(capability={"enabled": True}),
                "different read": lambda r: r["wire"]["members"][2].update(get={"vertex": {"key": "wrong"}}),
                "different probe Origin": lambda r: r["children"][0]["records"][2].update(origin=ORIGINS[1]),
                "temp stopped after limit": lambda r: r.update(boottime_elapsed_ns=181 * 10**9),
            }
            for name, mutate in rejects.items():
                with self.subTest(name=name):
                    changed = deepcopy(receipt)
                    mutate(changed)
                    with self.assertRaises(ValueError):
                        verify(changed, MANIFEST, output)
            excess = deepcopy(receipt)
            terminal = excess["children"][0]["records"][-1]
            terminal["counters"] = terminal["counters"] | {"attempts": 3}
            terminal["repeat"] = terminal["counters"].copy()
            changed_stdout = source.transcript(excess["children"][0]["records"])
            (output / "child-1.stdout").write_bytes(changed_stdout)
            excess["children"][0]["stdout_sha256"] = sha(changed_stdout)
            with self.assertRaisesRegex(ValueError, "12/12"):
                verify(excess, MANIFEST, output)

    def test_no_execute_does_not_allocate(self):
        args = ["oidc_graph_only_source.py", "run", "--root", "/unused", "--prepared", "/unused",
                "--prepared-sha256", "digest", "--evidence", "/unused"]
        with patch("sys.argv", args), patch.object(source, "load_prepared", return_value={}), patch.object(source, "run") as run:
            with self.assertRaises(SystemExit) as error:
                source.main()
            self.assertEqual(error.exception.code, 2)
            run.assert_not_called()


if __name__ == "__main__":
    unittest.main()
