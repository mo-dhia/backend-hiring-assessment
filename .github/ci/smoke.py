"""Exercise the local images built by images.sh in its temporary Compose project."""

import json
import os
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
from http.client import HTTPConnection
from pathlib import Path

DB = "ads-database"
WRITE, IMPORT, SECRET = (secrets.token_hex(24) for _ in range(3))
AUTH = {
    "ADS_AUTH_ISSUER": "https://issuer:8443",
    "ADS_AUTH_INTROSPECTION_URL": "https://issuer:8443/check",
    "ADS_AUTH_CLIENT_ID": "smoke",
    "ADS_AUTH_CLIENT_SECRET": SECRET,
}
OWNER = "00000000-0000-0000-0000-000000000002"
AD = {"title": "Bike", "price_cents": 1900, "photo_url": "photo"}


def run(*args):
    return subprocess.check_output(args, text=True, timeout=150).strip()


def compose(*args):
    return run("docker", "compose", *args)


def request(method, path, status, body=None, key=None, *, token=None, paused=False):
    headers = {}
    if method in ("POST", "DELETE"):
        token = token or (IMPORT if path == "/ads/import" else WRITE)
        headers["Authorization"] = "Bearer " + token
    if body is not None:
        headers["Content-Type"] = "application/json"
    if key:
        headers["Idempotency-Key"] = key
    conn = HTTPConnection(address, timeout=10)
    try:
        conn.request(method, path, json.dumps(body) if body is not None else None, headers)
        response = conn.getresponse()
        data = response.read()
        assert response.status == status, (method, path, response.status, data)
        if status == 429:
            assert int(response.getheader("Retry-After")) > 0
        if status in (401, 403) or (status == 503 and not paused):
            assert response.getheader("Cache-Control") == "no-store"
        if status == 503 and not paused:
            assert response.getheader("Retry-After") == "1"
        if paused:
            assert response.getheader("Cache-Control") is None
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
    services = json.loads(compose("config", "--format", "json"))["services"]
    assert not services["users-api"].get("ports")
    for name in AUTH:
        assert services["ads-api"]["environment"][name] == os.environ.get(name, "")
        assert all(name not in services[service].get("environment", {}) for service in ("users-api", DB))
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


def wait_for_issuer(message):
    for _ in range(30):
        logs = subprocess.check_output(["docker", "compose", "logs", "--no-log-prefix", "issuer"],
                                       stderr=subprocess.STDOUT, text=True, timeout=10)
        if message in logs:
            return
        time.sleep(0.2)
    raise RuntimeError("Missing issuer evidence: " + message)


def configure_issuer(root):
    binary = root / "issuer"
    subprocess.run(["go", "build", "-o", binary, "./.github/ci"], check=True,
                   env=dict(os.environ, CGO_ENABLED="0", GOPROXY="off"), timeout=90)
    subprocess.run([binary, "generate"], cwd=root, check=True, timeout=10)
    # Only the fixture gets the leaf key. Bind individual files from a private directory.
    for name in ("issuer", "cert.pem", "key.pem", "ca.pem"):
        (root / name).chmod(0o555 if name == "issuer" else 0o444)
    os.environ.update(AUTH)
    override = root / "issuer.json"
    os.environ["COMPOSE_FILE"] = "docker-compose.yml" + os.pathsep + str(override)
    issuer = {
        "image": os.environ["COMPOSE_PROJECT_NAME"] + "-ads-api",
        "pull_policy": "never",
        "entrypoint": ["/issuer"],
        "volumes": [f"{root}/{name}:/{name}:ro" for name in ("issuer", "cert.pem", "key.pem")],
        "environment": {"TEST_SECRET": SECRET, "TEST_SUBJECT": OWNER,
                        "TEST_WRITE": WRITE, "TEST_IMPORT": IMPORT},
    }
    services = {"issuer": issuer}
    override.write_text(json.dumps({"services": services}))
    global address
    address = start()
    wait_for_issuer("Test issuer listening.")
    request("POST", "/ads", 503, AD)
    wait_for_issuer("remote error: tls: bad certificate")
    print("Verified issuer certificate rejection before trusting the test CA")
    services["ads-api"] = {
        "environment": {"SSL_CERT_FILE": "/issuer-ca.pem"},
        "volumes": [f"{root}/ca.pem:/issuer-ca.pem:ro"],
    }
    override.write_text(json.dumps({"services": services}))


def check_stack(root):
    global address
    address = start()
    assert request("GET", "/ads/1", 200)["username"] == "bob"
    request("POST", "/ads", 503, AD)
    configure_issuer(root)
    address = start()
    request("POST", "/ads", 401, AD, token=secrets.token_hex(24))
    request("POST", "/ads", 403, AD, token=IMPORT)
    request("POST", "/ads/import", 403, {"ads": [AD]}, "batch", token=WRITE)
    print("Verified read-only startup, inactive tokens and distinct write permissions")
    for _ in range(5):
        created = request("POST", "/ads", 201, AD)
    request("DELETE", f"/ads/{created['id']}", 204)
    ids = request("POST", "/ads/import", 201, {"ads": [AD]}, "batch")
    compose("restart", "ads-api")
    address = start()
    request("POST", "/ads", 429, AD)
    assert request("POST", "/ads/import", 201, {"ads": [AD]}, "batch") == ids
    print("Fresh stack, seller lookup, deletion and restart passed")

    logs = compose("logs", "ads-api")
    assert not any(value in logs for value in (WRITE, IMPORT, SECRET))
    compose("down", "-v")
    upgrade()
    address = start()
    wait_for_issuer("Test issuer listening.")
    request("POST", "/ads", 503, AD, paused=True)
    request("POST", "/ads/import", 201, {"ads": [AD]}, "during-pause")
    print("Default upgrade deferred manual posting for a day and allowed imports")

    compose("down", "-v")
    upgrade("--start-now")
    address = start()
    wait_for_issuer("Test issuer listening.")
    assert request("GET", "/ads/1", 200)["title"] == "Leather sofa #1"
    for _ in range(5):
        request("POST", "/ads", 201, AD)
    request("POST", "/ads", 429, AD)
    request("POST", "/ads/import", 201, {"ads": [AD]}, "after-upgrade")
    print("Populated database upgrade passed")


if __name__ == "__main__":
    if not __debug__ or not os.environ.get("COMPOSE_PROJECT_NAME", "").startswith("adsbuild"):
        sys.exit("Run via images.sh with Python assertions enabled")
    for name in (*AUTH, "SSL_CERT_FILE", "SSL_CERT_DIR"):
        os.environ.pop(name, None)
    os.environ.update(COMPOSE_DISABLE_ENV_FILE="1", COMPOSE_FILE="docker-compose.yml")
    with tempfile.TemporaryDirectory() as tmp:
        check_stack(Path(tmp))
