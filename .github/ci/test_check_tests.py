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
CASES = {
    "TestGetAdByIDPostgres": ("GET_/ads/1", "GET_/ads/4294967297", "GET_/ads/101",
                              "query_failure_returns_500"),
    "TestDeleteAdByIDPostgres": (),
    "TestDeleteAdRollbackPostgres": (),
    "TestConcurrentDeleteAdByIDPostgres": ("one_delete_wins", "former_owner_cannot_delete_after_transfer"),
    "TestCanceledAdQueryPostgres": ("GET", "DELETE"),
}
DATABASE_RESULTS = sum(1 + len(children) for children in CASES.values())


def suite(cases=CASES, package=API):
    events = [event("start", package=package)]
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
        packages = {API: "test", "util": "test", "empty": "empty"}
        self.assertEqual(check(events, packages), DATABASE_RESULTS + 1)

    @patch("check_tests.subprocess.check_output")
    def test_inventory_counts_external_tests(self, command):
        command.return_value = "external 0 1\ninternal 1 0\nempty 0 0\n"
        self.assertEqual(inventory(), {"external": "test", "internal": "test", "empty": "empty"})
        command.assert_called_once_with(
            ["go", "list", "-race", "-f", "{{.ImportPath}} {{len .TestGoFiles}} {{len .XTestGoFiles}}", "./..."],
            text=True,
        )

    def test_every_database_scenario_is_required(self):
        for parent, children in CASES.items():
            with self.subTest(parent=parent), self.assertRaisesRegex(ValueError, parent):
                check(suite({p: c for p, c in CASES.items() if p != parent}), {API: "test"})
            for child in children:
                remaining = {**CASES, parent: [c for c in children if c != child]}
                with self.subTest(child=child), self.assertRaisesRegex(ValueError, child):
                    check(suite(remaining), {API: "test"})

    def test_renamed_or_misplaced_result(self):
        parent = "TestCanceledAdQueryPostgres"
        renamed = suite({**CASES, parent: ("READ", "DELETE")})
        with self.assertRaisesRegex(ValueError, "missing PostgreSQL"):
            check(renamed, {API: "test"})
        misplaced = renamed + suite({parent: ("GET",)}, "other")
        with self.assertRaisesRegex(ValueError, "missing PostgreSQL"):
            check(misplaced, {API: "test", "other": "test"})

    def test_drain_and_report_multiple_failures_before_exiting(self):
        events = iter([
            event("start"), event("fail", "TestOne"), "{",
            json.dumps({"Action": "output", "Package": API, "Output": "cleanup done\n"}),
            json.dumps({"Action": "build-output", "ImportPath": "other", "Output": "compile error\n"}),
            json.dumps({"Action": "build-fail", "ImportPath": "other"}),
        ])
        output = io.StringIO()
        with redirect_stdout(output), self.assertRaises(ValueError) as caught:
            check(events, {API: "test"})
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
                check(suite() + events, {API: "test", "empty": "empty"})

    def test_skipped_child_fails_even_when_parent_passes(self):
        events = suite()
        child = "TestConcurrentDeleteAdByIDPostgres/one_delete_wins"
        events[events.index(event("pass", child))] = event("skip", child)
        with self.assertRaisesRegex(ValueError, "one_delete_wins skip"):
            check(events, {API: "test"})

    def test_package_cannot_disappear_skip_or_pass_without_tests(self):
        packages = {API: "test", "external": "test"}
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
                check(events, {API: "test"})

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
                check(events, {API: "test"})

    def test_subtest_must_run_while_its_parent_is_active(self):
        parent = "TestCanceledAdQueryPostgres"
        for action in ("run", "pass"):
            events = suite()
            i = events.index(event(action, parent))
            j = events.index(event(action, parent + "/GET"))
            events[i], events[j] = events[j], events[i]
            with self.subTest(action=action), self.assertRaisesRegex(ValueError, "subtest"):
                check(events, {API: "test"})

        events = suite()
        i = events.index(event("run", parent + "/GET"))
        events.insert(i, event("pause", parent))
        events.insert(i + 1, event("cont", parent))
        self.assertEqual(check(events, {API: "test"}), DATABASE_RESULTS)
        events.remove(event("cont", parent))
        events.insert(i + 3, event("cont", parent))
        with self.assertRaisesRegex(ValueError, "subtest"):
            check(events, {API: "test"})

    def test_tagged_output_requires_a_matching_test_run(self):
        parent = "TestHandlerGetAd"
        child = parent + "/success"
        output = json.dumps({"Action": "output", "Package": API, "Test": child, "Output": "ok\n"})
        events = suite()[:-1] + [event("run", parent), event("run", child), output,
                                event("pass", child), event("pass", parent), event("pass")]
        with redirect_stdout(io.StringIO()):
            self.assertEqual(check(events, {API: "test"}), DATABASE_RESULTS + 2)
            for remove in [("run",), ("pass",), ("run", "pass")]:
                missing = {event(action, child) for action in remove}
                with self.subTest(remove=remove), self.assertRaises(ValueError):
                    check([row for row in events if row not in missing], {API: "test"})

    def test_parallel_tests_require_a_single_pause_and_resume(self):
        for actions in (
            ("cont",), ("pause",), ("pause", "pause", "cont"), ("pause", "cont", "pause", "cont"),
        ):
            events = suite()[:-1] + [event(a, "TestParallel") for a in ("run", *actions, "pass")]
            with self.subTest(actions=actions), self.assertRaisesRegex(ValueError, "TestParallel"):
                check(events + [event("pass")], {API: "test"})

    def test_parallel_child_waits_for_its_parent_to_resume(self):
        parent, child = "TestBarrier", "TestBarrier/child"
        events = suite()[:-1] + [
            event("run", parent), event("run", child), event("pause", child), event("pause", parent),
            event("cont", parent), event("cont", child), event("pass", child), event("pass", parent),
            event("pass"),
        ]
        self.assertEqual(check(events, {API: "test"}), DATABASE_RESULTS + 2)
        events.remove(event("cont", parent))
        events.insert(events.index(event("pass", parent)), event("cont", parent))
        with self.assertRaisesRegex(ValueError, child):
            check(events, {API: "test"})

    def run_pipeline(self, exit_code, events=None, list_exit=0):
        with tempfile.TemporaryDirectory() as directory:
            go = Path(directory) / "go"
            go.write_text(f"""#!/bin/sh
echo "$* flags=$GOFLAGS" >&2
case "$1" in
    list) echo "{API} 1 0"; exit {list_exit} ;;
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
        self.assertIn(f"Verified {DATABASE_RESULTS} passes", result.stdout, result.stderr)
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
