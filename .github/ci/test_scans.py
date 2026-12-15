import runpy
import unittest
from pathlib import Path


check = runpy.run_path(str(Path(__file__).with_name("scan-report.py")))["check"]


class TestScanCoverage(unittest.TestCase):
    def test_incomplete_coverage(self):
        version = "3.24.4"
        packages = [{"Name": pkg, "Version": "1.2.12-r1"} for pkg in ("musl", "busybox", "zlib")]
        result = {"Class": "os-pkgs", "Type": "alpine", "Packages": packages}
        report = {"Results": [result], "Metadata": {"OS": {"Family": "alpine", "Name": version}}}
        with self.assertRaisesRegex(ValueError, "missing zlib"):
            check(report, "", version, True)
        with self.assertRaisesRegex(ValueError, "unverified OS"):
            check(report, "WARN This OS version is not on the EOL list", version, False)
        with self.assertRaisesRegex(ValueError, "unexpected OS"):
            check(report, "", "3.24.5", False)
        with self.assertRaisesRegex(ValueError, "missing Alpine"):
            check({**report, "Results": []}, "", version, False)
        result["Packages"] = []
        with self.assertRaisesRegex(ValueError, "missing package"):
            check(report, "", version, False)
