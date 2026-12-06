#!/usr/bin/env python3
"""Contract tests for the default-off host telemetry sampler."""

import importlib.util
import json
import pathlib
import threading
import sys
import tempfile
import time
import unittest
from unittest import mock


SAMPLER = pathlib.Path(__file__).with_name("nfr-sampler.py")
SPEC = importlib.util.spec_from_file_location("nfr_sampler", SAMPLER)
sampler = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(sampler)


class ReadOnlyPostgresContract(unittest.TestCase):
    def test_fixed_select_session_has_both_read_only_guards(self):
        sql = sampler.POSTGRES_SAMPLE_SQL
        self.assertTrue(sql.startswith("BEGIN READ ONLY;"))
        for setting in ("transaction_read_only", "default_transaction_read_only", "statement_timeout", "lock_timeout", "application_name"):
            self.assertIn(setting, sql)
        self.assertTrue(sql.rstrip().endswith("ROLLBACK;"))
        args = sampler.postgres_argv("a" * 64, "app_user", "app_db")
        self.assertIn("--env", args)
        self.assertIn("PGAPPNAME=multica_nfr_sampler", args)
        self.assertIn(
            "PGOPTIONS=-c default_transaction_read_only=on -c statement_timeout=1000 "
            "-c lock_timeout=250 -c application_name=multica_nfr_sampler",
            args,
        )
        self.assertIn("BEGIN READ ONLY;", sampler.POSTGRES_SAMPLE_SQL)

    def test_rejects_unvalidated_container_and_database_values(self):
        with self.assertRaises(ValueError):
            sampler.postgres_argv("not-a-container-id", "app_user", "app_db")
        with self.assertRaises(ValueError):
            sampler.postgres_argv("a" * 64, "user;drop", "app_db")

    def test_missing_statistics_uses_aggregate_activity_fallback(self):
        setting = "\nt\n"
        fallback = "\nt\npg_stat_activity|2|IO\n"
        with mock.patch.object(sampler, "run_bounded", side_effect=[sampler.Unavailable("view missing"), fallback, setting + "2|IO\n"]) as run:
            sample = sampler.postgres_sample("a" * 64, "app_user", "app_db")
        self.assertEqual(sample["source"], "pg_stat_activity")
        self.assertIn("2|IO", sample["result"])
        self.assertIn("2|IO", sample["activity"])
        self.assertEqual(run.call_count, 3)


class SanitizationAndCheckpointContract(unittest.TestCase):
    def test_counter_reset_and_invalid_interval_are_gaps_not_zero(self):
        self.assertEqual(sampler.counter_delta(2, (5, 100), 160), (None, "http_5xx_counter_reset"))
        self.assertEqual(sampler.counter_delta(8, (5, 100), 200), (None, "http_5xx_interval_unavailable"))
        self.assertEqual(sampler.counter_delta(8, (5, 100), 160), (3, None))

    def test_ingest_waits_for_live_sqlite_writer_and_commits_atomically(self):
        with tempfile.TemporaryDirectory() as temp:
            path = pathlib.Path(temp) / "telemetry.db"
            writer = sampler.init_db(path)
            writer.execute("BEGIN IMMEDIATE")
            finished = threading.Event()
            failures = []

            def ingest():
                worker = sampler.init_db(path)
                try:
                    sampler.ingest_jsonl(worker, [], now=1000)
                except Exception as error:
                    failures.append(error)
                finally:
                    worker.close()
                    finished.set()

            thread = threading.Thread(target=ingest)
            thread.start()
            self.assertFalse(finished.wait(0.05))
            writer.execute("COMMIT")
            thread.join(timeout=2)
            self.assertTrue(finished.is_set())
            self.assertEqual(failures, [])
            self.assertEqual(writer.execute("SELECT count(*) FROM samples").fetchone()[0], 0)
            writer.close()

    def test_combined_cap_uses_allocated_blocks_of_real_files(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            db = sampler.init_db(root / "telemetry.db")
            source = root / "events.jsonl"
            source.write_bytes(b"x" * 4096)
            profiles = root / "profiles"
            profiles.mkdir()
            (profiles / "heap.pb.gz").write_bytes(b"y" * 4096)
            allocated = sampler.allocated_files_bytes([db_path for db_path in (root / "telemetry.db", str(root / "telemetry.db") + "-journal", profiles, source)])
            self.assertGreaterEqual(allocated, 8192)
            with mock.patch.object(sampler, "MAX_TOTAL_BYTES", allocated + 10_000_000 - 1):
                with self.assertRaises(sampler.Unavailable):
                    sampler.enforce_total_cap(root / "telemetry.db", [source], profiles)
            db.close()

    def test_sample_counter_and_checkpoints_roll_back_together(self):
        with tempfile.TemporaryDirectory() as temp:
            db = sampler.init_db(pathlib.Path(temp) / "telemetry.db")
            row = (1000, "blue", "a" * 40, None, None, None, "{}", "unavailable", None, None, "[]")
            with self.assertRaises(TypeError):
                sampler.ingest_jsonl(db, [None], now=1000, sample_row=row, counter_row=(7, 1000))
            self.assertEqual(db.execute("SELECT count(*) FROM samples").fetchone()[0], 0)
            self.assertEqual(db.execute("SELECT count(*) FROM metric_counters").fetchone()[0], 0)
            db.close()

    def test_profile_capture_retains_recent_bundles_within_combined_cap(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            previous = root / f"capture-{int(time.time())}"
            previous.mkdir(mode=0o700)
            saved = previous / "heap.txt"
            saved.write_bytes(b"previous capture")
            with mock.patch.object(sampler, "run_bounded", return_value=b"profile"):
                path, size = sampler.capture_profiles("a" * 64, root, "safe activity")
            self.assertTrue(saved.exists())
            self.assertTrue(pathlib.Path(path).is_dir())
            self.assertEqual(size, sum(p.stat().st_size for p in pathlib.Path(path).iterdir()))
            self.assertLessEqual(sampler.profile_bytes(root), sampler.MAX_PROFILES_BYTES)

    def test_resource_metrics_read_vm_rss_from_proc_status(self):
        with mock.patch.object(sampler, "run_bounded", side_effect=["51.0%|200MiB / 1GiB", "Name:\tserver\nVmRSS:\t196608 kB\n"]):
            self.assertEqual(sampler.backend_resources("a" * 64), (51.0, 201_326_592))

    def test_subprocess_output_is_bounded_while_streaming(self):
        with self.assertRaises(sampler.Unavailable):
            sampler.run_bounded([sys.executable, "-c", "print('x' * 100000)"], max_output=128)

    def test_subprocess_deadline_stops_slow_command(self):
        started = time.monotonic()
        with self.assertRaises(sampler.Unavailable):
            sampler.run_bounded([sys.executable, "-c", "import time; time.sleep(5)"], timeout=0.1)
        self.assertLess(time.monotonic() - started, 2)

    def test_sample_once_uses_fixed_loopback_metrics_exec_and_persists(self):
        with tempfile.TemporaryDirectory() as temp:
            args = type("Args", (), {"state_dir": temp, "compose_project": "demo", "cutover_state": "/cutover.json", "rum_jsonl": [], "pg_user": "app_user", "pg_database": "app_db"})()
            identity = {"colour": "blue", "commit": "a" * 40, "backend_ref": "backend:stable", "backend_id": "b" * 64, "backend_image": "sha256:image", "pg_id": "c" * 64, "pg_image": "sha256:pg"}
            with mock.patch.object(sampler, "active_identity", return_value=identity), \
                 mock.patch.object(sampler, "verify_identity") as verify, \
                 mock.patch.object(sampler, "enforce_total_cap"), \
                 mock.patch.object(sampler, "run_bounded", return_value="go_goroutines 4") as run, \
                 mock.patch.object(sampler, "backend_resources", return_value=(1.0, 1024)), \
                 mock.patch.object(sampler, "postgres_sample", return_value={"source": "pg_stat_activity", "result": "safe", "activity": "safe"}):
                sampler.sample_once(args)
            argv = run.call_args.args[0]
            self.assertEqual(argv[:4], [sampler.DOCKER_BIN, "exec", identity["backend_id"], "busybox"])
            self.assertIn("http://127.0.0.1:9090/metrics", argv)
            self.assertIn("wget", argv)
            self.assertEqual(verify.call_count, 1)
            db = sampler.init_db(pathlib.Path(temp) / "telemetry.db")
            self.assertEqual(db.execute("SELECT count(*) FROM samples").fetchone()[0], 1)
            db.close()

    def test_metrics_labels_and_unapproved_names_are_discarded(self):
        parsed = sampler.parse_metrics('''# HELP go_goroutines count
go_goroutines 12
multica_http_requests_total{method="GET",route="/private?token=secret",status="503"} 8
private_metric{user="alice"} 2
''')
        self.assertEqual(parsed, {"go_goroutines": 12.0, "http_5xx_total": 8.0})
        self.assertNotIn("private", json.dumps(parsed))
        self.assertNotIn("secret", json.dumps(parsed))

    def test_partial_jsonl_is_not_checkpointed_until_complete(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            db = sampler.init_db(root / "telemetry.db")
            src = root / "events.jsonl"
            src.write_bytes(b'{"event":"page_ready","route":"issue"}')
            sampler.ingest_jsonl(db, [src], now=1000)
            self.assertEqual(db.execute("SELECT count(*) FROM rum_events").fetchone()[0], 0)
            self.assertEqual(db.execute("SELECT offset FROM checkpoints").fetchone()[0], 0)
            with src.open("ab") as output:
                output.write(b"\n")
            sampler.ingest_jsonl(db, [src], now=1001)
            self.assertEqual(db.execute("SELECT count(*) FROM rum_events").fetchone()[0], 1)
            self.assertEqual(db.execute("SELECT offset FROM checkpoints").fetchone()[0], src.stat().st_size)
            db.close()

    def test_checkpoint_resumes_after_database_restart(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            db_path = root / "telemetry.db"
            source = root / "events.jsonl"
            source.write_text('{"event":"page_ready","route":"issue"}\n')
            db = sampler.init_db(db_path)
            sampler.ingest_jsonl(db, [source], now=1000)
            db.close()
            with source.open("a") as output:
                output.write('{"event":"region_ready","region":"issue_body"}\n')
            db = sampler.init_db(db_path)
            sampler.ingest_jsonl(db, [source], now=1001)
            self.assertEqual(db.execute("SELECT count(*) FROM rum_events").fetchone()[0], 2)
            self.assertEqual(db.execute("SELECT offset FROM checkpoints").fetchone()[0], source.stat().st_size)
            db.close()

    def test_checkpoint_restarts_at_zero_after_source_truncation(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            db = sampler.init_db(root / "telemetry.db")
            source = root / "events.jsonl"
            source.write_text('{"event":"page_ready","route":"issue","duration_ms":12345}\n')
            sampler.ingest_jsonl(db, [source], now=1000)
            source.write_text('{"event":"page_ready"}\n')
            sampler.ingest_jsonl(db, [source], now=1001)
            checkpoint = db.execute("SELECT offset,gap FROM checkpoints").fetchone()
            self.assertEqual(checkpoint, (source.stat().st_size, "rotation_or_truncation"))
            self.assertEqual(db.execute("SELECT count(*) FROM rum_events").fetchone()[0], 2)
            db.close()

    def test_cpu_trigger_needs_two_samples_and_cooldown_includes_attempts(self):
        with tempfile.TemporaryDirectory() as temp:
            db = sampler.init_db(pathlib.Path(temp) / "telemetry.db")
            with mock.patch.object(sampler, "capture_profiles", return_value=("private/capture", 4)) as capture:
                sampler.update_spike_state(db, 100, 50, 0, None, "a" * 64, temp, "safe")
                self.assertEqual(capture.call_count, 0)
                sampler.update_spike_state(db, 160, 50, 0, None, "a" * 64, temp, "safe")
                self.assertEqual(capture.call_count, 1)
                sampler.update_spike_state(db, 200, 50, 0, None, "a" * 64, temp, "safe")
                self.assertEqual(capture.call_count, 1)
                self.assertEqual(db.execute("SELECT outcome FROM captures").fetchone()[0], "captured")
            db.close()

    def test_spike_hysteresis_resets_after_sample_gap_and_cooldown_expires(self):
        with tempfile.TemporaryDirectory() as temp:
            db = sampler.init_db(pathlib.Path(temp) / "telemetry.db")
            with mock.patch.object(sampler, "capture_profiles", return_value=("private/capture", 4)) as capture:
                sampler.update_spike_state(db, 100, 50, 0, None, "a" * 64, temp, "safe")
                sampler.update_spike_state(db, 191, 50, 0, None, "a" * 64, temp, "safe")
                self.assertEqual(capture.call_count, 0)
                sampler.update_spike_state(db, 250, 50, 0, None, "a" * 64, temp, "safe")
                self.assertEqual(capture.call_count, 1)
                sampler.update_spike_state(db, 1_149, 0, 0, None, "a" * 64, temp, "safe")
                sampler.update_spike_state(db, 1_150, 50, 0, None, "a" * 64, temp, "safe")
                sampler.update_spike_state(db, 1_210, 50, 0, None, "a" * 64, temp, "safe")
                self.assertEqual(capture.call_count, 2)
            db.close()

    def test_http_5xx_triggers_immediately_even_on_failed_capture_attempt(self):
        with tempfile.TemporaryDirectory() as temp:
            db = sampler.init_db(pathlib.Path(temp) / "telemetry.db")
            with mock.patch.object(sampler, "capture_profiles", side_effect=sampler.Unavailable("test failure")) as capture:
                sampler.update_spike_state(db, 100, 0, 0, 5, "a" * 64, temp, "safe")
                self.assertEqual(capture.call_count, 1)
                self.assertEqual(db.execute("SELECT outcome FROM captures").fetchone()[0], "failed")
                sampler.update_spike_state(db, 200, 0, 0, 5, "a" * 64, temp, "safe")
                self.assertEqual(capture.call_count, 1)
            db.close()

    def test_capture_requires_identity_before_and_after_and_discards_straddling_bundle(self):
        with tempfile.TemporaryDirectory() as temp:
            db = sampler.init_db(pathlib.Path(temp) / "telemetry.db")
            bundle = pathlib.Path(temp) / "capture"
            bundle.mkdir()
            checks = mock.Mock(side_effect=[None, sampler.Unavailable("slot changed")])
            with mock.patch.object(sampler, "capture_profiles", return_value=(str(bundle), 4)):
                sampler.update_spike_state(db, 100, 0, 0, 5, "a" * 64, temp, "safe", identity_check=checks)
            self.assertEqual(checks.call_count, 2)
            self.assertFalse(bundle.exists())
            self.assertEqual(db.execute("SELECT outcome FROM captures").fetchone()[0], "failed")
            db.close()

    def test_systemd_service_is_root_private_and_timer_is_minutely(self):
        root = SAMPLER.parent
        service = (root / "nfr-sampler.service").read_text()
        timer = (root / "nfr-sampler.timer").read_text()
        self.assertIn("ConditionPathExists=/etc/multica/nfr-sampler.json", service)
        self.assertIn("User=root", service)
        self.assertIn("Group=root", service)
        self.assertIn("UMask=0077", service)
        self.assertIn("OnUnitActiveSec=1min", timer)

    def test_unknown_rum_fields_are_dropped(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            db = sampler.init_db(root / "telemetry.db")
            src = root / "events.jsonl"
            src.write_text('{"event":"page_ready","route":"issue","user_id":"sensitive"}\n')
            sampler.ingest_jsonl(db, [src], now=1000)
            self.assertEqual(db.execute("SELECT count(*) FROM rum_events").fetchone()[0], 0)
            self.assertEqual(db.execute("SELECT gap FROM checkpoints").fetchone()[0], "unknown_fields")
            db.close()


if __name__ == "__main__":
    unittest.main()
