import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from soak_exporter import TAIL_BYTES, latest_sample, scrape


class ExporterTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.report = Path(directory.name)

    def test_missing_and_partial_samples(self):
        report = self.report / "not-started"
        metrics = scrape(report).decode()
        self.assertIn('sample_available{source="clients"} 0', metrics)
        self.assertIn('sample_available{source="resources"} 0', metrics)
        self.assertNotIn("sample_timestamp", metrics)
        (self.report / "resources.jsonl").write_bytes(
            b'{"time":12}\ninvalid\n{"time":84}'
        )
        self.assertEqual(latest_sample(self.report, "resources"), ({"time": 12}, 12))

    def test_go_rfc3339_nanos_on_python_310(self):
        path = self.report / "clients.jsonl"
        path.write_bytes(b'{"utc":"2025-01-01T00:00:00.123456789Z"}\n')
        self.assertEqual(latest_sample(self.report, "clients")[1], 1735689600.123456)

    def test_does_not_read_outside_tail(self):
        path = self.report / "resources.jsonl"
        path.write_bytes(b'{"time":12}\n' + b" " * TAIL_BYTES)
        self.assertEqual(latest_sample(self.report, "resources"), (None, None))
        sample = b'{"time":42}\n'
        path.write_bytes(b'{}\n' + sample + b" " * (TAIL_BYTES - len(sample)))
        self.assertEqual(latest_sample(self.report, "resources"), ({"time": 42}, 42))

    def test_samples_use_recorded_time_and_export_operational_signals(self):
        case = self.report / "00-mixed-250"
        case.mkdir()
        clients = {
            "utc": "2025-01-01T00:00:00Z",
            "online_clients": None,
            "planned_clients": 250,
            "get": {"total": {"status": {"200": 12}}},
            "rollback_success": 4,
            "churn_errors": 2,
            "notification": {"finalized": {"received": 3, "p99_ms": 12}},
        }
        resources = {
            "time": 1735689610,
            "containers": {"app": {"cpu_ns": 2000000000}, "db": {"restarts": 7}},
            "generator": {"rss_bytes": 9876},
        }
        for name, sample in (("clients", clients), ("resources", resources)):
            (case / f"{name}.jsonl").write_text(json.dumps(sample) + "\n")
        with patch("soak_exporter.time.time", return_value=1735689690):
            metrics = scrape(self.report).decode()
        for metric in (
            'sample_age_seconds{source="clients"} 90.0',
            'sample_age_seconds{source="resources"} 80',
            'sample_timestamp_seconds{source="clients"} 1735689600.0',
            'operation_status_total{operation="get",status="200"} 12',
            'notification_p99_seconds{scope="finalized"} 0.012',
            'container_cpu_usage_seconds_total{container="app"} 2.0',
            'container_restarts_total{container="db"} 7',
            'online_clients_available 0',
            'generator_rss_bytes 9876',
            'rollback_success_total 4',
            'churn_errors_total 2',
        ):
            self.assertIn("confhub_soak_" + metric + "\n", metrics)
        self.assertNotIn("confhub_soak_online_clients ", metrics)
        (self.report / "01-mixed-500").mkdir()
        self.assertNotIn(b"planned_clients", scrape(self.report))
