#!/usr/bin/env python3
"""Run release smoke or sustained workloads in disposable local PostgreSQL."""

import argparse
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import time
from urllib.parse import parse_qs, unquote, urlsplit, urlunsplit
import uuid


CASES = {
    "classifieds": (
        "./internal/localverticals",
        "TestPostgresReleaseClassifiedFilteringWorkload",
        {"classified_filter_http"},
    ),
    "classifieds-edge": (
        "./internal/localverticals",
        "TestPostgresReleaseClassifiedEdgeWorkload",
        {"classified_edge_filter_http"},
    ),
    "checkout-edge": (
        "./internal/checkout",
        "TestPostgresReleaseCheckoutQuoteEdgeWorkload",
        {"checkout_edge_quote_http"},
    ),
    "dispatch": (
        "./internal/checkout",
        "TestPostgresReleaseQCommerceDispatchWorkload",
        {"qcommerce_ready_worker", "qcommerce_offer_batch", "qcommerce_rider_offers_http"},
    ),
    "dispatch-edge": (
        "./internal/fulfillment",
        "TestPostgresReleaseRiderDispatchEdgeWorkload",
        {"dispatch_edge_duty_offer_http"},
    ),
    "advertising": (
        "./internal/advertising",
        "TestPostgresReleaseAdTelemetryWorkload",
        {"ad_admission_http", "ad_diagnostic_http", "ad_concurrent_duplicate_http"},
    ),
    "advertising-edge": (
        "./internal/advertising",
        "TestPostgresReleaseAdPlacementEdgeWorkload",
        {"advertising_edge_placement_http"},
    ),
    "advertising-telemetry-edge": (
        "./internal/advertising",
        "TestPostgresReleaseAdTelemetryEdgeWorkload",
        {"advertising_edge_telemetry_http", "advertising_edge_telemetry_duplicate_http"},
    ),
}
MARKER = "P4U_RELEASE_METRIC "
CHECKS_MARKER = "P4U_RELEASE_CHECKS "
REDIS_IMAGE = "redis:8.10.0-alpine3.23"
POSTGRES_IMAGE = "postgres:17.10-alpine3.22"
GUEST_ROOT = "/run/p4u-release"
EDGE_PHASE_LIMITS = {
    "classifieds-edge": 840, "checkout-edge": 480, "advertising-edge": 840,
    "advertising-telemetry-edge": 840, "dispatch-edge": 840,
}
SUSTAINED_METRICS = {
    "classifieds": "classified_filter_http",
    "classifieds-edge": "classified_edge_filter_http",
    "checkout-edge": "checkout_edge_quote_http",
    "advertising": "ad_impression_http",
    "advertising-edge": "advertising_edge_placement_http",
    "advertising-telemetry-edge": "advertising_edge_telemetry_http",
    "dispatch": "qcommerce_assignment",
    "dispatch-edge": "dispatch_edge_duty_offer_http",
}
SUSTAINED_FIELDS = {
    "warmup_seconds": (3, 0, 30),
    "baseline_seconds": (30, 1, 120),
    "burst_seconds": (10, 1, 60),
    "soak_seconds": (0, 0, 900),
    "baseline_rps": (20, 1, 200),
    "workers": (16, 1, 64),
}
DISPATCH_DEFAULTS = {"warmup_seconds": 2, "baseline_seconds": 8, "burst_seconds": 4, "baseline_rps": 1, "workers": 1}


def connection():
    raw = os.environ.get("AUTHORITY_DATABASE_TEST_URL", "")
    try:
        parsed = urlsplit(raw)
        port = parsed.port or 5432
        params = parse_qs(parsed.query, strict_parsing=True)
    except ValueError:
        sys.exit("Invalid AUTHORITY_DATABASE_TEST_URL")
    if (
        parsed.scheme not in ("postgres", "postgresql")
        or parsed.hostname not in ("127.0.0.1", "localhost")
        or parsed.path not in ("/planext4u_local", "/planext4u_test")
        or parsed.fragment
        or set(params) - {"sslmode"}
        or len(params.get("sslmode", [])) > 1
    ):
        sys.exit("AUTHORITY_DATABASE_TEST_URL must be a supported loopback PostgreSQL URL")
    pg = {key: value for key, value in os.environ.items() if not key.startswith("PG")}
    pg.update(
        PGHOST=parsed.hostname,
        PGPORT=str(port),
        PGDATABASE=parsed.path[1:],
        PGUSER=unquote(parsed.username or "postgres"),
        PGPASSWORD=unquote(parsed.password or ""),
        PGSSLMODE=params.get("sslmode", ["prefer"])[0],
        PGCONNECT_TIMEOUT="5",
    )
    return parsed, pg


def execute_sql(query, environment):
    return subprocess.run(
        ["psql", "-X", "--set=ON_ERROR_STOP=1", "--quiet"],
        input=query,
        text=True,
        env=environment,
        timeout=30,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=True,
    )


def docker_args(context, *args):
    command = ["docker"]
    if context:
        command.extend(["--context", context])
    return command + list(args)


def docker_command(context, *args, env=None, timeout=30):
    return subprocess.run(
        docker_args(context, *args), env=env, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        timeout=timeout, check=True,
    ).stdout.strip()


class LinuxGuest:
    def __init__(self, context):
        self.context = context
        self.postgres = "p4u-release-postgres-" + uuid.uuid4().hex
        self.password = secrets.token_hex(32)
        self.created = False
        self.binaries = {}

    def prepare(self, root, packages):
        endpoint = docker_command(
            self.context, "context", "inspect", self.context,
            "--format", "{{.Endpoints.docker.Host}}",
        )
        if not endpoint.startswith("unix://"):
            raise ValueError("Guest mode requires a local Docker context with a Unix socket")
        architecture = docker_command(self.context, "info", "--format", "{{.Architecture}}")
        go_arch = {"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "amd64": "amd64"}.get(architecture)
        if go_arch is None:
            raise ValueError(f"Unsupported guest architecture {architecture}")
        with tempfile.TemporaryDirectory(prefix="p4u-release-binaries-") as directory:
            for index, package in enumerate(dict.fromkeys(packages)):
                print(f"Building {package} for linux/{go_arch}", file=sys.stderr, flush=True)
                binary = Path(directory) / f"workload-{index}"
                subprocess.run(
                    [os.environ.get("GO", "go"), "test", "-c", "-race=false", "-tags=integration", "-o", str(binary), package],
                    cwd=root,
                    env=dict(os.environ, GOOS="linux", GOARCH=go_arch, CGO_ENABLED="0"),
                    timeout=300, check=True, stdout=sys.stderr,
                )
                self.binaries[package] = binary.name
            docker_command(
                self.context, "create", "--pull=never", "--name", self.postgres,
                "--network", "none", "--env", "POSTGRES_PASSWORD", POSTGRES_IMAGE,
                env=dict(os.environ, POSTGRES_PASSWORD=self.password),
            )
            self.created = True
            docker_command(self.context, "start", self.postgres)
            self.wait_ready("PostgreSQL", self.postgres, "pg_isready", "-h", "127.0.0.1", "-U", "postgres")
            docker_command(self.context, "exec", self.postgres, "mkdir", "-p", GUEST_ROOT)
            docker_command(self.context, "cp", str(root / "migrations"), f"{self.postgres}:{GUEST_ROOT}/migrations", timeout=60)
            for binary in self.binaries.values():
                docker_command(self.context, "cp", str(Path(directory) / binary), f"{self.postgres}:{GUEST_ROOT}/{binary}", timeout=60)
        return go_arch

    def wait_ready(self, service, container, *command, env=None, expected=None):
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            try:
                flags = [arg for key in env for arg in ("--env", key)] if env else []
                output = docker_command(
                    self.context, "exec", *flags, container, *command,
                    env=dict(os.environ, **env) if env else None, timeout=3,
                )
                if expected is None or output == expected:
                    return
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
                pass
            time.sleep(0.25)
        raise TimeoutError(f"Disposable {service} did not become ready")

    def sql(self, query):
        docker_command(
            self.context, "exec", self.postgres,
            "psql", "-Xq", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "postgres", "-c", query,
        )

    def remove(self):
        if self.created:
            docker_command(self.context, "rm", "--force", "--volumes", self.postgres)

    def test_command(self, package, test, extra_seconds, keys):
        return [
            os.environ.get("GO", "go"), "tool", "test2json", "-t", "-p", package,
            *docker_args(self.context, "exec"),
            *[arg for key in keys for arg in ("--env", key)], self.postgres,
            f"{GUEST_ROOT}/{self.binaries[package]}", "-test.v=test2json", "-test.run", "^" + test + "$",
            f"-test.timeout={240 + extra_seconds}s",
        ]


def run_case(name, parsed, pg, root, sustained, redis_context, guest=None):
    package, test, required = CASES[name]
    extra_seconds = 0
    if sustained:
        phases = ["baseline", "burst"]
        for optional in ("warmup", "soak"):
            if sustained[optional + "_seconds"]:
                phases.append(optional)
        required = {f"{SUSTAINED_METRICS[name]}_{phase}" for phase in phases}
        if name == "advertising":
            required.add("ad_concurrent_duplicate_http")
        if name == "advertising-telemetry-edge":
            required.add("advertising_edge_telemetry_duplicate_http")
        extra_seconds = sum(sustained[phase + "_seconds"] for phase in phases)
    database = "p4u_release_load_" + uuid.uuid4().hex
    target = urlunsplit(parsed._replace(path="/" + database))
    password = guest.password if guest else pg["PGPASSWORD"]
    result = {"case": name, "status": "failed", "database_removed": False, "metrics": []}
    created = False
    redis_created = False
    redis_url = redis_password = ""
    step = "database setup"
    if name in EDGE_PHASE_LIMITS:
        redis_container = "p4u-release-redis-" + uuid.uuid4().hex
        result["redis_removed"] = False
    execute = guest.sql if guest else lambda sql: execute_sql(sql, pg)
    try:
        execute(f'CREATE DATABASE "{database}";\n')
        created = True
        workload_env = dict(
            P4U_RELEASE_WORKLOAD_DATABASE_URL=target,
            P4U_MIGRATIONS_TEST_ROOT=f"{GUEST_ROOT}/migrations" if guest else str(root / "migrations"),
        )
        if sustained:
            workload_env["P4U_RELEASE_WORKLOAD_SUSTAINED"] = json.dumps(sustained)
        if name in EDGE_PHASE_LIMITS:
            step = "Redis setup"
            redis_password = secrets.token_hex(32)
            network = ("--network", "container:" + guest.postgres) if guest else ("--publish", "127.0.0.1::6379")
            docker_command(
                redis_context, "create", "--pull=never", "--name", redis_container,
                *network, "--tmpfs", "/data",
                "--env", "P4U_WORKLOAD_REDIS_PASSWORD", REDIS_IMAGE, "sh", "-c",
                'exec redis-server --save "" --appendonly no --requirepass "$P4U_WORKLOAD_REDIS_PASSWORD"',
                env=dict(os.environ, P4U_WORKLOAD_REDIS_PASSWORD=redis_password),
            )
            redis_created = True
            docker_command(redis_context, "start", redis_container)
            if guest:
                guest.wait_ready(
                    "Redis", redis_container, "redis-cli", "--raw", "ping",
                    env={"REDISCLI_AUTH": redis_password}, expected="PONG",
                )
            address = "127.0.0.1:6379" if guest else docker_command(redis_context, "port", redis_container, "6379/tcp")
            host, _, port = address.rpartition(":")
            if host != "127.0.0.1" or not port.isdecimal() or not 1 <= int(port) <= 65535:
                result["error"] = "Disposable Redis did not publish an exact loopback port"
                return result
            redis_url = f"redis://:{redis_password}@{address}/0"
            workload_env["P4U_RELEASE_WORKLOAD_REDIS_URL"] = redis_url
            result["redis_image"] = REDIS_IMAGE
        step = "workload"
        env = dict(os.environ)
        env.pop("P4U_RELEASE_WORKLOAD_SUSTAINED", None)
        env.pop("P4U_RELEASE_WORKLOAD_REDIS_URL", None)
        env.update(workload_env)
        command = (
            guest.test_command(package, test, extra_seconds, workload_env)
            if guest else
            [os.environ.get("GO", "go"), "test", "-json", "-race", "-tags=integration",
             "-count=1", f"-timeout={240 + extra_seconds}s", "-run", "^" + test + "$", package]
        )
        go = subprocess.run(
            command,
            cwd=root,
            env=env,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            timeout=300 + extra_seconds,
        )
        root_pass = False
        outputs = []
        for line in go.stdout.splitlines():
            try:
                event = json.loads(line)
            except json.JSONDecodeError:
                outputs.append(line)
                continue
            if event.get("Action") == "pass" and event.get("Test") == test:
                root_pass = True
            output = event.get("Output", "").rstrip()
            if MARKER in output:
                result["metrics"].append(json.loads(output.split(MARKER, 1)[1]))
            if CHECKS_MARKER in output:
                result["checks"] = json.loads(output.split(CHECKS_MARKER, 1)[1])
            if output:
                outputs.append(output)
        measured = [metric["name"] for metric in result["metrics"]]
        checks_present = name not in EDGE_PHASE_LIMITS or bool(result.get("checks"))
        if go.returncode == 0 and root_pass and checks_present and set(measured) == required and len(measured) == len(required):
            result["status"] = "passed"
        else:
            result["error"] = "Workload failed, skipped, or omitted a metric"
            detail = "\n".join(outputs[-18:]).replace(target, "<database URL>")
            if password:
                detail = detail.replace(password, "<database password>")
                detail = detail.replace(parsed.password, "<database password>")
            if redis_password:
                detail = detail.replace(redis_url, "<Redis URL>").replace(redis_password, "<Redis password>")
            print(detail, file=sys.stderr)
    except subprocess.CalledProcessError as exc:
        result["error"] = f"Disposable {step} failed (exit {exc.returncode})"
    except (subprocess.TimeoutExpired, TimeoutError):
        result["error"] = "Local workload setup or execution timed out"
    except OSError as exc:
        result["error"] = f"Workload tool unavailable: {exc.filename}"
    finally:
        if redis_created:
            try:
                docker_command(redis_context, "rm", "--force", redis_container)
                result["redis_removed"] = True
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired, OSError):
                result["status"] = "failed"
                result["error"] = f"Could not remove generated Redis container {redis_container}"
        if created:
            try:
                execute(f'DROP DATABASE "{database}" WITH (FORCE);\n')
                result["database_removed"] = True
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired, OSError):
                result["status"] = "failed"
                result["error"] = f"Could not remove generated database {database}"
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__, epilog="Sustained dispatch defaults to one worker at 1 assignment/second with shorter phases.")
    parser.add_argument("--profile", choices=("smoke", "sustained"), default="smoke")
    parser.add_argument("--case", action="append", choices=CASES, help="Run only these cases")
    parser.add_argument("--report", type=Path, help="Write a new JSON result file")
    docker_options = parser.add_mutually_exclusive_group()
    docker_options.add_argument("--redis-docker-context", help="Optional host-mode Docker context for edge workload Redis")
    docker_options.add_argument("--linux-docker-context", help="Run benchmarks in an isolated local Docker Linux namespace")
    for field, (default, minimum, maximum) in SUSTAINED_FIELDS.items():
        parser.add_argument("--" + field.replace("_", "-"), type=int,
                            help=f"Sustained profile only. Range {minimum}–{maximum}, default {default}.")
    args = parser.parse_args()
    if args.report and args.report.exists():
        parser.error("--report must name a new file")
    sustained = None
    cases = args.case or [name for name in CASES if name not in EDGE_PHASE_LIMITS]
    if args.profile == "sustained":
        cases = args.case or ["classifieds"]
        sustained = {}
        for field, (default, minimum, maximum) in SUSTAINED_FIELDS.items():
            if "dispatch" in cases:
                default = DISPATCH_DEFAULTS.get(field, default)
            value = getattr(args, field)
            sustained[field] = default if value is None else value
            if not minimum <= sustained[field] <= maximum:
                parser.error(f"--{field.replace('_', '-')} must be between {minimum} and {maximum}")
        if set(cases) & {"dispatch", "advertising-edge", "advertising-telemetry-edge"}:
            rate = sustained["baseline_rps"]
            baseline_seconds = sum(sustained[field] for field in ("warmup_seconds", "baseline_seconds", "soak_seconds"))
            arrivals = rate * baseline_seconds + (5 * rate * sustained["burst_seconds"] + 1) // 2
            if "dispatch" in cases and (sustained["workers"] != 1 or arrivals > 40):
                parser.error("sustained dispatch requires --workers 1 and a profile of at most 40 unique orders")
            if "advertising-edge" in cases and arrivals > 9950:
                parser.error("sustained advertising-edge requires at most 9,950 total arrivals")
            if "advertising-telemetry-edge" in cases and arrivals > 4000:
                parser.error("sustained advertising-telemetry-edge requires at most 4,000 total arrivals")
        phases = [sustained[field] for field in ("warmup_seconds", "baseline_seconds", "burst_seconds", "soak_seconds")]
        for case in cases:
            if case in EDGE_PHASE_LIMITS and sum(seconds + 5 for seconds in phases if seconds) > EDGE_PHASE_LIMITS[case]:
                parser.error(f"sustained {case} requires phases and drains within {EDGE_PHASE_LIMITS[case] // 60} minutes")
    elif any(getattr(args, field) is not None for field in SUSTAINED_FIELDS):
        parser.error("sustained workload options require --profile sustained")
    root = Path(__file__).resolve().parent.parent
    cases = list(dict.fromkeys(cases))
    guest = LinuxGuest(args.linux_docker_context) if args.linux_docker_context else None
    redis_context = args.linux_docker_context or args.redis_docker_context
    execution = {"mode": "linux_namespace" if guest else "host", "race_detector": not guest}
    results = []
    try:
        if guest:
            execution["postgres_image"] = POSTGRES_IMAGE
            execution["architecture"] = guest.prepare(root, (CASES[case][0] for case in cases))
            parsed = urlsplit(f"postgresql://postgres:{guest.password}@127.0.0.1:5432/postgres?sslmode=disable")
            pg = None
        else:
            parsed, pg = connection()
        for case in cases:
            print(f"Running {case}", file=sys.stderr, flush=True)
            result = run_case(case, parsed, pg, root, sustained, redis_context, guest)
            results.append(result)
            print(f"{case}: {result['status']}", file=sys.stderr, flush=True)
    except (OSError, ValueError, subprocess.SubprocessError) as exc:
        if guest is None:
            raise
        execution["setup_error"] = f"Linux guest preparation failed ({type(exc).__name__})"
        if isinstance(exc, ValueError):
            execution["setup_error"] = str(exc)
    finally:
        if guest:
            try:
                guest.remove()
                execution["postgres_removed"] = True
            except (OSError, subprocess.SubprocessError):
                execution["postgres_removed"] = False
                execution["cleanup_error"] = f"Could not remove generated PostgreSQL container {guest.postgres}"
    passed = (
        len(results) == len(cases)
        and "setup_error" not in execution
        and execution.get("postgres_removed", True)
        and all(case["status"] == "passed" and case["database_removed"] and case.get("redis_removed", True) for case in results)
    )
    profile_name = "disposable_local_release_smoke"
    if sustained:
        scenario = cases[0] if len(cases) == 1 else "release"
        profile_name = f"disposable_local_{scenario}_sustained"
    report = {"profile": profile_name, "passed": passed, "execution": execution, "cases": results}
    if sustained:
        report["settings"] = sustained
    rendered = json.dumps(report, indent=2)
    if args.report:
        with args.report.open("x") as destination:
            destination.write(rendered + "\n")
    print(rendered)
    return 0 if passed else 1


if __name__ == "__main__":
    sys.exit(main())
