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
QUERY_TOKEN = "smoke-query-only"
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
        if method == "GET":
            assert QUERY_TOKEN not in str(response.getheaders()) and QUERY_TOKEN.encode() not in data
            if status == 400:
                assert not data and not response.getheader("WWW-Authenticate") and not response.getheader("Location")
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


def sql(statement):
    return compose("exec", "-T", DB, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
                   "-U", "ads", "-d", "ads", "-c", statement)


def snapshot():
    # Select the original fields even while the test adds a column.
    return sql("""
        SELECT * FROM ads ORDER BY id;
        SELECT owner_id, key_hash, request_hash, item_count, ad_ids, completed_at, result_hash
        FROM import_receipts ORDER BY owner_id, key_hash;
        SELECT last_value, is_called FROM ads_id_seq;
    """)


def check_receipts(command):
    # A known completion time distinguishes replay from recreating an empty receipt.
    sql(f"""
        WITH batch AS (
            SELECT '{OWNER}'::uuid AS owner, sha256('legacy'::bytea) AS key,
                   sha256('import-request-v1'::bytea || int8send(0::bigint)) AS digest,
                   '2026-01-01 12:00:00+00'::timestamptz AS ts
        )
        INSERT INTO import_receipts
        SELECT owner, key, digest, 0, '[]', ts, import_result_v1(owner,key,digest,0,ts,'[]')
        FROM batch;
    """)
    assert sql("SELECT count(*), count(result_hash) FROM import_receipts") == "1|1"
    before = snapshot()

    def refuse(change, restore):
        sql(change)
        result = subprocess.run(command, text=True, capture_output=True, timeout=150)
        assert result.returncode and "missing or incompatible migration 003" in result.stderr, (change, result)
        assert sql("""SELECT to_regclass('manual_publications') IS NULL
                         AND to_regclass('manual_quota_start') IS NULL""") == "t", change
        assert snapshot() == before, change
        sql(restore)

    alter = "ALTER TABLE import_receipts "
    for field in ("ad_ids", "completed_at", "result_hash"):
        column = alter + f"ALTER COLUMN {field} "
        refuse(column + "SET NOT NULL", column + "DROP NOT NULL")
    refuse(alter + "ALTER ad_ids SET DEFAULT '[]'", alter + "ALTER ad_ids DROP DEFAULT")
    refuse(alter + "ALTER item_count ADD GENERATED ALWAYS AS IDENTITY", alter + "ALTER item_count DROP IDENTITY")
    refuse(alter + "ALTER completed_at TYPE timestamptz(0)", alter + "ALTER completed_at TYPE timestamptz")
    refuse(alter + "ADD extra int NOT NULL DEFAULT 0; " + alter + "ALTER extra DROP DEFAULT",
           alter + "DROP extra")

    args = "(uuid,bytea,bytea,integer,timestamptz,jsonb)"
    function = "import_result_v1" + args
    # Both replacements still allow the old zero-row comparison with a bytea.
    sql("CREATE DOMAIN digest_type AS bytea")
    for returns in ("SETOF bytea", "digest_type"):
        refuse(f"ALTER FUNCTION {function} RENAME TO saved_result; "
               f"CREATE FUNCTION {function} RETURNS {returns} LANGUAGE sql AS 'SELECT NULL::bytea'",
               f"DROP FUNCTION {function}; ALTER FUNCTION saved_result{args} RENAME TO import_result_v1")
    sql("DROP DOMAIN digest_type")
    assert snapshot() == before
    return before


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
        command = [*tool, "quota", volume, *options]
        before = check_receipts(command) if not options else None
        run(*command)
        if before is not None:
            assert snapshot() == before
        return before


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
    result = request("GET", f"/ads?title=Leather%20sofa%20%231&access_token={QUERY_TOKEN}", 200)
    assert [ad["id"] for ad in result["ads"]] == [1]
    request("GET", f"/ads?title=bike;access_token={QUERY_TOKEN}", 400)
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
    assert not any(value in logs for value in (WRITE, IMPORT, SECRET, QUERY_TOKEN))
    compose("down", "-v")
    original = upgrade()
    address = start()
    wait_for_issuer("Test issuer listening.")
    request("POST", "/ads", 503, AD, paused=True)
    request("POST", "/ads/import", 403, {"ads": []}, "legacy", token=WRITE)
    assert snapshot() == original
    assert request("POST", "/ads/import", 201, {"ads": []}, "legacy") == {"ids": []}
    assert snapshot() == original
    batch = {"ads": [AD, {"title": "Desk"}]}
    result = request("POST", "/ads/import", 201, batch, "during-pause")
    first, second = result["ids"]
    assert first != second
    assert request("GET", f"/ads/{first}", 200)["title"] == AD["title"]
    assert request("GET", f"/ads/{second}", 200)["title"] == "Desk"
    imported = snapshot()
    assert request("POST", "/ads/import", 201, batch, "during-pause") == result
    assert snapshot() == imported
    print("Default upgrade rejected incompatible receipts, preserved replay and deferred manual posting")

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
