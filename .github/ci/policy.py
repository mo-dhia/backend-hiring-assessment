"""Validate the resolved Compose project and the compiler used for CI."""

import copy
import json
import os
import re
import runpy
import sys
from datetime import datetime, timezone
from pathlib import Path

import yaml

ROOT = Path.cwd()
GO = "1.26.12"


def require(value, reason):
    if not value:
        raise ValueError(reason)


def check(workflow, services, dockerfile, override):
    verify = workflow["jobs"]["verify"]
    require({"name": "Check database TCP startup", "run": "bash .github/ci/images.sh"}
            in verify["steps"], "missing image build and database smoke tests")
    setup, = [step["with"] for step in verify["steps"] if step.get("uses", "").startswith("actions/setup-go@")]
    require(setup.get("go-version") == GO and verify["env"].get("GOTOOLCHAIN") == "local",
            "wrong CI compiler")
    require(re.match(r"FROM golang:" + re.escape(GO) + r"-alpine@sha256:[0-9a-f]{64} AS source\n",
                     dockerfile) and "ENV GOTOOLCHAIN=local " in dockerfile, "wrong image compiler")
    require(not override, "unexpected Dockerfile ignore override")
    for api in ("ads", "users"):
        build = services[api + "-api"]["build"]
        require(build["context"] == str(ROOT) and build.get("dockerfile") == "Dockerfile"
                and build["target"] == api, "wrong build context or target")
    db = services["ads-database"]
    require(db["image"] == verify["services"]["postgres"]["image"]
            and re.fullmatch("postgres:16-alpine@sha256:[0-9a-f]{64}", db["image"]), "wrong database image")
    require(db["healthcheck"]["test"] == ["CMD-SHELL", "pg_isready -h 127.0.0.1 -U ads -d ads"]
            and services["ads-api"]["depends_on"]["ads-database"]["condition"] == "service_healthy",
            "database startup must wait for TCP")
    require(all(port.get("host_ip") == "127.0.0.1" for svc in services.values()
                for port in svc.get("ports", [])), "public port")


def reject(fn, *args):
    try:
        fn(*args)
    except (ValueError, KeyError, TypeError, FileNotFoundError):
        return
    raise RuntimeError(f"negative control accepted by {fn.__name__}")


def controls():
    workflow = yaml.safe_load(Path(".github/workflows/ci.yml").read_text())
    services = json.loads(Path(sys.argv[1]).read_text())["services"]
    dockerfile = Path("Dockerfile").read_text()
    check(workflow, services, dockerfile, os.path.lexists("Dockerfile.dockerignore"))
    missing = copy.deepcopy(workflow)
    steps = missing["jobs"]["verify"]["steps"]
    steps[:] = [s for s in steps if s.get("name") != "Check database TCP startup"]
    reject(check, missing, services, dockerfile, False)
    print("Rejected missing database TCP startup step.")
    bad = copy.deepcopy(workflow)
    bad["jobs"]["verify"]["env"]["GOTOOLCHAIN"] = "auto"
    reject(check, bad, services, dockerfile, False)
    for step in bad["jobs"]["verify"]["steps"]:
        if step.get("uses", "").startswith("actions/setup-go@"):
            step["with"]["go-version"] = "1.26"
    bad["jobs"]["verify"]["env"]["GOTOOLCHAIN"] = "local"
    reject(check, bad, services, dockerfile, False)
    reject(check, workflow, services, dockerfile.replace(GO, "1.26"), False)
    reject(check, workflow, services, dockerfile, True)
    for field, replacement in (("target", "users"), ("context", "/tmp"), ("dockerfile", "other")):
        change = copy.deepcopy(services)
        change["ads-api"]["build"][field] = replacement
        reject(check, workflow, change, dockerfile, False)
    for service, path, value in (
        ("ads-database", ("healthcheck", "test"), ["CMD-SHELL", "pg_isready -U ads -d ads"]),
        ("ads-api", ("depends_on", "ads-database", "condition"), "service_started"),
        ("ads-api", ("ports", 0, "host_ip"), "0.0.0.0"),
    ):
        change = copy.deepcopy(services)
        parent = change[service]
        for key in path[:-1]:
            parent = parent[key]
        parent[path[-1]] = value
        reject(check, workflow, change, dockerfile, False)
    probe = runpy.run_path(".github/ci/smoke.py")["failed_probe_after"]
    barrier = datetime(2026, 1, 1, 12, tzinfo=timezone.utc)
    failure = {"ExitCode": 2, "Output": "no response"}
    for stamp, expected in (("2026-01-01T12:59:59.999999999+01:00", False),
                            ("2026-01-01T07:00:01-05:00", True),
                            ("2026-01-01T12:00:00Z", True)):
        require(probe(dict(failure, Start=stamp), barrier) == expected, "wrong TCP probe time")
    api = runpy.run_path(".github/ci/check-api.py")
    doc = yaml.safe_load(api["SPEC"].read_text())
    del doc["paths"]["/ads/import"]["post"]["responses"]["409"]
    reject(api["check"], doc)
    reject(api["check"], None)
    print("Verified compiler, context, ports, startup ordering and API rejection controls.")


if __name__ == "__main__":
    controls()
