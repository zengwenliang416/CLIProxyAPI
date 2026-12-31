"""Drives wait-for-github-check.sh against a local fake of the GitHub API."""

import json
import os
import subprocess
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit

SCRIPT = Path(__file__).with_name("wait-for-github-check.sh")
SHA = "a" * 40
REPO = "owner/repo"
RUNS = f"/repos/{REPO}/actions/workflows/predeploy-test.yml/runs"


def run(run_id=1, status="completed", **overrides):
    return {
        "id": run_id,
        "head_sha": SHA,
        "repository": {"full_name": REPO},
        "head_repository": {"full_name": REPO},
        "path": ".github/workflows/predeploy-test.yml",
        "event": "push",
        "head_branch": "main",
        "run_attempt": 1,
        "run_started_at": f"2026-01-01T00:00:0{run_id}Z",
        "status": status,
        **overrides,
    }


def runs(*items):
    return 200, {"workflow_runs": list(items)}


def job(conclusion, status="completed", run_id=1, **overrides):
    return {
        "name": "predeploy-test",
        "head_sha": SHA,
        "run_id": run_id,
        "status": status,
        "conclusion": conclusion,
        **overrides,
    }


def jobs(*items):
    return 200, {"jobs": list(items)}


class GateTest(unittest.TestCase):
    def gate(self, run_responses, job_responses=None, **env):
        """Serve each response list in order, repeating its last entry.

        Jobs are keyed by (run ID, attempt). Like GitHub, the server answers a
        repeated URL from its cache.
        """
        cache = {}
        routes = {RUNS: list(run_responses)}
        for (run_id, attempt), responses in (job_responses or {}).items():
            routes[f"/repos/{REPO}/actions/runs/{run_id}/attempts/{attempt}/jobs"] = list(responses)

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                if self.path not in cache:
                    queue = routes.get(urlsplit(self.path).path, [(404, {})])
                    cache[self.path] = queue.pop(0) if len(queue) > 1 else queue[0]
                status, body = cache[self.path]
                payload = body if isinstance(body, bytes) else json.dumps(body).encode()
                self.send_response(status)
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

            def log_message(self, *args):
                pass

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, args=(0.01,), daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        settings = {
            "PATH": os.environ["PATH"],
            "CI_COMMIT_SHA": SHA,
            "GATE_API_URL": f"http://127.0.0.1:{server.server_port}",
            "GATE_REPOSITORY": REPO,
            "GATE_WORKFLOW_FILE": "predeploy-test.yml",
            "GATE_CHECK_NAME": "predeploy-test",
            "GATE_EVENT": "push",
            "GATE_BRANCH": "main",
            "GATE_POLL_SECONDS": "1",
            "GATE_APPEAR_SECONDS": "1",
            "GATE_MAX_WAIT_SECONDS": "3",
            **env,
        }
        return subprocess.run(
            ["bash", str(SCRIPT)], env=settings, text=True, capture_output=True, timeout=30
        )

    def assert_allowed(self, result):
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("predeploy-test passed", result.stdout)

    def assert_blocked(self, result, reason):
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn(reason, result.stdout + result.stderr)
        self.assertNotIn("passed", result.stdout)

    def test_success_is_allowed(self):
        self.assert_allowed(self.gate([runs(run())], {(1, 1): [jobs(job("success"))]}))

    def test_waits_for_run_to_appear_and_finish(self):
        self.assert_allowed(
            self.gate(
                [runs(), runs(run(status="in_progress")), runs(run())],
                {(1, 1): [jobs(job("success"))]},
                GATE_APPEAR_SECONDS="10",
                GATE_MAX_WAIT_SECONDS="20",
            )
        )

    def test_every_other_conclusion_is_blocked(self):
        for conclusion in (
            "failure", "cancelled", "skipped", "neutral", "timed_out",
            "action_required", "stale", "startup_failure", None,
        ):
            with self.subTest(conclusion=conclusion):
                result = self.gate([runs(run())], {(1, 1): [jobs(job(conclusion))]})
                self.assert_blocked(result, "concluded as")

    def test_missing_run_is_blocked(self):
        self.assert_blocked(self.gate([runs()]), "no matching workflow run found")

    def test_run_without_the_job_is_blocked(self):
        self.assert_blocked(self.gate([runs(run())], {(1, 1): [jobs()]}), "has no predeploy-test job")
        other = jobs(job("success", name="build"))
        self.assert_blocked(self.gate([runs(run())], {(1, 1): [other]}), "has no predeploy-test job")

    def test_unfinished_run_times_out(self):
        for status in ("queued", "in_progress", "waiting"):
            with self.subTest(status=status):
                self.assert_blocked(self.gate([runs(run(status=status))]), "timed out")

    def test_unrelated_runs_are_ignored(self):
        for field, value in {
            "head_sha": "b" * 40,
            "repository": {"full_name": "other/repo"},
            "head_repository": {"full_name": "fork/repo"},
            "path": ".github/workflows/other.yml",
            "event": "pull_request",
            "head_branch": "feature",
        }.items():
            with self.subTest(field=field):
                result = self.gate([runs(run(**{field: value}))], {(1, 1): [jobs(job("success"))]})
                self.assert_blocked(result, "no matching workflow run found")

    def test_api_errors_are_blocked(self):
        for status in (301, 403, 404, 429, 500, 502):
            with self.subTest(status=status):
                self.assert_blocked(self.gate([(status, {})]), f"HTTP {status}")
        self.assert_blocked(self.gate([runs(run())], {(1, 1): [(500, {})]}), "HTTP 500")

    def test_malformed_responses_are_blocked(self):
        for body in (b"", b"not json", {}, {"workflow_runs": None}):
            with self.subTest(body=body):
                self.assert_blocked(self.gate([(200, body)]), "unexpected workflow run list")
        self.assert_blocked(self.gate([runs(run())], {(1, 1): [(200, {})]}), "unexpected job list")

    def test_unreachable_api_is_blocked(self):
        result = self.gate([runs()], GATE_API_URL="http://127.0.0.1:1")
        self.assert_blocked(result, "GitHub API request failed")

    def test_latest_run_decides(self):
        old_then_new = [runs(run(2), run(1))]
        passed, failed = jobs(job("success")), jobs(job("failure"))
        new_failed, new_passed = jobs(job("failure", run_id=2)), jobs(job("success", run_id=2))
        self.assert_blocked(self.gate(old_then_new, {(1, 1): [passed], (2, 1): [new_failed]}), "failure")
        self.assert_allowed(self.gate(old_then_new, {(1, 1): [failed], (2, 1): [new_passed]}))

    def test_rerun_of_a_failed_run_waits_for_the_new_attempt(self):
        rerun = [runs(run(status="in_progress", run_attempt=2)), runs(run(run_attempt=2))]
        passed, failed = [jobs(job("success"))], [jobs(job("failure"))]
        self.assert_allowed(self.gate(rerun, {(1, 1): failed, (1, 2): passed}))
        self.assert_blocked(self.gate(rerun, {(1, 1): passed, (1, 2): failed}), "failure")

    def test_unfinished_job_in_a_completed_run_is_not_allowed_early(self):
        settling = [jobs(job(None, status="in_progress")), jobs(job("failure"))]
        self.assert_blocked(self.gate([runs(run())], {(1, 1): settling}), "failure")

    def test_invalid_settings_are_blocked(self):
        self.assert_blocked(self.gate([runs()], CI_COMMIT_SHA="abc"), "full Git SHA")
        self.assert_blocked(self.gate([runs()], CI_COMMIT_SHA=""), "CI_COMMIT_SHA")
        self.assert_blocked(self.gate([runs()], GATE_POLL_SECONDS="0"), "positive integers")


if __name__ == "__main__":
    unittest.main()
