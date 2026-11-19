#!/usr/bin/env python3
"""Capture the node-local PCI facts needed by the PR #91 live assertions."""

import argparse
import json
from pathlib import Path


PCI = Path("/sys/bus/pci/devices")


def read(path):
    try:
        return path.read_text().strip()
    except FileNotFoundError:
        return None


def link_name(path):
    return path.resolve().name if path.is_symlink() else None


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--node", required=True, help="Kubernetes node name")
    args = parser.parse_args()
    devices = []
    for path in sorted(PCI.iterdir()):
        if read(path / "vendor") != "0x1002":
            continue
        vf_links = sorted(path.glob("virtfn*"), key=lambda p: int(p.name[6:]))
        num_vfs = read(path / "sriov_numvfs")
        memory = read(path / "mem_info_vram_total")
        devices.append({
            "bdf": path.name,
            "deviceID": read(path / "device"),
            "driver": link_name(path / "driver") or "",
            "parentBDF": link_name(path / "physfn"),
            "vfBDFs": [link_name(link) for link in vf_links],
            "numVFs": int(num_vfs) if num_vfs is not None else 0,
            "memoryBytes": int(memory) if memory is not None else None,
            "iommuGroup": link_name(path / "iommu_group"),
        })
    if not devices:
        parser.error("no AMD PCI functions found")
    print(json.dumps({"node": args.node, "devices": devices}, indent=2))


if __name__ == "__main__":
    main()
