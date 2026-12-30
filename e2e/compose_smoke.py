"""Run the Compose workload on fresh 4.0 and 8.0 containers, without Atlas."""

import http.client
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[1]

# An explicit local target and a new project on every run. Never read the
# developer's mounted YAML, .env, or any existing MongoDB port or volume.
OVERRIDE = """
services:
  mongodb40:
    cpus: 1
    mem_limit: 1g
  adapter:
    cpus: 1
    mem_limit: 512m
  target80:
    image: mongo:8.0
    networks: [soak]
    cpus: 1
    mem_limit: 1g
    command: ["mongod", "--bind_ip_all", "--wiredTigerCacheSizeGB", "0.25"]
    tmpfs: [/data/db, /data/configdb]
"""

COMPARE = """
from pymongo import MongoClient
from bson import BSON

def rows(host):
    with MongoClient(host, 27017, serverSelectionTimeoutMS=5000, retryWrites=False) as c:
        docs = list(c.mongo_adapter_soak.orders.find().sort("_id", 1))
        print(host, c.server_info()["version"], len(docs), "orders")
        assert len(docs) <= 64
        assert {doc["client"] for doc in docs} == {"client1", "client2"}
        return [BSON.encode(doc) for doc in docs]

assert rows("mongodb40") == rows("target80")
"""


class ComposeSmoke(unittest.TestCase):
    def compose(self, *args):
        return subprocess.check_output([*self.command, *args], cwd=ROOT, env=self.env,
                                       text=True, timeout=600).strip()

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        tmp = Path(directory.name)
        override, config = tmp / "test.yaml", tmp / "adapter.yaml"
        override.write_text(OVERRIDE)
        template = (ROOT / "deploy/adapter.example.yaml").read_text()
        self.assertEqual(template.count("REPLACE_WITH_ATLAS_SRV_URI"), 1)
        config.write_text(template.replace("REPLACE_WITH_ATLAS_SRV_URI",
                                           "mongodb://target80:27017/?directConnection=true"))
        config.chmod(0o644)
        self.env = dict(os.environ, ADAPTER_CONFIG=str(config), ADAPTER_HTTP_PORT="0", CLIENT_TPS="50")
        self.command = ["docker", "compose", "--env-file", os.devnull, "-p",
                        "adapter-test-" + secrets.token_hex(6), "-f", "compose.yaml", "-f", str(override)]
        self.addCleanup(self.compose, "down", "--volumes", "--rmi", "local")
        self.compose("up", "-d", "--build", "--wait", "--wait-timeout", "120")

    def get(self, path):
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        try:
            conn.request("GET", path)
            res = conn.getresponse()
            self.assertEqual(res.status, 200)
            self.assertEqual(res.getheader("Content-Type"), "application/json")
            return json.load(res)
        finally:
            conn.close()

    def test_crud_and_resume(self):
        checkpoint = 0
        for run in range(2):
            if run:
                self.compose("stop", "adapter")
                self.compose("up", "-d", "--wait", "--wait-timeout", "60")
            host, port = self.compose("port", "adapter", "8080").rsplit(":", 1)
            self.assertEqual(host, "127.0.0.1")
            self.port = int(port)
            self.assertTrue(self.get("/health")["healthy"])
            time.sleep(12)
            for name in ("client1", "client2"):
                log = self.compose("logs", "--tail=4", name)
                self.assertIn("client=" + name, log)
                self.assertIn("target_tps=50", log)
                self.assertIn("errors_total=0", log)
            self.compose("stop", "client1", "client2")
            for _ in range(50):
                status = self.get("/status")
                if not status["mirror"]["pending"]:
                    break
                time.sleep(0.2)
            m, traffic = status["mirror"], status["traffic"]
            print(json.dumps(status), flush=True)
            self.assertTrue(status["healthy"])
            self.assertEqual(traffic["failed"], 0)
            for op in ("find", "insert", "update", "delete"):
                self.assertGreater(traffic[op], 0)
            self.assertEqual(m["pending"], 0)
            self.assertEqual(m["seq"], m["checkpoint"])
            writes = sum(traffic[op] for op in ("insert", "update", "delete"))
            self.assertEqual(m["reads"]["legacy"], traffic["find"])
            self.assertEqual(m["reads"]["target"], 0)
            self.assertEqual(m["checkpoint"], checkpoint + writes)
            self.assertEqual(m["matched"], writes)
            self.assertEqual(m["sync_lag_ms"], 0)
            self.assertEqual(m["sync_threshold_ms"], 1000)
            self.assertFalse(m["gap"])
            checkpoint = m["checkpoint"]
            print(self.compose("run", "--rm", "--no-deps", "--entrypoint", "python",
                               "client1", "-c", COMPARE), flush=True)


if __name__ == "__main__":
    unittest.main()
