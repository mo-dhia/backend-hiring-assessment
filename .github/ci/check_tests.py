"""Check an uncached, single-run Go test event stream against the package inventory."""

import json
import subprocess
import sys

API = "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api"
REQUIRED = {
    API: {
        "TestCanceledAdQueryPostgres",
        "TestCanceledAdQueryPostgres/DELETE",
        "TestCanceledAdQueryPostgres/GET",
        "TestConcurrentDeleteAdByIDPostgres",
        "TestConcurrentDeleteAdByIDPostgres/former_owner_cannot_delete_after_transfer",
        "TestConcurrentDeleteAdByIDPostgres/one_delete_wins",
        "TestConcurrentImportPostgres",
        "TestConcurrentImportPostgres/cancel_holder",
        "TestConcurrentImportPostgres/conflict",
        "TestConcurrentImportPostgres/identical",
        "TestConcurrentImportPostgres/timeout_waiter",
        "TestDeleteAdByIDPostgres",
        "TestDeleteAdRollbackPostgres",
        "TestGetAdByIDPostgres",
        "TestGetAdByIDPostgres/GET_/ads/1",
        "TestGetAdByIDPostgres/GET_/ads/101",
        "TestGetAdByIDPostgres/GET_/ads/4294967297",
        "TestGetAdByIDPostgres/query_failure_returns_500",
        "TestImportAdsPostgres",
        "TestImportAdsPostgres/commit_rejection",
        "TestImportAdsPostgres/cross_item_defaults",
        "TestImportAdsPostgres/keyed",
        "TestImportAdsPostgres/maintenance",
        "TestImportAdsPostgres/manual",
        "TestImportAdsPostgres/missing_migration",
        "TestImportAdsPostgres/repeated_item_fields",
        "TestImportAdsPostgres/retry_window",
        "TestImportAdsPostgres/unkeyed",
        "TestImportAdsPostgres/unkeyed_commit_rejection",
        "TestImportInsertLockPostgres",
        "TestImportInsertLockPostgres/finalize",
        "TestImportInsertLockPostgres/keyed",
        "TestImportInsertLockPostgres/unkeyed",
        "TestImportLostCommitPostgres",
        "TestImportReadIsolationPostgres",
        "TestImportReceiptBindingPostgres",
        "TestImportRollbackPostgres",
        "TestImportSharedDeadlinePostgres",
        "TestImportShutdownPostgres",
        "TestManualDuringImportPostgres",
        "TestManualShutdownPostgres",
        "TestManualQuotaPostgres",
        "TestManualQuotaPostgres/rolling",
        "TestManualQuotaPostgres/imports",
        "TestManualQuotaPostgres/contention",
        "TestManualQuotaPostgres/failures",
        "TestManualQuotaPostgres/capacity",
        "TestManualQuotaPostgres/delayed_commit",
        "TestManualQuotaPostgres/canceled_cleanup",
        "TestPriceContractPostgres",
        "TestPriceFiltersPostgres",
        "TestHeadAd",
        "TestAdUsername",
        "TestUsernameConcurrency",
        "TestBlockedIdentityDials",
        "TestIdentityTimeoutWiring",
        "TestShutdownDuringUsernameWarning",
    },
    API + "/http": {
        "TestEarlyWriteRejection",
        "TestWriteCallerContext",
        "TestCreateBody",
        "TestImportUploadDeadline",
        "TestManualQuotaHTTP",
        "TestImportLimits",
        "TestImportValidationCapacity",
        "TestImportAdsBody",
        "TestImportAdsBody/repeated_item_fields",
        "TestImportAdsBody/cross_item_defaults",
        "TestHandlerCreateAd",
        "TestHandlerImportAds",
        "TestHandlerListAds",
        "TestHandlerDeleteAd",
        "TestHandlerGetAd",
        "TestDeleteAdUsesCallerFromContext",
    },
    API + "/dao/postgres": {
        "TestSearchAds",
        "TestGetAdByID",
        "TestDeleteAdByID",
        "TestTransaction",
        "TestTransaction/preserves_the_commit_lock_error",
        "TestImportReceipt",
        "TestManualQuotaStore",
        "TestManualQuotaStorePostgres",
        "TestManualQuotaStorePostgres/cutover",
        "TestManualQuotaStorePostgres/window",
        "TestManualQuotaStorePostgres/transaction",
        "TestManualQuotaStorePostgres/lock_timeout",
        "TestManualQuotaStorePostgres/retention",
    },
    API + "/usecase": {
        "TestGetAdByID",
        "TestDeleteAdByID",
        "TestImportAds",
        "TestCreateAd",
        "TestCreateAd/begin_deadline",
        "TestCreateAd/quota_deadline",
        "TestCreateAd/schema",
        "TestCreateAd/automatic_rollback",
        "TestCreateAd/unexpected_rollback",
        "TestCreateAd/canceled_connection",
        "TestCreateAd/broken_connection",
        "TestCreateAd/clock",
        "TestCreateAd/confirmed_lock",
        "TestImportReceiptWarning",
    },
    "github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/httpserver": {
        "TestShutdownDrainsActiveRequest",
        "TestAcceptDuringBlockedWarning",
        "TestServerErrorLog",
    },
}


def inventory():
    # Go reports packages without test files as skipped, including in successful runs.
    template = "{{.ImportPath}} {{len .TestGoFiles}} {{len .XTestGoFiles}}"
    result = subprocess.check_output(["go", "list", "-race", "-f", template, "./..."], text=True)
    packages = {}
    for line in result.splitlines():
        name, internal, external = line.split()
        packages[name] = "test" if int(internal) + int(external) else "empty"
    return packages


def read_results(lines):
    # Always drain Go's stdout. Closing the pipe on the first failure can kill
    # the producer while other packages are still cleaning up their fixtures.
    results = []
    errors = []
    for line in lines:
        try:
            event = json.loads(line)
            if not isinstance(event, dict):
                raise ValueError("expected a Go test event")
            action = event.get("Action")
            pkg = event.get("Package")
            test = event.get("Test")
            build = action in ("build-output", "build-fail")
            source = event.get("ImportPath") if build else pkg
            if not isinstance(source, str) or not source.strip():
                raise ValueError("invalid Go package name")
            if "Test" in event and (not isinstance(test, str) or not test):
                raise ValueError("invalid test name")
            if action in ("output", "build-output"):
                if not isinstance(event.get("Output"), str):
                    raise ValueError("invalid Go test output")
                print(event["Output"], end="", flush=True)
                if not build:
                    results.append((action, pkg, test))
            elif action in ("fail", "build-fail"):
                errors.append(f"{action}: {source} {test or ''}")
            else:
                results.append((action, pkg, test))
        except ValueError as error:
            errors.append(str(error))
    if errors:
        raise ValueError("\n".join(errors))
    return results


def check(lines, packages=None):
    results = read_results(lines)
    if packages is None:
        packages = inventory()
    pending = set(packages)
    running = {}
    passed = {pkg: set() for pkg in packages}
    for action, pkg, test in results:
        if action == "start" and pkg in pending and not test:
            pending.remove(pkg)
            running[pkg] = {}
            continue
        if pkg not in running:
            raise ValueError(f"unexpected package event: {pkg} {action}")
        active = running[pkg]
        if action == "output" and not test:
            continue
        if test:
            # Subtest names may themselves contain slashes, such as GET_/ads/1.
            parent = test.split("/", 1)[0]
            if test != parent and action in ("run", "cont"):
                if active.get(parent) not in ("running", "resumed"):
                    raise ValueError(f"subtest without active parent: {test}")
            if action == "run" and test not in active and test not in passed[pkg]:
                active[test] = "running"
            elif action == "pause" and active.get(test) == "running":
                active[test] = "paused"
            elif action == "cont" and active.get(test) == "paused":
                active[test] = "resumed"
            elif action == "pass" and active.get(test) in ("running", "resumed"):
                if "/" not in test and any(name.startswith(test + "/") for name in active):
                    raise ValueError(f"unfinished subtests of {test}")
                del active[test]
                passed[pkg].add(test)
            elif action not in ("output", "attr") or test not in active:
                raise ValueError(f"unexpected test event: {pkg} {test} {action}")
        else:
            if active:
                raise ValueError(f"unfinished tests in {pkg}: {sorted(active)}")
            if packages[pkg] == "empty":
                if action != "skip" or passed[pkg]:
                    raise ValueError(f"unexpected results for empty package {pkg}")
            elif action != "pass" or not passed[pkg]:
                raise ValueError(f"missing passing tests for {pkg}")
            del running[pkg]

    if pending or running:
        raise ValueError(f"incomplete packages: {sorted(pending | running.keys())}")
    missing = [f"{pkg}: {name}" for pkg, names in REQUIRED.items()
               for name in sorted(names - passed.get(pkg, set()))]
    if missing:
        raise ValueError(f"missing required results: {missing}")
    return sum(map(len, passed.values()))


if __name__ == "__main__":
    try:
        total = check(sys.stdin)
    except (OSError, subprocess.CalledProcessError) as error:
        sys.exit(f"go list failed: {error}")
    except (KeyError, TypeError, ValueError) as error:
        sys.exit(f"Go test verification failed: {error}")
    print(f"Verified {total} passes including {sum(map(len, REQUIRED.values()))} required results.")
