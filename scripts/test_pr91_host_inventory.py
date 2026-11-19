#!/usr/bin/env python3
"""Self-check for the node-local PR #91 inventory capture."""

import contextlib
import importlib.util
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path


SCRIPT = Path(__file__).with_name("pr91-host-inventory.py")
SPEC = importlib.util.spec_from_file_location("pr91_host_inventory", SCRIPT)
MODULE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MODULE)


class InventoryTest(unittest.TestCase):
    def test_gim_pf_and_vf_relationship(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            pci = root / "pci"
            pci.mkdir()
            pf = pci / "0000:0a:00.0"
            vf = pci / "0000:0a:02.0"
            pf.mkdir()
            vf.mkdir()
            driver = root / "gim"
            driver.mkdir()
            (pf / "vendor").write_text("0x1002\n")
            (vf / "vendor").write_text("0x1002\n")
            (pf / "device").write_text("0x74a1\n")
            (pf / "sriov_numvfs").write_text("1\n")
            (pf / "mem_info_vram_total").write_text("2000\n")
            (pf / "driver").symlink_to(driver)
            (pf / "virtfn0").symlink_to(vf)
            (vf / "physfn").symlink_to(pf)
            MODULE.PCI = pci
            output = io.StringIO()
            old_argv = sys.argv
            sys.argv = [str(SCRIPT), "--node", "test-node"]
            try:
                with contextlib.redirect_stdout(output):
                    MODULE.main()
            finally:
                sys.argv = old_argv
            devices = {item["bdf"]: item for item in json.loads(output.getvalue())["devices"]}
            self.assertEqual(devices[pf.name]["vfBDFs"], [vf.name])
            self.assertEqual(devices[vf.name]["parentBDF"], pf.name)
            self.assertEqual(devices[pf.name]["numVFs"], 1)
            self.assertEqual(devices[pf.name]["memoryBytes"], 2000)


if __name__ == "__main__":
    unittest.main()
