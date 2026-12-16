#!/usr/bin/env python3
"""Upgrade the sample Compose database during exclusive maintenance."""

import argparse
import json
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SERVICE = "ads-database"
MIGRATION = ROOT / "ads/internal/cmd/ads-api/dao/postgres/migrations/003_import_receipts.sql"
QUOTA = MIGRATION.with_name("004_manual_publications.sql")
# Run this check again inside the migration transaction. Never create receipts
# in an empty database, a different project or a modified table layout.
CHECK = """
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '30s';
SET LOCAL search_path = public;
DO $$
BEGIN
    IF current_database() <> 'ads' OR current_schema() <> 'public'
       OR NOT EXISTS (SELECT FROM pg_class WHERE oid = to_regclass('public.ads')
                      AND relkind = 'r') THEN
        RAISE EXCEPTION 'missing stock ads table';
    END IF;
    IF (SELECT array_agg(column_name || ':' || data_type || ':' || is_nullable ORDER BY ordinal_position)
        FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'ads')
        IS DISTINCT FROM ARRAY['id:bigint:NO','title:text:NO','price_cents:bigint:NO',
            'photo_url:text:NO','user_id:uuid:NO','created_at:timestamp with time zone:NO']
       OR pg_get_serial_sequence('public.ads','id') IS DISTINCT FROM 'public.ads_id_seq'
       OR NOT EXISTS (SELECT FROM pg_constraint WHERE conrelid = to_regclass('public.ads')
                      AND contype = 'p' AND pg_get_constraintdef(oid) = 'PRIMARY KEY (id)')
       OR (SELECT count(*) FROM information_schema.columns
           WHERE table_schema='public' AND table_name='ads' AND
           ((column_name='id' AND column_default = 'nextval(''ads_id_seq''::regclass)')
            OR (column_name='created_at' AND column_default='now()'))) <> 2 THEN
        RAISE EXCEPTION 'incompatible ads schema';
    END IF;
END $$;
"""


# Require migration 003 before adding manual history, even when the volume
# has never received a keyed import.
CHECK_RECEIPTS = """
DO $$
BEGIN
    IF (SELECT array_agg(column_name || ':' || data_type || ':' || is_nullable ORDER BY ordinal_position)
        FROM information_schema.columns WHERE table_schema='public' AND table_name='import_receipts')
        IS DISTINCT FROM ARRAY['owner_id:uuid:NO','key_hash:bytea:NO','request_hash:bytea:NO',
            'item_count:integer:NO','ad_ids:jsonb:YES','completed_at:timestamp with time zone:YES',
            'result_hash:bytea:YES']
       OR NOT EXISTS (SELECT FROM pg_constraint WHERE conrelid=to_regclass('public.import_receipts')
                      AND contype='p' AND pg_get_constraintdef(oid)='PRIMARY KEY (owner_id, key_hash)')
       OR NOT EXISTS (SELECT FROM pg_index
                      WHERE indrelid=to_regclass('public.import_receipts')
                      AND indexrelid=to_regclass('public.import_receipts_completed')
                      AND indisvalid AND indisready AND indislive AND NOT indisunique
                      AND pg_get_indexdef(indexrelid) LIKE
                          '% USING btree (completed_at) WHERE (completed_at IS NOT NULL)')
       OR NOT EXISTS (SELECT FROM pg_proc WHERE oid=to_regprocedure(
                      'public.import_result_v1(uuid,bytea,bytea,integer,timestamptz,jsonb)')
                      AND prokind='f' AND NOT proretset AND prorettype='bytea'::regtype) THEN
        RAISE EXCEPTION 'missing or incompatible migration 003';
    END IF;
END $$;
"""

# Always pause on upgrade, even if the data looks like a pristine installation.
PAUSE = """
DO $$
DECLARE
    opening timestamptz := clock_timestamp() + interval '24 hours';
BEGIN
    UPDATE manual_quota_start SET opens_at=opening WHERE singleton;
    IF NOT EXISTS (SELECT FROM manual_quota_start WHERE singleton AND opens_at=opening) THEN
        RAISE EXCEPTION 'manual publication pause was not installed';
    END IF;
END $$;
SELECT opens_at FROM manual_quota_start;
"""


def docker(*args, sql=None):
    return subprocess.run(["docker", *args], check=True, text=True, input=sql,
                          stdout=subprocess.PIPE, cwd=ROOT, timeout=150).stdout.strip()


def database():
    ids = docker("compose", "ps", "-q", "--status", "running", SERVICE).splitlines()
    if len(ids) != 1:
        sys.exit("Expected one running ads-database container")
    info = json.loads(docker("inspect", ids[0]))[0]
    mounts = [m for m in info["Mounts"] if m["Destination"] == "/var/lib/postgresql/data"]
    if len(mounts) != 1 or mounts[0]["Type"] != "volume" or not mounts[0].get("Name"):
        sys.exit("Expected one PostgreSQL data volume")
    return info, mounts[0]["Name"]


def query(container, sql):
    return docker("exec", "-i", container, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
                  "-1", "-U", "ads", "-d", "ads", sql=sql)


def target_version():
    image = json.loads(docker("compose", "config", "--format", "json"))["services"][SERVICE]["image"]
    if not re.fullmatch(r"postgres:16-alpine@sha256:[0-9a-f]{64}", image):
        sys.exit("Expected a pinned PostgreSQL 16 image")
    version = docker("run", "--rm", "--network", "none", image, "postgres", "--version")
    match = re.fullmatch(r"postgres \(PostgreSQL\) 16\.(\d+)(?: .*)?", version)
    if not match:
        sys.exit("Cannot verify PostgreSQL 16 target version")
    return image, 160000 + int(match[1])


def check(expected, image, target, *, replaced=False):
    if docker("compose", "ps", "-q", "--status", "running", "ads-api"):
        sys.exit("Stop ads-api before database maintenance")
    info, name = database()
    if expected and name != expected:
        sys.exit("Data volume mismatch, keep writers stopped")
    cid = info["Id"]
    raw = query(cid, "SHOW server_version_num;")
    if not re.fullmatch(r"16[0-9]{4}", raw):
        sys.exit("Cannot verify PostgreSQL 16 source version")
    print(f"Database {cid} volume {name} source {raw} target {target}", file=sys.stderr)
    if int(raw) > target:
        sys.exit("Refusing PostgreSQL downgrade")
    if replaced:
        wanted = docker("image", "inspect", image, "--format", "{{.Id}}")
        if int(raw) != target or info["Image"] != wanted:
            sys.exit("Running database does not match target")
    query(cid, CHECK)
    return cid, name


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["capture", "recreate", "migrate", "quota"])
    parser.add_argument("volume", nargs="?")
    args = parser.parse_args()
    if args.action != "capture" and not args.volume:
        parser.error("Expected the original volume name")
    image, target = target_version()
    cid, name = check(args.volume, image, target, replaced=args.action in ("migrate", "quota"))
    if args.action == "capture":
        print(name)
    elif args.action == "recreate":
        docker("compose", "up", "-d", "--no-deps", "--force-recreate", "--wait",
               "--wait-timeout", "90", SERVICE)
        check(name, image, target, replaced=True)
    elif args.action == "quota":
        opening = query(cid, CHECK + CHECK_RECEIPTS + QUOTA.read_text() + PAUSE)
        print(f"Manual posting opens at {opening}")
    else:
        query(cid, CHECK + MIGRATION.read_text())


if __name__ == "__main__":
    main()
