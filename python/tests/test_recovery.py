"""Exercise offline CLI recovery through the same API clients use after restart."""

from __future__ import annotations

import hashlib
import os
import subprocess
import threading
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit
from xml.etree import ElementTree

import pytest
import requests
from conftest import _binary_path, _free_port

from litemlflow import Client


def cli(*args, env=None, check=True):
    return subprocess.run(
        [_binary_path(), *args], env=env, text=True, capture_output=True, check=check, timeout=15
    )


@contextmanager
def serve(directory, env=None):
    from time import monotonic, sleep

    addr = f"127.0.0.1:{_free_port()}"
    url = f"http://{addr}"
    with subprocess.Popen(
        [_binary_path(), "up", "--data", directory, "--addr", addr],
        env=env,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    ) as proc:
        try:
            deadline = monotonic() + 8
            while monotonic() < deadline and proc.poll() is None:
                try:
                    if requests.get(url + "/readyz", timeout=1).ok:
                        break
                except requests.ConnectionError:
                    pass
                sleep(0.05)
            else:
                pytest.fail("test server did not become ready")
            yield url
        finally:
            proc.terminate()


@contextmanager
def http_fixture(handler):
    with ThreadingHTTPServer(("127.0.0.1", 0), handler) as server:
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}"
        finally:
            server.shutdown()
            thread.join()


def artifact_url(url, run):
    return f"{url}/api/2.0/mlflow-artifacts/artifacts/{run}/model.bin"


def seed(url, name):
    client = Client(url)
    exp = client.create_experiment(name)
    run = client.create_run(exp)
    for step in range(3):
        run.log_metric("loss", 3 - step, step=step, timestamp_ms=100 + step)
    run.log_param("seed", "42")
    run.set_tag("source", name)
    requests.put(artifact_url(url, run.id), data=name.encode(), timeout=3).raise_for_status()
    run.finish()
    return run.id


def verify(url, run, name):
    client = Client(url)
    info = client.get_run(run)
    exp = client.get_experiment_by_name(name)
    assert info["info"]["experiment_id"] == exp["experiment_id"]
    assert info["info"]["status"] == "FINISHED"
    assert {"key": "seed", "value": "42"} in info["data"]["params"]
    assert {"key": "source", "value": name} in info["data"]["tags"]
    points = client.get_metric_history(run, "loss")
    assert [(p["step"], p["value"], p["timestamp"]) for p in points] == [
        (i, 3 - i, 100 + i) for i in range(3)
    ]
    resp = requests.get(artifact_url(url, run), timeout=3)
    resp.raise_for_status()
    assert hashlib.sha256(resp.content).digest() == hashlib.sha256(name.encode()).digest()


def test_import_resume_and_source_identity(tmp_path):
    target = tmp_path / "target"
    with serve(tmp_path / "source-a") as source:
        run_a = seed(source, "experiment-a")

        class FlakySource(BaseHTTPRequestHandler):
            fail = True

            def forward(self):
                if self.fail and "metrics/get-history" in self.path:
                    self.send_error(503)
                    return
                body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                reply = requests.request(
                    self.command,
                    source + self.path,
                    data=body,
                    headers={"Content-Type": "application/json"},
                    timeout=5,
                )
                self.send_response(reply.status_code)
                self.end_headers()
                self.wfile.write(reply.content)

            do_GET = do_POST = forward  # noqa: N815 (BaseHTTPRequestHandler dispatch names)

        with http_fixture(FlakySource) as proxy:
            args = ("import-mlflow", "--data", target, "--from", proxy)
            cli(*args, "--dry-run")
            assert not target.exists()
            existing = tmp_path / "existing"
            existing.mkdir()
            marker = existing / "litemlflow.db"
            marker.write_bytes(b"do not open")
            cli("import-mlflow", "--data", existing, "--from", proxy, "--dry-run")
            assert list(existing.iterdir()) == [marker] and marker.read_bytes() == b"do not open"
            assert cli(*args, check=False).returncode != 0
            FlakySource.fail = False
            cli(*args)
            cli(*args)

    with serve(tmp_path / "source-b") as source:
        run_b = seed(source, "experiment-b")
        cli("import-mlflow", "--data", target, "--from", source)
    with serve(target) as url:
        verify(url, run_a, "experiment-a")
        verify(url, run_b, "experiment-b")


class Bucket(BaseHTTPRequestHandler):
    objects: dict[str, bytes]

    def do_PUT(self):
        self.objects[self.path] = self.rfile.read(int(self.headers["Content-Length"]))
        self.send_response(200)
        self.end_headers()

    def do_GET(self):
        location = urlsplit(self.path)
        query = parse_qs(location.query)
        if "list-type" in query:
            prefix = query["prefix"][0]
            root = ElementTree.Element("ListBucketResult")
            for path, data in self.objects.items():
                key = path.split("/", 2)[2]
                if key.startswith(prefix):
                    entry = ElementTree.SubElement(root, "Contents")
                    ElementTree.SubElement(entry, "Key").text = key
                    ElementTree.SubElement(entry, "Size").text = str(len(data))
            body = ElementTree.tostring(root)
        elif self.path in self.objects:
            body = self.objects[self.path]
        else:
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def test_backup_restore_to_empty_storage(tmp_path):
    class TestBucket(Bucket):
        objects = {}

    with http_fixture(TestBucket) as endpoint:
        env = dict(
            os.environ,
            LITEMLFLOW_ARTIFACT_BACKEND="s3",
            LITEMLFLOW_S3_ENDPOINT=endpoint,
            LITEMLFLOW_S3_BUCKET="test",
            LITEMLFLOW_S3_ACCESS_KEY="fixture",
            LITEMLFLOW_S3_SECRET_KEY="fixture",
            LITEMLFLOW_S3_REGION="us-east-1",
        )
        src, archive = tmp_path / "source", tmp_path / "backup.tgz"
        with serve(src, env) as url:
            active = seed(url, "active")
            deleted = seed(url, "deleted")
            requests.post(
                url + "/api/2.0/mlflow/runs/delete", json={"run_id": deleted}, timeout=3
            ).raise_for_status()
            cli("backup", "--data", src, "--out", archive, "--include-s3", env=env)
        saved = archive.read_bytes()
        assert cli(
            "backup", "--data", tmp_path / "absent", "--out", archive, check=False
        ).returncode
        assert archive.read_bytes() == saved
        original_objects = TestBucket.objects.copy()
        TestBucket.objects.clear()
        for backend in ("fs", "s3"):
            dest = tmp_path / backend
            dest.mkdir()
            damaged = tmp_path / "damaged.tgz"
            damaged.write_bytes(saved[:-8])
            args = ("restore", "--data", dest, "--artifact-backend", backend, "--in")
            assert cli(*args, damaged, env=env, check=False).returncode
            assert not list(dest.iterdir())
            if backend == "s3":
                key = next(iter(original_objects))
                TestBucket.objects[key] = b"unrelated"
                assert cli(*args, archive, env=env, check=False).returncode
                assert TestBucket.objects[key] == b"unrelated" and not list(dest.iterdir())
                TestBucket.objects[key] = original_objects[key]
            cli(*args, archive, env=env)
            with serve(dest, dict(env, LITEMLFLOW_ARTIFACT_BACKEND=backend)) as restored:
                verify(restored, active, "active")
                requests.post(
                    restored + "/api/2.0/mlflow/runs/restore", json={"run_id": deleted}, timeout=3
                ).raise_for_status()
                verify(restored, deleted, "deleted")
