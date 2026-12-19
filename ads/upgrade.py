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


# A reservation supplies only the first four columns. The remaining three
# must start NULL, and completion must retain the timestamp used in the hash.
CHECK_RECEIPTS = """
DO $$
DECLARE
    receipts regclass := to_regclass('public.import_receipts');
BEGIN
    IF NOT EXISTS (SELECT FROM pg_class WHERE oid=receipts AND relkind='r')
       OR NOT EXISTS (
           SELECT FROM pg_attribute
           WHERE attrelid=receipts AND attnum > 0 AND NOT attisdropped
           HAVING bool_and(atttypmod=-1 AND NOT atthasdef AND attidentity='' AND attgenerated='')
              AND array_agg(attname || ':' || atttypid::regtype || ':' || attnotnull ORDER BY attnum)
                  = ARRAY['owner_id:uuid:true','key_hash:bytea:true','request_hash:bytea:true',
                          'item_count:integer:true','ad_ids:jsonb:false',
                          'completed_at:timestamp with time zone:false','result_hash:bytea:false'])
       OR NOT EXISTS (
           SELECT FROM pg_proc
           WHERE oid=to_regprocedure('public.import_result_v1(uuid,bytea,bytea,integer,timestamptz,jsonb)')
             AND prokind='f' AND NOT proretset AND prorettype='bytea'::regtype)
       OR NOT EXISTS (SELECT FROM pg_constraint WHERE conrelid=receipts
                   AND contype='p' AND pg_get_constraintdef(oid)='PRIMARY KEY (owner_id, key_hash)')
       OR NOT EXISTS (SELECT FROM pg_index WHERE indrelid=receipts
                      AND indexrelid=to_regclass('public.import_receipts_completed')
                      AND indisvalid AND indisready AND indislive AND NOT indisunique
                      AND pg_get_indexdef(indexrelid) LIKE
                          '% USING btree (completed_at) WHERE (completed_at IS NOT NULL)') THEN
        RAISE EXCEPTION 'missing or incompatible migration 003';
    END IF;
END $$;
SELECT public.import_result_v1(owner_id,key_hash,request_hash,item_count,completed_at,ad_ids) = result_hash
FROM public.import_receipts LIMIT 0;
"""

# Retain the conservative behavior for existing scripts without --start-now.
PAUSE = "UPDATE manual_quota_start SET opens_at = clock_timestamp() + interval '24 hours';"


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
    parser.add_argument("--start-now", action="store_true",
                        help="Count manual posts from cutover, excluding earlier activity")
    args = parser.parse_args()
    if args.start_now and args.action != "quota":
        parser.error("--start-now applies only to quota")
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
        sql = CHECK + CHECK_RECEIPTS + QUOTA.read_text()
        if not args.start_now:
            sql += PAUSE
        opening = query(cid, sql + "SELECT opens_at FROM manual_quota_start;")
        print(f"Manual posting opens at {opening}")
    else:
        query(cid, CHECK + MIGRATION.read_text())


if __name__ == "__main__":
    main()
