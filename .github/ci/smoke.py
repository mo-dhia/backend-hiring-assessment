"""Run only on an isolated CI Docker daemon with images built by images.sh."""

import json
import os
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
from contextlib import contextmanager
from datetime import datetime, timezone
from http.client import HTTPConnection
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SQL = Path("ads/internal/cmd/ads-api/dao/postgres/migrations")
MIGRATION = "003_import_receipts.sql"
DB = "ads-database"
OWNER = "00000000-0000-0000-0000-000000000002"
LARGE = 9007199254740993
PAYLOAD = {"ads": [{"title": "large", "price_cents": LARGE}, {"title": "small", "price_cents": 21}]}


def docker(*args):
    return subprocess.check_output(["docker", *args], text=True, timeout=120).strip()


def wait(condition, message, seconds=15):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if condition():
            return
        time.sleep(.2)
    raise RuntimeError(message)


class Stack:
    def __init__(self, root):
        self.root = root
        self.name = "adstest" + secrets.token_hex(8)
        self.volumes = set()
        self.env = dict(os.environ, COMPOSE_PROJECT_NAME=self.name, ADS_PORT="0", ADS_DB_PORT="0")
        for key in ("COMPOSE_FILE", "COMPOSE_PROFILES", "COMPOSE_ENV_FILES"):
            self.env.pop(key, None)

    def compose(self, *args):
        return subprocess.check_output(["docker", "compose", *args], cwd=self.root,
                                       env=self.env, text=True, timeout=120).strip()

    def info(self, service=DB):
        cid = self.compose("ps", "-a", "-q", service)
        return json.loads(docker("inspect", cid))[0] if cid else None

    def volume(self):
        mounts = self.info()["Mounts"]
        data, = [m for m in mounts if m["Destination"] == "/var/lib/postgresql/data"]
        assert data["Type"] == "volume" and data["Name"]
        self.volumes.add(data["Name"])
        return data["Name"]

    def sql(self, query):
        return self.compose("exec", "-T", DB, "psql", "-XAtqv", "ON_ERROR_STOP=1",
                            "-U", "ads", "-d", "ads", "-c", query)

    def request(self, status, path="/ads/import", *, body=PAYLOAD, key="smoke"):
        addr, port = self.compose("port", "ads-api", "8080").split(":")
        assert addr == "127.0.0.1"
        http = HTTPConnection(addr, int(port), timeout=15)
        try:
            headers = {"Authorization": OWNER, "Content-Type": "application/json"}
            if key:
                headers["Idempotency-Key"] = key
            if path == "/ads/import":
                http.request("POST", path, json.dumps(body), headers)
            else:
                http.request("GET", path)
            response = http.getresponse()
            raw = response.read()
            assert response.status == status, (status, response.status, raw)
            if status >= 400:
                assert raw == b""
                return None
            return json.loads(raw)
        finally:
            http.close()

    def upgrade(self, *args, rejection="", inject=None):
        env = self.env
        if inject:
            env = dict(env, PATH=str(self.root / "bin") + ":" + env["PATH"], **inject)
        result = subprocess.run(["python3", "ads/upgrade.py", *args], capture_output=True,
                                cwd=self.root, text=True, timeout=200, env=env)
        if rejection:
            assert result.returncode and rejection in result.stderr, (rejection, result.stderr)
            print("Confirmed rejection:", rejection)
        else:
            print(result.stderr.strip())
            result.check_returncode()
        return result.stdout.strip()

    def ads(self, table="ads"):
        assert table in {"ads", "parked"}
        return self.sql(f"SELECT coalesce(jsonb_agg(t ORDER BY id)::text,'[]') FROM {table} t")

    def state(self, table="ads"):
        info = self.info()
        assert info["State"]["Running"]
        schema = self.sql("""
        SELECT table_name,column_name,data_type,is_nullable,column_default
        FROM information_schema.columns WHERE table_schema='public' ORDER BY 1,2;
        SELECT last_value,is_called FROM ads_id_seq;
        SELECT to_regclass('public.import_receipts'),to_regprocedure(
          'public.import_result_v1(uuid,bytea,bytea,integer,timestamp with time zone,jsonb)');
        """)
        return (info["Id"], self.volume(), info["NetworkSettings"]["Networks"],
                self.ads(table), schema)

    def start(self, *services):
        self.compose("up", "--no-build", "-d", "--wait", "--wait-timeout", "90", *services)
        self.volume()

    def verify(self):
        for svc in (DB, "ads-api", "users-api"):
            info = self.info(svc)
            assert info["RestartCount"] == 0 and info["State"]["Health"]["Status"] == "healthy"
        assert self.request(200, "/ads/1")["username"] == "bob"
        assert self.sql("SELECT to_regclass('public.import_receipts')") == "import_receipts"
        before = self.ads()
        self.sql("ALTER TABLE ads ADD CHECK (title <> 'rejected')")
        failed = {"ads": [{"title": "first"}, {"title": "rejected"}]}
        self.request(500, body=failed)
        assert self.ads() == before and self.sql("SELECT count(*) FROM import_receipts") == "0"
        reply = self.request(201)
        rows = json.loads(self.ads())
        assert rows[:-2] == json.loads(before)
        assert [(r["title"], r["price_cents"], r["user_id"]) for r in rows[-2:]] == [
            ("large", LARGE, OWNER), ("small", 21, OWNER)]
        assert reply == {"ids": [r["id"] for r in rows[-2:]]}
        expected = self.sql("SELECT to_jsonb(r) FROM import_receipts r")
        assert json.loads(expected)["ad_ids"] == reply["ids"]
        assert self.request(201) == reply
        self.request(409, body={})
        assert json.loads(self.ads()) == rows
        assert self.sql("SELECT to_jsonb(r) FROM import_receipts r") == expected
        large = self.request(200, f"/ads?min_price_cents={LARGE}")["ads"]
        assert sorted((r["id"], r["price_cents"]) for r in large) == [
            (r["id"], r["price_cents"]) for r in rows if r["price_cents"] >= LARGE]
        print("Verified healthy services, seller, large price, atomicity, replay and conflict.")
        return reply

    def image_tags(self):
        tags = docker("image", "ls", "--format", "{{.Repository}}:{{.Tag}}").splitlines()
        expected = {f"{self.name}-{svc}:latest" for svc in ("ads-api", "users-api")}
        return expected.intersection(tags)

    def cleanup(self):
        self.compose("down", "--volumes", "--remove-orphans", "--rmi", "local", "--timeout", "5")
        assert not self.compose("ps", "-aq")
        assert not docker("network", "ls", "-q", "--filter", "label=com.docker.compose.project=" + self.name)
        # Compose may retain the anonymous volume after container recreation.
        for name in self.volumes.intersection(docker("volume", "ls", "-q").splitlines()):
            docker("volume", "rm", name)
        assert self.volumes.isdisjoint(docker("volume", "ls", "-q").splitlines())
        leftovers = self.image_tags()
        if leftovers:
            docker("image", "rm", *sorted(leftovers))
            raise RuntimeError(f"Compose left image tags: {sorted(leftovers)}")
        print("Removed isolated stack", self.name)


def check_tag_cleanup(build):
    # Model a successful Compose teardown that silently kept one tag.
    # This fixture creates no containers, networks or volumes.
    s = Stack(ROOT)
    s.compose = lambda *args: ""
    for svc in ("ads-api", "users-api"):
        tag = f"{s.name}-{svc}:latest"
        docker("tag", f"{build}-{svc}", tag)
        try:
            s.cleanup()
        except RuntimeError as error:
            assert str(error) == f"Compose left image tags: {[tag]}", error
        else:
            raise AssertionError(f"cleanup missed {tag}")
        finally:
            if tag in docker("image", "ls", "--format", "{{.Repository}}:{{.Tag}}").splitlines():
                docker("image", "rm", tag)
        assert not s.image_tags()
    print("Detected and removed leftover smoke image tags.")


@contextmanager
def stack(build, fresh=False):
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        s = Stack(root)
        shutil.copy(ROOT / "docker-compose.yml", root)
        shutil.copytree(ROOT / SQL, root / SQL)
        shutil.copy(ROOT / "ads/upgrade.py", root / "ads")
        if not fresh:
            (root / SQL / MIGRATION).unlink()
        try:
            for svc in ("ads-api", "users-api"):
                docker("tag", f"{build}-{svc}", f"{s.name}-{svc}")
            yield s
        finally:
            s.cleanup()


def failed_probe_after(entry, barrier):
    # Docker reports local time with an offset and up to nanosecond precision.
    start = datetime.fromisoformat(entry["Start"].replace("Z", "+00:00"))
    return start >= barrier and entry["ExitCode"] == 2 and "no response" in entry["Output"]


def delayed_init(s):
    print("Check database TCP startup")
    # Hold the socket-only initialization server open through a real health probe.
    barrier = s.root / SQL / "099_barrier.sh"
    barrier.write_text("""touch /tmp/initializing
for i in $(seq 1 35); do
  if [ -e /tmp/release ]; then break; fi
  sleep 1
done
test -e /tmp/release
""")
    startup = subprocess.Popen(["docker", "compose", "up", "-d", "--no-build", "--wait",
                                "--wait-timeout", "90"], cwd=s.root, env=s.env)
    try:
        def held():
            db = s.info()
            return (db and db["State"]["Running"] and
                    docker("exec", db["Id"], "sh", "-c", "test ! -e /tmp/initializing || echo held"))
        wait(held, "init barrier not reached", 45)
        s.volume()
        db = s.info()
        docker("exec", db["Id"], "pg_isready", "-U", "ads", "-d", "ads")
        docker("exec", db["Id"], "sh", "-c", "! pg_isready -h 127.0.0.1 -U ads -d ads")
        # Discard the partial second in which we observed the socket-only server.
        now = docker("exec", db["Id"], "date", "-u", "+%s")
        barrier_time = datetime.fromtimestamp(int(now) + 1, timezone.utc)

        def observed():
            health = s.info()["State"]["Health"]
            assert health["Status"] != "healthy", "premature healthy"
            api = s.info("ads-api")
            assert not api or api["State"]["Status"] == "created", "premature API start"
            return any(failed_probe_after(e, barrier_time) for e in health["Log"])
        wait(observed, "missing TCP health failure during initialization")
        print("Delayed database initialization: verified failed TCP probe while socket was ready.")
    finally:
        try:
            if s.info() and s.info()["State"]["Running"]:
                s.compose("exec", "-T", DB, "touch", "/tmp/release")
        finally:
            try:
                status = startup.wait(timeout=95)
            except subprocess.TimeoutExpired:
                startup.kill()
                startup.wait()
                raise
    assert status == 0
    assert s.sql("SELECT count(*) FROM ads") == "100"
    s.verify()


# Intercept just one Docker read at a time. Keep the real containers, SQL,
# volume checks and upgrade script, including the refusal before recreation.
STUB = r"""#!/usr/bin/env python3
import json, os, subprocess, sys
args = sys.argv[1:]
real = os.environ["REAL_DOCKER"]
if args[:2] == ["compose", "up"]:
    raise SystemExit("unexpected recreation attempt")
if args[:2] == ["compose", "ps"] and args[-1] == "ads-database" and "TWO" in os.environ:
    print(os.environ["TWO"])
elif args[0] == "inspect" and "MOUNT" in os.environ:
    result = json.loads(subprocess.check_output([real, *args]))
    mounts = result[0]["Mounts"]
    data = next(m for m in mounts if m["Destination"] == "/var/lib/postgresql/data")
    if os.environ["MOUNT"] == "bind":
        data["Type"] = "bind"
    elif os.environ["MOUNT"] == "missing":
        mounts.remove(data)
    else:
        mounts.append(data)
    print(json.dumps(result))
elif args[0] == "run" and args[-2:] == ["postgres", "--version"] and "VERSION" in os.environ:
    print(os.environ["VERSION"])
elif args[0] == "exec" and "SOURCE" in os.environ:
    sql = sys.stdin.read()
    if sql == "SHOW server_version_num;":
        print(os.environ["SOURCE"])
    else:
        subprocess.run([real, *args], input=sql, text=True, check=True)
else:
    os.execv(real, [real, *args])
"""


def refusals(s, other, volume):
    volume2 = other.volume()
    assert volume2 != volume
    original, secondary = s.state(), other.state()
    other.upgrade("migrate", volume, rejection="Data volume mismatch")
    s.upgrade("migrate", rejection="Expected the original volume")
    for instance, expected, peer in [(s, volume, other), (other, volume2, s)]:
        stub = instance.root / "bin/docker"
        stub.parent.mkdir()
        stub.write_text(STUB)
        stub.chmod(0o755)
        instance.upgrade("migrate", expected, rejection="Expected one running",
                         inject={"TWO": instance.info()["Id"] + "\n" + peer.info()["Id"],
                                 "REAL_DOCKER": shutil.which("docker")})
    print("ambiguous-db-selection rejected")
    for kind in ("bind", "missing", "duplicate"):
        s.upgrade("migrate", volume, rejection="Expected one PostgreSQL data volume",
                  inject={"MOUNT": kind, "REAL_DOCKER": shutil.which("docker")})
    # Simulate a stock server one patch ahead of the actual pinned image.
    # Only SHOW is stubbed here. The helper still runs the target binary.
    newer = str(int(s.sql("SHOW server_version_num")) + 1)
    s.upgrade("recreate", volume, rejection="Refusing PostgreSQL downgrade",
              inject={"SOURCE": newer, "REAL_DOCKER": shutil.which("docker")})
    assert s.state() == original
    print("Rejected newer source against the pinned target, original state intact")
    for version, reason in [("16.9", "Refusing PostgreSQL downgrade"),
                            ("15.9", "Cannot verify PostgreSQL 16 target"),
                            ("", "Cannot verify PostgreSQL 16 target")]:
        s.upgrade("recreate", volume, rejection=reason, inject={
            "SOURCE": "160013", "VERSION": "postgres (PostgreSQL) " + version,
            "REAL_DOCKER": shutil.which("docker")})
        assert s.state() == original
    print("downgrade-refused, original database and volume intact")
    assert other.state() == secondary
    other.sql("ALTER TABLE ads RENAME TO parked")
    parked = other.state("parked")
    other.upgrade("migrate", volume2, rejection="missing stock ads table")
    assert other.state("parked") == parked
    print("missing-ads-table rejected")
    other.sql("ALTER TABLE parked RENAME TO ads; ALTER TABLE ads ALTER COLUMN price_cents TYPE integer")
    narrowed = other.state()
    other.upgrade("migrate", volume2, rejection="incompatible ads schema")
    assert other.state() == narrowed
    print("incompatible-ads-schema rejected")
    other.sql("ALTER TABLE ads ALTER COLUMN price_cents TYPE bigint")
    assert other.state() == secondary and s.state() == original
    assert other.upgrade("capture") == volume2


def upgrade_volume(s, other):
    print("Upgrade a populated PostgreSQL volume")
    s.upgrade("migrate", "absent", rejection="Expected one running")
    for current in (s, other):
        current.start(DB)
        assert current.sql("SELECT count(*) FROM ads") == "100"
        shutil.copy(ROOT / SQL / MIGRATION, current.root / SQL)
    s.sql(f"INSERT INTO ads(title,price_cents,photo_url,user_id) VALUES('marker',1,'','{OWNER}')")
    original = s.state()
    volume = s.upgrade("capture")
    assert original[1] == volume
    assert len(json.loads(original[3])) == 101
    refusals(s, other, volume)
    s.upgrade("recreate", volume)
    replaced = s.state()
    assert replaced[0] != original[0] and replaced[1] == volume and replaced[3:] == original[3:]
    assert s.sql("SELECT to_regclass('public.import_receipts') IS NULL") == "t"
    # Only this disposable rehearsal sends traffic before migration.
    s.start()
    s.request(500)
    assert s.ads() == original[3]
    legacy = s.request(201, key=None)
    saved = s.ads()
    assert json.loads(saved)[:-2] == json.loads(original[3])
    assert [r["id"] for r in json.loads(saved)[-2:]] == legacy["ids"]
    s.compose("stop", "ads-api")
    s.upgrade("migrate", volume)
    assert s.ads() == saved
    s.start()
    reply = s.verify()
    s.compose("stop", "ads-api")
    receipts = s.sql("SELECT to_jsonb(r) FROM import_receipts r")
    upgraded = s.state()
    s.upgrade("migrate", volume, rejection='relation "import_receipts" already exists')
    assert s.state() == upgraded
    s.start()
    assert s.request(201) == reply
    assert s.sql("SELECT to_jsonb(r) FROM import_receipts r") == receipts
    assert s.ads() == upgraded[3] and s.volume() == volume
    print("Recreated on the original volume, applied 003 once and verified replay.")


if __name__ == "__main__":
    if not __debug__:
        sys.exit("Smoke checks require assertions")
    check_tag_cleanup(sys.argv[1])
    with stack(sys.argv[1], fresh=True) as fresh:
        delayed_init(fresh)
    with stack(sys.argv[1]) as primary, stack(sys.argv[1]) as secondary:
        upgrade_volume(primary, secondary)
