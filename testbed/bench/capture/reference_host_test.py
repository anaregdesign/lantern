import os
import tempfile
import unittest
from pathlib import Path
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
            (workload / "memory.swap.max").write_text("max")
            (root / "cpu.max").write_text("200000 100000")
            recorded = reference_host.collect_cgroup(root, workload, problems)
            self.assertEqual(recorded[-1]["cpu.max"], "200000 100000")
            self.assertTrue(any("zero" in problem for problem in problems), problems)
            self.assertTrue(any("tighter resource limit" in problem for problem in problems), problems)

    def test_storage_records_and_distinguishes_local_and_virtual_backing(self):
        with tempfile.TemporaryDirectory() as scratch:
            root = Path(scratch)
            data = root / "data"
            data.mkdir()
            filesystem = data.stat().st_dev
            number = f"{os.major(filesystem)}:{os.minor(filesystem)}"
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
            result = reference_host.collect_storage(data, sysfs, problems)
            self.assertEqual(problems, [])
            self.assertEqual(result["backing_devices"], [{"device": "nvme2n3", "transport": "pcie"}])

            virtio = sysfs / "devices" / "vda"
            virtio.mkdir()
            (members / virtio.name).symlink_to(virtio)
            result = reference_host.collect_storage(data, sysfs, problems)
            self.assertIn({"device": "vda", "transport": None}, result["backing_devices"])
            self.assertTrue(any("Linux-visible PCIe NVMe" in problem for problem in problems), problems)

            (members / virtio.name).unlink()
            transport.write_text("tcp\n")
            missing = []
            reference_host.collect_storage(data, sysfs, missing)
            self.assertTrue(any("Linux-visible PCIe NVMe" in problem for problem in missing), missing)

    def test_linux_probe_rejects_process_affinity_below_the_profile(self):
        with patch.object(reference_host.platform, "system", return_value="Linux"), \
                patch.object(reference_host.os, "sched_getaffinity", return_value={0, 1, 2, 3}, create=True):
            report = reference_host.preflight([])
        self.assertEqual(report["process_affinity"], [0, 1, 2, 3])
        self.assertIn("the workload process must have affinity to at least 8 CPUs", report["problems"])
        self.assertFalse(report["matches_visible_profile"])

    def test_non_linux_probe_returns_failure_evidence(self):
        with patch.object(reference_host.platform, "system", return_value="Darwin"):
            report = reference_host.preflight([Path("/tmp")])
        self.assertFalse(report["matches_visible_profile"])
        self.assertEqual(report["problems"], ["the reference workload requires Linux arm64"])


if __name__ == "__main__":
    unittest.main()
