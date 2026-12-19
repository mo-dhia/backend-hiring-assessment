"""Exercise the local images built by images.sh in its temporary Compose project."""

import json
import os
import shutil
import subprocess
import sys
import tempfile
from http.client import HTTPConnection
from pathlib import Path

DB = "ads-database"
OWNER = "00000000-0000-0000-0000-000000000002"
AD = {"title": "Bike", "price_cents": 1900, "photo_url": "photo"}


def run(*args):
    return subprocess.check_output(args, text=True, timeout=150).strip()


def compose(*args):
    return run("docker", "compose", *args)


def request(method, path, status, body=None, key=None):
    headers = {"Authorization": OWNER, "Content-Type": "application/json"}
    if key:
        headers["Idempotency-Key"] = key
    conn = HTTPConnection(address, timeout=10)
    try:
        conn.request(method, path, json.dumps(body) if body else None, headers)
        response = conn.getresponse()
        data = response.read()
        assert response.status == status, (method, path, response.status, data)
        if status == 429:
            assert int(response.getheader("Retry-After")) > 0
        if status == 503:
            # Allow for startup time, but distinguish the upgrade from a busy writer.
            assert 23 * 3600 < int(response.getheader("Retry-After")) <= 24 * 3600
        return json.loads(data) if data else None
    finally:
        conn.close()


def start():
    compose("up", "-d", "--wait", "--no-build", "--wait-timeout", "90")
    api = compose("port", "ads-api", "8080")
    assert api.startswith("127.0.0.1:")
    assert compose("port", DB, "5432").startswith("127.0.0.1:")
    assert not json.loads(compose("config", "--format", "json"))["services"]["users-api"].get("ports")
    return api


def upgrade(*options):
    # Start from a real pre-receipt volume, then reuse it with the stock file.
    with tempfile.TemporaryDirectory() as tmp:
        for path in Path("ads/internal/cmd/ads-api/dao/postgres/migrations").glob("00[12]*.sql"):
            shutil.copyfile(path, Path(tmp, path.name))
            Path(tmp, path.name).chmod(0o644)
        os.chmod(tmp, 0o755)
        override = Path(tmp, "old.json")
        override.write_text(json.dumps({"services": {DB: {
            "volumes": [f"{tmp}:/docker-entrypoint-initdb.d:ro"]}}}))
        compose("-f", "docker-compose.yml", "-f", override, "up", "-d", "--wait", DB)
        tool = [sys.executable, "ads/upgrade.py"]
        volume = run(*tool, "capture")
        # Compose may retain the anonymous data volume after recreation.
        with Path(sys.argv[1]).open("a") as volumes:
            print(volume, file=volumes)
        run(*tool, "recreate", volume)
        run(*tool, "migrate", volume)
        run(*tool, "quota", volume, *options)


if __name__ == "__main__":
    if not __debug__ or not os.environ.get("COMPOSE_PROJECT_NAME", "").startswith("adsbuild"):
        sys.exit("Run via images.sh with Python assertions enabled")

    address = start()
    assert request("GET", "/ads/1", 200)["username"] == "bob"
    for _ in range(5):
        created = request("POST", "/ads", 201, AD)
    request("DELETE", f"/ads/{created['id']}", 204)
    ids = request("POST", "/ads/import", 201, {"ads": [AD]}, "batch")
    compose("restart", "ads-api")
    address = start()
    request("POST", "/ads", 429, AD)
    assert request("POST", "/ads/import", 201, {"ads": [AD]}, "batch") == ids
    print("Fresh stack, seller lookup, deletion and restart passed")

    compose("down", "-v")
    upgrade()
    address = start()
    request("POST", "/ads", 503, AD)
    request("POST", "/ads/import", 201, {"ads": [AD]}, "during-pause")
    print("Default upgrade deferred manual posting for a day and allowed imports")

    compose("down", "-v")
    upgrade("--start-now")
    address = start()
    assert request("GET", "/ads/1", 200)["title"] == "Leather sofa #1"
    for _ in range(5):
        request("POST", "/ads", 201, AD)
    request("POST", "/ads", 429, AD)
    request("POST", "/ads/import", 201, {"ads": [AD]}, "after-upgrade")
    print("Populated database upgrade passed")
