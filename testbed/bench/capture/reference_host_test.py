import io
import json
import os
import tempfile
from contextlib import redirect_stdout
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import reference_host


class ReferenceHostTest(unittest.TestCase):
    def test_cgroup_v2_uses_the_visible_mount_root(self):
        mountinfo = (
            "28 18 0:25 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n"
            "29 18 0:25 /work /scope\\040mount rw - cgroup2 cgroup rw\n"
        )
        self.assertEqual(
            reference_host.cgroup_path(mountinfo, "0::/work/run\n"),
            (Path("/scope mount"), Path("/scope mount/run")),
        )
        private_mount = "28 18 0:25 / /sys/fs/cgroup ro - cgroup2 cgroup rw\n"
        self.assertEqual(
            reference_host.cgroup_path(private_mount, "0::/\n"),
            (Path("/sys/fs/cgroup"), Path("/sys/fs/cgroup")),
        )
        with self.assertRaisesRegex(ValueError, "missing cgroup v2"):
            reference_host.cgroup_path(mountinfo, "1:memory:/work\n")

    def test_cgroup_rejects_swap_and_tighter_ancestor_limits(self):
        with tempfile.TemporaryDirectory() as scratch:
            root = Path(scratch)
            workload = root / "container"
            workload.mkdir()
            for name, value in {
                "cpu.max": "1600000 200000",
                "memory.max": str(8 * 1024**3),
                "memory.swap.max": "0",
                "cpuset.cpus.effective": "0-4,6-9",
            }.items():
                (workload / name).write_text(value)
            problems = []
            recorded = reference_host.collect_cgroup(root, workload, problems)
            self.assertEqual(problems, [])
            self.assertEqual(recorded[0]["cpu.max"], "1600000 200000")
            pinned = []
            reference_host.collect_cgroup(root, workload, pinned, pinned=True)
            self.assertEqual(pinned, ["the Docker workload cgroup must have exactly 8 effective CPUs"])
            (workload / "memory.swap.max").write_text("max")
            (root / "cpu.max").write_text("200000 100000")
            recorded = reference_host.collect_cgroup(root, workload, problems)
            self.assertEqual(recorded[-1]["cpu.max"], "200000 100000")
            self.assertTrue(any("zero" in problem for problem in problems), problems)
            self.assertTrue(any("tighter resource limit" in problem for problem in problems), problems)

    def test_storage_records_and_distinguishes_local_and_virtual_backing(self):
        with tempfile.TemporaryDirectory() as scratch:
            root = Path(scratch)
            data = root.resolve() / "data"
            data.mkdir()
            filesystem = data.stat().st_dev
            number = f"{os.major(filesystem)}:{os.minor(filesystem)}"
            mountinfo = f"41 18 {number} / / rw - ext4 /dev/mapper/workload rw\n"
            sysfs = root / "sys"
            dev = sysfs / "dev" / "block" / number
            dev.parent.mkdir(parents=True)

            partition = sysfs / "devices" / "nvme2n3" / "nvme2n3p1"
            partition.mkdir(parents=True)
            (partition / "partition").touch()
            transport = sysfs / "class" / "nvme" / "nvme2" / "transport"
            transport.parent.mkdir(parents=True)
            transport.write_text("pcie\n")
            volume = sysfs / "devices" / "dm-0"
            members = volume / "slaves"
            members.mkdir(parents=True)
            (members / partition.name).symlink_to(partition)
            dev.symlink_to(volume)

            problems = []
            result = reference_host.collect_storage(data, sysfs, problems, mountinfo)
            self.assertEqual(problems, [])
            self.assertEqual(result["backing_devices"], [{"device": "nvme2n3", "transport": "pcie"}])

            virtio = sysfs / "devices" / "vda"
            virtio.mkdir()
            (members / virtio.name).symlink_to(virtio)
            result = reference_host.collect_storage(data, sysfs, problems, mountinfo)
            self.assertIn({"device": "vda", "transport": None}, result["backing_devices"])
            self.assertTrue(any("Linux-visible PCIe NVMe" in problem for problem in problems), problems)

            docker_mount = f"42 41 {number} /docker-volume {data} rw - ext4 /dev/vda1 rw\n"
            docker = []
            reference_host.collect_storage(data, sysfs, docker, docker_mount, reference_host.DOCKER_VOLUME)
            self.assertEqual(docker, [])
            reference_host.collect_storage(data, sysfs, docker, mountinfo, reference_host.DOCKER_VOLUME)
            self.assertIn(f"storage for {data} must be a separate mounted Linux block volume", docker)

            (members / virtio.name).unlink()
            transport.write_text("tcp\n")
            missing = []
            reference_host.collect_storage(data, sysfs, missing, mountinfo)
            self.assertTrue(any("Linux-visible PCIe NVMe" in problem for problem in missing), missing)

    def test_linux_probe_rejects_process_affinity_below_the_profile(self):
        with patch.object(reference_host.platform, "system", return_value="Linux"), \
                patch.object(reference_host.os, "sched_getaffinity", return_value={0, 1, 2, 3}, create=True):
            report = reference_host.preflight([])
        self.assertEqual(report["process_affinity"], [0, 1, 2, 3])
        self.assertIn("the workload process must have affinity to at least 8 CPUs", report["problems"])
        self.assertFalse(report["matches_visible_profile"])

    def test_storage_mount_and_headroom(self):
        mounts = (
            "41 18 259:4 / / rw - ext4 /dev/nvme0n1p1 rw\n"
            "42 41 259:5 / /scratch rw - xfs /dev/nvme0n1p2 rw\n"
            "43 42 259:5 /backup /scratch/backup\\040data rw - xfs /dev/nvme0n1p2 rw\n"
        )
        self.assertEqual(
            reference_host.storage_mount(Path("/scratch/backup data/cohort"), "259:5", mounts),
            {"mount": "/scratch/backup data", "filesystem": "xfs"},
        )
        stats = SimpleNamespace(f_blocks=110, f_bfree=50, f_bavail=40, f_frsize=4096)
        self.assertEqual(reference_host.storage_capacity(stats), {
            "used_bytes": 60 * 4096,
            "available_bytes": 40 * 4096,
            "usable_bytes": 100 * 4096,
            "additional_bytes_at_80_percent": 20 * 4096,
        })
        stats.f_bfree, stats.f_bavail = 20, 10
        self.assertEqual(reference_host.storage_capacity(stats)["additional_bytes_at_80_percent"], 0)

    def test_peak_storage_combines_named_mounts_on_one_filesystem(self):
        samples = [
            {"path": "/serving", "major_minor": "254:1", "filesystem": "ext4", "used_bytes": 600, "usable_bytes": 1000},
            {"path": "/staging", "major_minor": "254:1", "filesystem": "ext4", "used_bytes": 610, "usable_bytes": 1000},
            {"path": "/backup", "major_minor": "254:2", "filesystem": "ext4", "used_bytes": 500, "usable_bytes": 1000},
        ]
        increments = [
            ("serving writes", "/serving", 70),
            ("restore", "/staging", 90),
            ("compaction scratch", "/staging", 31),
            ("backup", "/backup", 250),
        ]
        report = reference_host.peak_storage_plan(samples, increments)
        self.assertFalse(report["fits"])
        self.assertEqual(
            report["problems"],
            ["filesystem 254:1 would exceed 80% usable capacity by 1 B"],
        )
        shared, separate = report["filesystems"]
        self.assertEqual(shared["paths"], ["/serving", "/staging"])
        self.assertEqual(shared["headroom_bytes"], 190)
        self.assertEqual(shared["planned_growth_bytes"], 191)
        self.assertEqual(shared["headroom_after_peak_bytes"], -1)
        self.assertEqual(separate["headroom_after_peak_bytes"], 50)
        increments[2] = ("compaction scratch", "/staging", 30)
        at_limit = reference_host.peak_storage_plan(samples, increments)
        self.assertTrue(at_limit["fits"])
        self.assertEqual(at_limit["filesystems"][0]["headroom_after_peak_bytes"], 0)

    def test_peak_storage_refuses_unsampled_paths_and_existing_overage(self):
        samples = [
            {"path": "/graph", "major_minor": "254:1", "filesystem": "ext4", "used_bytes": 801, "usable_bytes": 1000},
        ]
        result = reference_host.peak_storage_plan(samples, [("backup", "/typo", 0)])
        self.assertFalse(result["fits"])
        self.assertEqual(result["problems"], [
            "peak growth for backup has no storage sample for /typo",
            "filesystem 254:1 would exceed 80% usable capacity by 1 B",
        ])

    def test_peak_storage_cli_returns_refusal_with_the_plan(self):
        path = str(Path("/graph").resolve())
        report = {
            "storage": [{"path": path, "major_minor": "254:1", "filesystem": "ext4",
                         "used_bytes": 799, "usable_bytes": 1000}],
            "matches_visible_profile": True,
        }
        args = ["reference_host.py", "--storage", path, "--peak-growth", "backup", path, "2"]
        with patch.object(reference_host, "preflight", return_value=report), \
                patch.object(reference_host.sys, "argv", args), redirect_stdout(io.StringIO()) as stdout:
            self.assertEqual(reference_host.main(), 1)
        self.assertTrue(json.loads(stdout.getvalue())["matches_visible_profile"])
        self.assertFalse(json.loads(stdout.getvalue())["peak_storage_plan"]["fits"])

    def test_non_linux_probe_returns_failure_evidence(self):
        with patch.object(reference_host.platform, "system", return_value="Darwin"):
            report = reference_host.preflight([Path("/tmp")])
        self.assertFalse(report["matches_visible_profile"])
        self.assertEqual(report["problems"], ["the reference workload requires Linux arm64"])


if __name__ == "__main__":
    unittest.main()
