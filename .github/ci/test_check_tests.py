import io
import json
import os
import subprocess
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest.mock import patch

from check_tests import API, check, inventory


def event(action, test=None, package=API):
    row = {"Action": action, "Package": package}
    if test:
        row["Test"] = test
    return json.dumps(row)


# Keep the fixture independent of the checker's required set.
# Parent names map to the required subtests in that package.
CONTRACTS = {
    API: {
        "TestCanceledAdQueryPostgres": (
            "DELETE",
            "GET",
        ),
        "TestConcurrentDeleteAdByIDPostgres": (
            "former_owner_cannot_delete_after_transfer",
            "one_delete_wins",
        ),
        "TestConcurrentImportPostgres": (
            "cancel_holder",
            "conflict",
            "identical",
            "timeout_waiter",
        ),
        "TestDeleteAdByIDPostgres": (),
        "TestDeleteAdRollbackPostgres": (),
        "TestGetAdByIDPostgres": (
            "GET_/ads/1",
            "GET_/ads/101",
            "GET_/ads/4294967297",
            "query_failure_returns_500",
        ),
        "TestImportAdsPostgres": (
            "commit_rejection",
            "cross_item_defaults",
            "keyed",
            "maintenance",
            "manual",
            "missing_migration",
            "repeated_item_fields",
            "retry_window",
            "unkeyed",
            "unkeyed_commit_rejection",
        ),
        "TestImportInsertLockPostgres": (
            "finalize",
            "keyed",
            "unkeyed",
        ),
        "TestImportLostCommitPostgres": (),
        "TestImportReadIsolationPostgres": (),
        "TestImportReceiptBindingPostgres": (),
        "TestImportRollbackPostgres": (),
        "TestImportSharedDeadlinePostgres": (),
        "TestImportShutdownPostgres": (),
        "TestManualDuringImportPostgres": (),
        "TestManualShutdownPostgres": (),
        "TestManualQuotaPostgres": (
            "rolling", "imports", "contention", "failures", "capacity", "delayed_commit", "canceled_cleanup",
        ),
        "TestPriceContractPostgres": (),
        "TestPriceFiltersPostgres": (),
        "TestHeadAd": (),
        "TestAdUsername": (),
        "TestUsernameConcurrency": (),
        "TestBlockedIdentityDials": (),
        "TestIdentityTimeoutWiring": (),
        "TestShutdownDuringUsernameWarning": (),
    },
    API + "/http": {
        "TestEarlyWriteRejection": (),
        "TestWriteCallerContext": (),
        "TestCreateBody": (),
        "TestImportUploadDeadline": (),
        "TestManualQuotaHTTP": (),
        "TestImportLimits": (),
        "TestImportValidationCapacity": (),
        "TestImportAdsBody": (
            "repeated_item_fields",
            "cross_item_defaults",
        ),
        "TestHandlerCreateAd": (),
        "TestHandlerImportAds": (),
        "TestHandlerListAds": (),
        "TestHandlerDeleteAd": (),
        "TestHandlerGetAd": (),
        "TestDeleteAdUsesCallerFromContext": (),
    },
    API + "/dao/postgres": {
        "TestSearchAds": (),
        "TestGetAdByID": (),
        "TestDeleteAdByID": (),
        "TestTransaction": ("preserves_the_commit_lock_error",),
        "TestImportReceipt": (),
        "TestManualQuotaStore": (),
        "TestManualQuotaStorePostgres": ("cutover", "window", "transaction", "lock_timeout", "retention"),
    },
    API + "/usecase": {
        "TestGetAdByID": (),
        "TestDeleteAdByID": (),
        "TestImportAds": (),
        "TestCreateAd": (
            "begin_deadline",
            "quota_deadline",
            "schema",
            "automatic_rollback",
            "unexpected_rollback",
            "canceled_connection",
            "broken_connection",
            "clock",
            "confirmed_lock",
        ),
        "TestImportReceiptWarning": (),
    },
    "github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/httpserver": {
        "TestShutdownDrainsActiveRequest": (),
        "TestAcceptDuringBlockedWarning": (),
        "TestServerErrorLog": (),
    },
}
CASES = CONTRACTS[API]
PACKAGES = {pkg: "test" for pkg in CONTRACTS}
COUNT = sum(1 + len(children) for cases in CONTRACTS.values() for children in cases.values())


def suite(cases=CASES, package=API):
    events = []
    if package == API:
        for pkg, required in CONTRACTS.items():
            if pkg != API:
                events.extend(suite(required, pkg))
    events.append(event("start", package=package))
    for parent, children in cases.items():
        events.append(event("run", parent, package))
        for name in children:
            child = f"{parent}/{name}"
            events.extend([event("run", child, package), event("pass", child, package)])
        events.append(event("pass", parent, package))
    return events + [event("pass", package=package)]


class TestResults(unittest.TestCase):
    def test_interleaved_packages_and_parallel_tests(self):
        events = [
            event("start", package="util"), event("run", "TestOne", "util"),
            event("pause", "TestOne", "util"), event("start", package="empty"),
            *suite(), event("skip", package="empty"), event("cont", "TestOne", "util"),
            event("attr", "TestOne", "util"), event("pass", "TestOne", "util"), event("pass", package="util"),
        ]
        packages = {**PACKAGES, "util": "test", "empty": "empty"}
        self.assertEqual(check(events, packages), COUNT + 1)

    @patch("check_tests.subprocess.check_output")
    def test_inventory_counts_external_tests(self, command):
        command.return_value = "external 0 1\ninternal 1 0\nempty 0 0\n"
        self.assertEqual(inventory(), {"external": "test", "internal": "test", "empty": "empty"})
        command.assert_called_once_with(
            ["go", "list", "-race", "-f", "{{.ImportPath}} {{len .TestGoFiles}} {{len .XTestGoFiles}}", "./..."],
            text=True,
        )

    def test_required_contracts(self):
        # A test with the same name in another package cannot fill the gap.
        for pkg, cases in CONTRACTS.items():
            for parent, children in cases.items():
                for child in (None, *children):
                    name = parent if child is None else parent + "/" + child
                    events = []
                    for line in suite():
                        row = json.loads(line)
                        test = row.get("Test", "")
                        if row["Package"] != pkg or not (test == name or test.startswith(name + "/")):
                            events.append(line)
                    with self.subTest(pkg=pkg, name=name):
                        for wrong in (False, True):
                            packages = PACKAGES.copy()
                            if wrong:
                                events.extend(suite({parent: children}, "other"))
                                packages["other"] = "test"
                            with self.assertRaises(ValueError) as caught:
                                check(events, packages)
                            self.assertIn(f"{pkg}: {name}", str(caught.exception))

    def test_every_database_scenario_is_required(self):
        for parent, children in CASES.items():
            with self.subTest(parent=parent), self.assertRaisesRegex(ValueError, parent):
                check(suite({p: c for p, c in CASES.items() if p != parent}), PACKAGES)
            for child in children:
                remaining = {**CASES, parent: [c for c in children if c != child]}
                with self.subTest(child=child), self.assertRaisesRegex(ValueError, child):
                    check(suite(remaining), PACKAGES)

    def test_renamed_or_misplaced_result(self):
        parent = "TestCanceledAdQueryPostgres"
        renamed = suite({**CASES, parent: ("READ", "DELETE")})
        with self.assertRaisesRegex(ValueError, "missing required"):
            check(renamed, PACKAGES)
        misplaced = renamed + suite({parent: ("GET",)}, "other")
        with self.assertRaisesRegex(ValueError, "missing required"):
            check(misplaced, {**PACKAGES, "other": "test"})

    def test_drain_and_report_multiple_failures_before_exiting(self):
        events = iter([
            event("start"), event("fail", "TestOne"), "{",
            json.dumps({"Action": "output", "Package": API, "Output": "cleanup done\n"}),
            json.dumps({"Action": "build-output", "ImportPath": "other", "Output": "compile error\n"}),
            json.dumps({"Action": "build-fail", "ImportPath": "other"}),
        ])
        output = io.StringIO()
        with redirect_stdout(output), self.assertRaises(ValueError) as caught:
            check(events, PACKAGES)
        self.assertIn("TestOne", str(caught.exception))
        self.assertIn("build-fail: other", str(caught.exception))
        self.assertEqual(output.getvalue(), "cleanup done\ncompile error\n")
        self.assertEqual(list(events), [])

    def test_empty_package_may_only_skip_without_test_results(self):
        start = event("start", package="empty")
        for events in (
            [start, event("pass", package="empty")],
            [start, event("run", "TestX", "empty"), event("pass", "TestX", "empty"),
             event("skip", package="empty")],
        ):
            with self.subTest(events=events), self.assertRaisesRegex(ValueError, "empty package"):
                check(suite() + events, {**PACKAGES, "empty": "empty"})

    def test_skipped_child_fails_even_when_parent_passes(self):
        events = suite()
        child = "TestConcurrentDeleteAdByIDPostgres/one_delete_wins"
        events[events.index(event("pass", child))] = event("skip", child)
        with self.assertRaisesRegex(ValueError, "one_delete_wins skip"):
            check(events, PACKAGES)

    def test_package_cannot_disappear_skip_or_pass_without_tests(self):
        packages = {**PACKAGES, "external": "test"}
        start = event("start", package="external")
        for extra in (
            [], [start], [start, event("skip", package="external")],
            [start, event("pass", package="external")],
        ):
            with self.subTest(extra=extra), self.assertRaisesRegex(ValueError, "external"):
                check(suite() + extra, packages)

    def test_failures_are_fatal(self):
        cases = {
            "compile": [json.dumps({"Action": "build-fail", "ImportPath": API})],
            "package failure after passes": suite()[:-1] + [event("fail")],
            "timeout": [event("start"), event("run", "TestStuck"), event("fail")],
            "test failure": [event("start"), event("run", "TestBad"), event("fail", "TestBad")],
            "conflicting results": suite()[:-1] + [event("fail", "TestGetAdByIDPostgres")],
        }
        for name, events in cases.items():
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, "fail"):
                check(events, PACKAGES)

    def test_malformed_or_incomplete_stream(self):
        cases = {
            "invalid JSON": suite() + ["{"],
            "wrong shape": suite() + ["[]"],
            "non-string package": suite() + [json.dumps({"Action": "output", "Package": 42, "Output": ""})],
            "blank package": suite() + [json.dumps({"Action": "output", "Package": " ", "Output": ""})],
            "blank import": suite() + [json.dumps({"Action": "build-output", "ImportPath": " ", "Output": ""})],
            "bad import": suite() + [json.dumps({"Action": "build-output", "ImportPath": True, "Output": ""})],
            "late output": suite() + [json.dumps({"Action": "output", "Package": API, "Output": ""})],
            "bad output": [event("start"), event("output"), *suite()[1:]],
            "no test name": [event("start"), event("run", 1), *suite()[1:]],
            "unknown event": [event("start"), event("unknown"), *suite()[1:]],
            "truncated package": suite()[:-1],
            "unfinished test": suite()[:-1] + [event("run", "TestNew"), event("pass")],
            "orphan pass": suite()[:-1] + [event("pass", "TestNew"), event("pass")],
            "duplicate": suite()[:-1] + suite()[1:],
        }
        for name, events in cases.items():
            with self.subTest(name=name), self.assertRaises(ValueError):
                check(events, PACKAGES)

    def test_subtest_must_run_while_its_parent_is_active(self):
        parent = "TestCanceledAdQueryPostgres"
        for action in ("run", "pass"):
            events = suite()
            i = events.index(event(action, parent))
            j = events.index(event(action, parent + "/GET"))
            events[i], events[j] = events[j], events[i]
            with self.subTest(action=action), self.assertRaisesRegex(ValueError, "subtest"):
                check(events, PACKAGES)

        events = suite()
        i = events.index(event("run", parent + "/GET"))
        events.insert(i, event("pause", parent))
        events.insert(i + 1, event("cont", parent))
        self.assertEqual(check(events, PACKAGES), COUNT)
        events.remove(event("cont", parent))
        events.insert(i + 3, event("cont", parent))
        with self.assertRaisesRegex(ValueError, "subtest"):
            check(events, PACKAGES)

    def test_tagged_output_requires_a_matching_test_run(self):
        parent = "TestHandlerGetAd"
        child = parent + "/success"
        output = json.dumps({"Action": "output", "Package": API, "Test": child, "Output": "ok\n"})
        events = suite()[:-1] + [event("run", parent), event("run", child), output,
                                event("pass", child), event("pass", parent), event("pass")]
        with redirect_stdout(io.StringIO()):
            self.assertEqual(check(events, PACKAGES), COUNT + 2)
            for remove in [("run",), ("pass",), ("run", "pass")]:
                missing = {event(action, child) for action in remove}
                with self.subTest(remove=remove), self.assertRaises(ValueError):
                    check([row for row in events if row not in missing], PACKAGES)

    def test_parallel_tests_require_a_single_pause_and_resume(self):
        for actions in (
            ("cont",), ("pause",), ("pause", "pause", "cont"), ("pause", "cont", "pause", "cont"),
        ):
            events = suite()[:-1] + [event(a, "TestParallel") for a in ("run", *actions, "pass")]
            with self.subTest(actions=actions), self.assertRaisesRegex(ValueError, "TestParallel"):
                check(events + [event("pass")], PACKAGES)

    def test_parallel_child_waits_for_its_parent_to_resume(self):
        parent, child = "TestBarrier", "TestBarrier/child"
        events = suite()[:-1] + [
            event("run", parent), event("run", child), event("pause", child), event("pause", parent),
            event("cont", parent), event("cont", child), event("pass", child), event("pass", parent),
            event("pass"),
        ]
        self.assertEqual(check(events, PACKAGES), COUNT + 2)
        events.remove(event("cont", parent))
        events.insert(events.index(event("pass", parent)), event("cont", parent))
        with self.assertRaisesRegex(ValueError, child):
            check(events, PACKAGES)

    def run_pipeline(self, exit_code, events=None, list_exit=0):
        with tempfile.TemporaryDirectory() as directory:
            go = Path(directory) / "go"
            go.write_text(f"""#!/bin/sh
echo "$* flags=$GOFLAGS" >&2
case "$1" in
    list) for pkg in {" ".join(PACKAGES)}; do echo "$pkg 1 0"; done; exit {list_exit} ;;
    test) cat; exit {exit_code} ;;
    *) exit 2 ;;
esac
""")
            go.chmod(0o700)
            env = dict(os.environ, PATH=directory + os.pathsep + os.environ["PATH"],
                       GOFLAGS="-skip=^TestGetAdByID$")
            return subprocess.run(
                ["bash", ".github/ci/run-tests.sh"], cwd=Path(__file__).resolve().parents[2], env=env,
                input="\n".join(suite() if events is None else events), capture_output=True, text=True, timeout=10,
            )

    def test_pipeline_reports_unavailable_package_inventory(self):
        result = self.run_pipeline(0, list_exit=2)
        self.assertEqual(result.returncode, 1)
        self.assertIn("go list", result.stderr)
        self.assertNotIn("Traceback", result.stderr)
        self.assertNotIn("Verified", result.stdout)

    def test_pipeline_ignores_inherited_go_filters(self):
        result = self.run_pipeline(0)
        self.assertEqual(result.returncode, 0, result.stderr)
        test_args, list_args = result.stderr.splitlines()
        self.assertCountEqual(test_args.split(), [
            "test", "-race", "-count=1", "-shuffle=on", "-json", "./...", "flags=-mod=readonly",
        ])
        self.assertTrue(list_args.startswith("list "))
        self.assertTrue(list_args.endswith("flags=-mod=readonly"))

    def test_pipeline_propagates_a_failed_go_command_after_valid_results(self):
        result = self.run_pipeline(42)
        self.assertIn(f"Verified {COUNT} passes", result.stdout, result.stderr)
        self.assertEqual(result.returncode, 42, result.stderr)

    def test_pipeline_rejects_skips_even_when_go_succeeds(self):
        events = suite()
        name = "TestDeleteAdByIDPostgres"
        events[events.index(event("pass", name))] = event("skip", name)
        events.insert(-1, json.dumps({"Action": "output", "Package": API, "Output": "cleanup finished\n"}))
        result = self.run_pipeline(0, events)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn(name + " skip", result.stderr)
        self.assertIn("cleanup finished", result.stdout)
