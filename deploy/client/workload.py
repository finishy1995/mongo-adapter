"""MongoDB 4.0 order workload. Each generator step issues one CRUD command."""

import argparse
from collections import Counter
import datetime
from http.client import HTTPException
import json
import os
import random
import signal
import threading
import time
from urllib.request import urlopen

SLOTS = 32
CUSTOMERS = 8


def require(condition, message):
    if not condition:
        raise ValueError(message)


def orders(collection, client, slot):
    # Reuse a bounded set of IDs. Retire only this client's unfinished order
    # after a restart or an ambiguous response. Never retry an increment.
    key = {"_id": "%s:%02d" % (client, slot)}
    old = collection.find_one(key)
    yield "find"
    if old is not None:
        require(old.get("client") == client and "number" in old, "foreign order")
        result = collection.delete_one(dict(key, client=client, number=old["number"]))
        require(result.deleted_count == 1, "unfinished order changed")
        yield "delete"

    customer = slot % CUSTOMERS
    while True:
        number = random.getrandbits(62)
        qty = random.randint(1, 5)
        price = random.choice([999, 2990, 5990, 14900])
        total = price * qty
        doc = dict(key, client=client, number=number, customer=customer,
                   created_at=datetime.datetime.utcnow(), state="placed", revision=0,
                   items=[{"sku": "sku-%03d" % random.randrange(100), "qty": qty, "price": price}],
                   total_cents=total, history=["placed"])
        require(collection.insert_one(doc).inserted_id == key["_id"], "wrong insert id")
        yield "insert"

        current = collection.find_one(key)
        require(current and current["number"] == number and current["items"] == doc["items"]
                and current["state"] == "placed", "placed order not found")
        yield "find"

        state = random.choice(["paid", "paid", "paid", "cancelled"])
        order = dict(key, client=client, number=number)
        result = collection.update_one(dict(order, state="placed", revision=0),
                                       {"$set": {"state": state}, "$inc": {"revision": 1},
                                        "$push": {"history": state}})
        require(result.matched_count == result.modified_count == 1, "order transition failed")
        yield "update"

        # At most four live orders per customer. Include _id to break price ties
        # and keep the page deterministic on the two server versions.
        page = collection.find(
            {"client": client, "customer": customer, "state": state, "total_cents": {"$gte": 999}},
            {"number": 1, "total_cents": 1},
        ).sort([("total_cents", -1), ("_id", 1)]).limit(5)
        require(dict(key, number=number, total_cents=total) in list(page), "order missing from page")
        yield "find"

        current = collection.find_one(key)
        require(current and current["number"] == number and current["revision"] == 1
                and current["history"] == ["placed", state], "wrong order history")
        yield "find"

        result = collection.delete_one(dict(order, state=state, revision=1))
        require(result.deleted_count == 1, "archive cleanup failed")
        yield "delete"

        require(collection.find_one(key) is None, "deleted order still visible")
        yield "find"


def pause_reason(status):
    if status.get("mode") != "mirror" or not status.get("mirror"):
        return "mirror_required"
    mirror = status["mirror"]
    if mirror["gap"]:
        return "gap:" + mirror["stop"]
    if not status["healthy"]:
        return "unhealthy"
    # Leave ample space for both clients between samples, even on a slow WAN.
    if (mirror["pending"] >= min(100, mirror["capacity"] / 2)
            or mirror["bytes"] >= mirror["max_bytes"] / 2):
        return "backlog"
    return ""


def check_adapter():
    try:
        with urlopen("http://adapter:8080/status", timeout=2) as response:
            return pause_reason(json.load(response))
    except (OSError, HTTPException, ValueError, KeyError, TypeError):
        return "status_unavailable"


def run(collection, client, tps, stop):
    from pymongo.errors import PyMongoError

    flows = [orders(collection, client, slot) for slot in range(SLOTS)]
    failed = 0
    counts = Counter()
    interval = 1.0 / tps
    reported = due = time.monotonic()
    poll_at = 0
    paused = ""
    while not stop.is_set():
        now = time.monotonic()
        if now >= poll_at:
            reason = check_adapter()
            if reason != paused:
                print("client=%s state=%s" % (client, reason or "running"))
                paused = reason
            now = time.monotonic()
            poll_at = now + 0.5
        if now - reported >= 10:
            print("client=%s state=%s target_tps=%d tps=%.1f errors_total=%d crud=%s" %
                  (client, paused or "running", tps, sum(counts.values()) / (now - reported),
                   failed, dict(counts)))
            reported = now
            counts.clear()
        if paused:
            stop.wait(0.5)
            due = time.monotonic()
            continue
        if stop.wait(max(0, due - now)):
            break
        # Pick a different customer's workflow on each tick to avoid waves
        # of synchronized inserts, updates and deletes across the two clients.
        index = random.randrange(SLOTS)
        try:
            counts[next(flows[index])] += 1
        except (PyMongoError, ValueError, KeyError) as exc:
            failed += 1
            reason = str(exc) if isinstance(exc, ValueError) else type(exc).__name__
            print("client=%s slot=%d error=%s" % (client, index, reason))
            flows[index] = orders(collection, client, index)
            stop.wait(1)
        # Never send a catch-up burst after a stall.
        due = max(due + interval, time.monotonic())


def main():
    import pymongo

    parser = argparse.ArgumentParser()
    parser.add_argument("client", choices=["client1", "client2"])
    parser.add_argument("--tps", type=int, default=os.getenv("CLIENT_TPS", "50"))
    args = parser.parse_args()
    if args.tps < 1:
        parser.error("TPS must be positive")
    stop = threading.Event()
    for sig in (signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, lambda *_: stop.set())
    with pymongo.MongoClient("adapter", 27017, appname=args.client, retryWrites=False, w=1,
                             serverSelectionTimeoutMS=5000, connectTimeoutMS=5000,
                             socketTimeoutMS=10000) as connection:
        version = connection.server_info()["version"]
        require(version.startswith("4.0."), "expected a MongoDB 4.0 primary")
        print("client=%s pymongo=%s primary=%s target_tps=%d" %
              (args.client, pymongo.version, version, args.tps))
        run(connection.mongo_adapter_soak.orders, args.client, args.tps, stop)


if __name__ == "__main__":
    main()
