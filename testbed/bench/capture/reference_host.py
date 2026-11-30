"""Record the Linux arm64, 8 vCPU, 8 GiB local-NVMe preflight for #2274."""

import argparse
import json
import os
import platform
import re
import sys
from pathlib import Path


MEMORY_BYTES = 8 * 1024**3
CPUS = 8


def mount_path(field):
    return Path(re.sub(r"\\([0-7]{3})", lambda match: chr(int(match[1], 8)), field))


def cgroup_path(mountinfo, membership):
    group = next(
        (Path(line[3:]) for line in membership.splitlines() if line.startswith("0::")),
        None,
    )
    if group is None or not group.is_absolute():
        raise ValueError("missing cgroup v2 membership")
    matches = []
    for line in mountinfo.splitlines():
        source, _, filesystem = line.partition(" - ")
        if filesystem.split()[:1] != ["cgroup2"]:
            continue
        fields = source.split()
        root = mount_path(fields[3])
        if group.is_relative_to(root):
            mount = mount_path(fields[4])
            matches.append((root, mount, mount / group.relative_to(root)))
    if not matches:
        raise ValueError("no cgroup v2 mount contains this process")
    _, mount, group_path = max(matches, key=lambda entry: len(entry[0].parts))
    return mount, group_path


def cpu_limit(raw):
    quota, period = raw.split()
    period = int(period)
    if period <= 0:
        raise ValueError(f"invalid cpu.max: {raw}")
    return (None if quota == "max" else int(quota), period)


def cpuset_size(raw):
    if not raw:
        return 0
    count = 0
    for entry in raw.split(","):
        start, _, end = entry.partition("-")
        first, last = int(start), int(end or start)
        if first < 0 or first > last:
            raise ValueError(f"invalid effective cpuset: {raw}")
        count += last - first + 1
    return count


def collect_cgroup(mount, group_path, problems):
    levels = []
    path = group_path
    while True:
        limits = {"path": str(path)}
        for name in ("cpu.max", "memory.max", "memory.swap.max", "cpuset.cpus.effective"):
            if (path / name).is_file():
                limits[name] = (path / name).read_text().strip()
        levels.append(limits)
        if path == mount:
            break
        path = path.parent
    leaf = levels[0]
    quota, period = cpu_limit(leaf["cpu.max"])
    if quota != CPUS * period:
        problems.append("the workload cgroup must set an explicit 8 vCPU quota")
    if cpuset_size(leaf["cpuset.cpus.effective"]) < CPUS:
        problems.append("the workload cgroup must have at least 8 effective CPUs")
    if leaf["memory.max"] != str(MEMORY_BYTES):
        problems.append("the workload cgroup must set memory.max to 8 GiB")
    if leaf["memory.swap.max"] != "0":
        problems.append("the workload cgroup must set memory.swap.max to zero")
    for ancestor in levels[1:]:
        quota, period = cpu_limit(ancestor.get("cpu.max", "max 100000"))
        memory = ancestor.get("memory.max", "max")
        if ((quota is not None and quota < CPUS * period)
                or (memory != "max" and int(memory) < MEMORY_BYTES)):
            problems.append(f"a visible ancestor has a tighter resource limit at {ancestor['path']}")
    return levels


def backing_devices(node, nvme_class):
    slaves = node / "slaves"
    if slaves.is_dir():
        members = sorted(slaves.iterdir())
        if members:
            return [device for member in members for device in backing_devices(member.resolve(strict=True), nvme_class)]
    disk = node.parent.name if (node / "partition").is_file() else node.name
    controller = re.fullmatch(r"(nvme[0-9]+)n[0-9]+", disk)
    transport = None
    if controller:
        field = nvme_class / controller[1] / "transport"
        if field.is_file():
            transport = field.read_text().strip()
    return [{"device": disk, "transport": transport}]


def collect_storage(path, sysfs, problems):
    path = path.resolve(strict=True)
    if not path.is_dir():
        raise ValueError(f"workload storage path is not a directory: {path}")
    dev = path.stat().st_dev
    major_minor = f"{os.major(dev)}:{os.minor(dev)}"
    node = sysfs / "dev" / "block" / major_minor
    devices = backing_devices(node.resolve(strict=True), sysfs / "class" / "nvme") if node.exists() else []
    if not devices or any(d["transport"] != "pcie" for d in devices):
        problems.append(f"storage for {path} does not resolve to Linux-visible PCIe NVMe devices")
    return {"path": str(path), "major_minor": major_minor, "backing_devices": devices}


def preflight(storage):
    system, arch = platform.system(), platform.machine()
    result = {"system": system, "architecture": arch, "kernel": platform.release(), "storage": [], "cgroups": []}
    problems = []
    if system != "Linux" or arch not in {"aarch64", "arm64"}:
        problems.append("the reference workload requires Linux arm64")
    if system == "Linux":
        proc = Path("/proc")
        try:
            affinity = sorted(os.sched_getaffinity(0))
            result["process_affinity"] = affinity
            if len(affinity) < CPUS:
                problems.append("the workload process must have affinity to at least 8 CPUs")
            memtotal = next(line for line in (proc / "meminfo").read_text().splitlines() if line.startswith("MemTotal:"))
            result["host_memory_kib"] = int(memtotal.split()[1])
            if result["host_memory_kib"] * 1024 < MEMORY_BYTES:
                problems.append("the visible Linux memory is below the workload cgroup limit")
            mount, group = cgroup_path((proc / "self/mountinfo").read_text(), (proc / "self/cgroup").read_text())
            result["cgroups"] = collect_cgroup(mount, group, problems)
        except (OSError, ValueError, KeyError, IndexError, StopIteration) as err:
            problems.append(f"cannot verify workload cgroup: {err}")
        for path in storage:
            try:
                result["storage"].append(collect_storage(path, Path("/sys"), problems))
            except (OSError, ValueError) as err:
                problems.append(f"cannot verify workload storage {path}: {err}")
    result["problems"] = problems
    result["matches_visible_profile"] = not problems
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--storage", action="append", required=True, type=Path,
                        help="existing directory for Graph, Search, staging, or backup data (repeat for each mount)")
    result = preflight(parser.parse_args().storage)
    print(json.dumps(result, indent=2, sort_keys=True))
    return 0 if result["matches_visible_profile"] else 1


if __name__ == "__main__":
    sys.exit(main())
