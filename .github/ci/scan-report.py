"""Check both coverage and results of a Trivy OS scan."""
import json
import re
import sys
from pathlib import Path


def check(report, log, version, control):
    warnings = [line for line in log.splitlines() if "WARN" in line and
                "Using severities from other vendors" not in line]
    if warnings or re.search(r"unsupported|EOL list|end.of.life", log, re.I):
        raise ValueError("unverified OS coverage")
    distro = report["Metadata"]["OS"]
    if (distro["Family"] != "alpine" or distro["Name"] != version or distro.get("EOSL")
            or not re.fullmatch(r"3\.24\.\d+", version)):
        raise ValueError("unexpected OS version")
    results = [r for r in report["Results"] if r["Class"] == "os-pkgs" and r["Type"] == "alpine"]
    if len(results) != 1:
        raise ValueError("missing Alpine scan")
    packages = {item["Name"]: item["Version"] for item in results[0]["Packages"]}
    if not {"zlib", "musl", "busybox"} <= packages.keys():
        raise ValueError("missing package inventory")
    high = {(v["PkgName"], v["VulnerabilityID"]) for v in results[0].get("Vulnerabilities", [])
            if v["Severity"] in ("HIGH", "CRITICAL")}
    if control:
        if packages["zlib"] != "1.2.12-r1" or ("zlib", "CVE-2022-37434") not in high:
            raise ValueError("missing zlib control finding")
    elif high:
        raise ValueError(f"HIGH or CRITICAL OS findings: {sorted(high)}")
    print(f"Alpine {version}, {len(packages)} packages, findings {sorted(high)}")


if __name__ == "__main__":
    folder, name, version = sys.argv[1:]
    base = Path(folder)
    check(json.loads((base / f"{name}.json").read_text()), (base / f"{name}.log").read_text(),
          version, name == "control")
