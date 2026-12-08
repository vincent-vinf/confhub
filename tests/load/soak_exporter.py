#!/usr/bin/env python3
"""Expose the latest ConfHub soak JSONL samples at a loopback-only /metrics.

Use confhub_soak_sample_available and confhub_soak_sample_age_seconds (or
compare confhub_soak_sample_timestamp_seconds with time()) to gate alerts.
Availability means a sample exists, not that the producer is still running.
"""

import argparse
import datetime
import json
import math
import os
import re
import time
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

TAIL_BYTES = 256 * 1024
SOURCES = ("clients", "resources")
SCENARIO = re.compile(r"\d{2,}-[a-z0-9_-]+-[0-9.]+")
STATUS = re.compile(r"-?[0-9]{1,3}")


def finite(value):
    try:
        return type(value) in (int, float) and math.isfinite(value)
    except OverflowError:
        return False


def sample_timestamp(source, sample):
    if source == "clients":
        value = sample.get("utc")
        if not isinstance(value, str):
            return None
        # Go emits RFC3339Nano; Python 3.10 accepts exactly 3 or 6 fractional digits.
        value = re.sub(r"\.(\d+)", lambda m: "." + m[1][:6].ljust(6, "0"), value)
        if value.endswith("Z"):
            value = value[:-1] + "+00:00"
        value = datetime.datetime.fromisoformat(value)
        return value.timestamp() if value.tzinfo is not None else None
    value = sample.get("time")
    return value if finite(value) else None


def latest_sample(directory, source):
    try:
        with (directory / f"{source}.jsonl").open("rb") as stream:
            size = stream.seek(0, os.SEEK_END)
            start = max(0, size - TAIL_BYTES)
            # Include one boundary byte in the read so an aligned first record
            # is retained without ever parsing a partial leading record.
            stream.seek(max(0, start - 1))
            records = stream.read(size - max(0, start - 1)).split(b"\n")
    except OSError:
        return None, None
    for record in reversed(records[bool(start) : -1]):
        try:
            sample = json.loads(record)
            if isinstance(sample, dict):
                timestamp = sample_timestamp(source, sample)
                if timestamp is not None and timestamp > 0:
                    return sample, timestamp
        except (ValueError, OverflowError, OSError, RecursionError):
            continue
    return None, None


def sample_directory(report):
    """Accept a case directory directly, or the report root created by run.py."""
    if any((report / f"{source}.jsonl").is_file() for source in SOURCES):
        return report
    try:
        cases = (
            path
            for path in report.iterdir()
            if SCENARIO.fullmatch(path.name) and path.is_dir()
        )
        # Do not fall back to samples from a previous case during startup.
        return max(cases, key=lambda path: int(path.name.split("-", 1)[0]), default=report)
    except OSError:
        return report


def section(sample, key):
    value = sample.get(key)
    return value if isinstance(value, dict) else {}


class Metrics:
    def __init__(self):
        self.families = {}

    def add(self, name, value, labels="", kind="gauge", scale=1):
        if isinstance(value, bool):
            value = int(value)
        if not finite(value):
            return
        name = "confhub_soak_" + name
        _, series = self.families.setdefault(name, (kind, []))
        suffix = "{" + labels + "}" if labels else ""
        series.append(f"{name}{suffix} {value if scale == 1 else value * scale}")

    def encode(self):
        return "".join(
            f"# TYPE {name} {kind}\n" + "\n".join(series) + "\n"
            for name, (kind, series) in self.families.items()
        ).encode("ascii")


def client_metrics(add, sample):
    for key in ("planned_clients", "connected_clients", "online_clients", "final", "elapsed_seconds", "window_seconds"):
        add(key, sample.get(key))
    add("online_clients_available", finite(sample.get("online_clients")))
    for key in ("recorder_dropped", "rollback_success", "rollback_errors", "churn_success", "churn_errors"):
        add(key + "_total", sample.get(key), kind="counter")
    add("recorder_dropped_window", sample.get("recorder_dropped_delta"))
    for operation in ("get", "publish"):
        labels = f'operation="{operation}"'
        for period, suffix, kind in (("total", "_total", "counter"), ("delta", "_window", "gauge")):
            counts = section(section(sample, operation), period)
            for field in ("scheduled", "dropped", "ok", "errors"):
                add("operations_" + field + suffix, counts.get(field), labels, kind)
            for code, count in section(counts, "status").items():
                if STATUS.fullmatch(code):
                    add("operation_status" + suffix, count, f'{labels},status="{code}"', kind)
    notification = section(sample, "notification")
    finalized = section(notification, "finalized")
    for key in ("expected", "received", "unobserved", "invalid"):
        kind = "gauge" if key == "unobserved" else "counter"
        name = "notification_" + key + ("_total" if kind == "counter" else "")
        add(name, notification.get(key), 'scope="all"', kind)
        add(name, finalized.get(key), 'scope="finalized"', kind)
    add("notification_p99_seconds", section(notification, "publish_start_to_callback").get("p99_ms"), 'scope="all"', scale=0.001)
    add("notification_p99_seconds", finalized.get("p99_ms"), 'scope="finalized"', scale=0.001)
    runtime = section(sample, "runtime")
    for key in ("goroutines", "heap_objects", "heap_bytes", "go_memory_bytes", "heap_released_bytes"):
        add("generator_" + key, runtime.get(key))
    add("generator_gc_cycles_total", runtime.get("gc_cycles"), kind="counter")


def resource_metrics(add, sample):
    containers = section(sample, "containers")
    for name in ("app", "app2", "app3", "db"):
        container = section(containers, name)
        labels = f'container="{name}"'
        for key in ("working_set_bytes", "rss_bytes", "running", "oom"):
            add("container_" + key, container.get(key), labels)
        # Docker reports cumulative CPU time; rate() gives cores consumed.
        for key, metric in (("cpu_ns", "cpu_usage"), ("throttle_ns", "cpu_throttled")):
            add(f"container_{metric}_seconds_total", container.get(key), labels, "counter", 1e-9)
        add("container_restarts_total", container.get("restarts"), labels, "counter")
    generator = section(sample, "generator")
    add("generator_rss_bytes", generator.get("rss_bytes"))
    add("generator_cpu_seconds_total", generator.get("cpu_seconds"), kind="counter")
    add("report_free_bytes", sample.get("report_free_bytes"))


def scrape(report):
    metrics = Metrics()
    directory = sample_directory(report)
    for source, collect in (("clients", client_metrics), ("resources", resource_metrics)):
        sample, timestamp = latest_sample(directory, source)
        labels = f'source="{source}"'
        metrics.add("sample_available", sample is not None, labels)
        if sample is not None:
            metrics.add("sample_timestamp_seconds", timestamp, labels)
            metrics.add("sample_age_seconds", time.time() - timestamp, labels)
            collect(metrics.add, sample)
    return metrics.encode()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--report-dir", type=Path, required=True)
    parser.add_argument("--port", type=int, default=19874)
    args = parser.parse_args()

    class Handler(BaseHTTPRequestHandler):
        def setup(self):
            self.request.settimeout(5)
            super().setup()

        def do_GET(self):
            if self.path != "/metrics":
                self.send_error(404)
                return
            body = scrape(args.report_dir)
            self.send_response(200)
            self.send_header("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, format, *args):
            pass  # Do not journal every Prometheus scrape.

    with HTTPServer(("127.0.0.1", args.port), Handler) as server:
        server.serve_forever()


if __name__ == "__main__":
    main()
