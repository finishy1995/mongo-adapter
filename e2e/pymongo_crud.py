"""Run by TestPyMongoCRUD. The only address supplied to Python is the adapter."""
import datetime
import sys
import unittest
from uuid import uuid4

import bson
import pymongo
from bson import Binary, Decimal128, Int64, ObjectId, SON, Timestamp
from pymongo import (
    DeleteMany, DeleteOne, InsertOne, MongoClient, ReplaceOne, ReturnDocument,
    UpdateMany, UpdateOne, monitoring,
)
from pymongo.collation import Collation
from pymongo.cursor import CursorType
from pymongo.errors import (
    BulkWriteError, CursorNotFound, DuplicateKeyError, OperationFailure, WriteError,
)
from pymongo.read_concern import ReadConcern
from pymongo.write_concern import WriteConcern

SDK = pymongo.version_tuple[:2]


class Commands(monitoring.CommandListener):
    def __init__(self):
        self.names = []

    def started(self, event):
        self.names.append(event.command_name.lower())

    def succeeded(self, event):
        pass

    def failed(self, event):
        pass


class CRUD(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.commands = Commands()
        cls.client = MongoClient(
            "mongodb://" + ADDRESS, event_listeners=[cls.commands], maxPoolSize=1,
            serverSelectionTimeoutMS=5000, connectTimeoutMS=5000, socketTimeoutMS=5000,
        )
        cls.addClassCleanup(cls.client.close)
        version = cls.client.server_info()["version"]
        print("Python %s / PyMongo %s / MongoDB %s" %
              (sys.version.split()[0], pymongo.version, version), flush=True)
        if not version.startswith("8.0."):
            raise AssertionError("expected a MongoDB 8.0 upstream")
        cls.db = cls.client["crud_" + uuid4().hex]

    def setUp(self):
        self.commands.names.clear()
        self.c = self.db[self._testMethodName]

    def tearDown(self):
        self.assertNotIn("aggregate", self.commands.names)
        self.assertTrue(self.commands.names, "no client command observed")

    def seed(self, *docs):
        # Keep reads, updates and deletes testable even if insert batches fail.
        for doc in docs:
            self.c.find_one_and_replace({"_id": doc["_id"]}, doc, upsert=True)

    def rows(self):
        return list(self.c.find().sort("_id"))

    def test_discovery(self):
        hello = self.client.admin.command("ismaster")
        self.assertTrue(hello["ismaster"])
        self.assertEqual(hello["me"], ADDRESS)
        self.assertEqual(hello["hosts"], [ADDRESS])
        self.assertEqual(self.client.admin.command("ping")["ok"], 1)

    def test_insert_one_bson(self):
        doc = {
            "text": "测试🌏", "nil": None, "ok": True, "num": 1.25, "long": Int64(2**52),
            "decimal": Decimal128("123.4500"), "oid": ObjectId(), "bin": Binary(b"\x00\xff", 128),
            "when": datetime.datetime(2024, 1, 2, 3, 4, 5, 678000), "ts": Timestamp(100, 2),
            "values": [1, {"a": ["str", None]}, False],
            "ordered": SON([("z", 1), ("b", 2), ("a", 3)]),
        }
        result = self.c.insert_one(doc)
        self.assertTrue(result.acknowledged)
        self.assertIsInstance(result.inserted_id, ObjectId)
        self.assertEqual(result.inserted_id, doc["_id"])
        got = self.c.find_one(result.inserted_id)
        self.assertEqual(got, doc)
        self.assertEqual(list(got["ordered"]), ["z", "b", "a"])
        self.assertIsInstance(got["long"], Int64)
        self.assertIsNone(self.c.find_one(ObjectId()))

    def test_insert_many_large_frames(self):
        docs = [{"_id": i, "data": bytes([i]) * 65536} for i in range(6)]
        self.assertEqual(self.c.insert_many(docs).inserted_ids, list(range(6)))
        self.assertEqual(self.rows(), docs)

    def test_insert_many_exceeds_one_bson_document(self):
        # Individual documents fit in BSON, but this batch cannot fit inline.
        value = b"x" * (2 << 20)
        result = self.c.insert_many([{"_id": i, "v": value} for i in range(9)])
        self.assertEqual(result.inserted_ids, list(range(9)))
        self.assertEqual(sorted(self.c.distinct("_id", {"v": value})), list(range(9)))

    def test_namespaces(self):
        a = self.db["nested.items"]
        b = self.client[self.db.name + "_other"]["nested.items"]
        for c, value in [(a, 1), (b, 2)]:
            c.insert_one({"_id": 1, "v": value})
        self.assertEqual(a.find_one(1)["v"], 1)
        self.assertEqual(b.find_one(1)["v"], 2)

    def test_duplicate_key_and_recovery(self):
        self.seed({"_id": 1})
        with self.assertRaises(DuplicateKeyError) as caught:
            self.c.insert_one({"_id": 1, "bad": True})
        self.assertEqual(caught.exception.code, 11000)
        self.c.insert_one({"_id": 2})
        self.assertEqual(self.rows(), [{"_id": 1}, {"_id": 2}])

    def test_insert_many_partial_errors(self):
        for ordered in (True, False):
            with self.subTest(ordered=ordered):
                c = self.db["partial_" + str(ordered)]
                with self.assertRaises(BulkWriteError) as caught:
                    c.insert_many([{"_id": i} for i in (1, 1, 2, 2, 3)], ordered=ordered)
                details = caught.exception.details
                expected = [1] if ordered else [1, 2, 3]
                self.assertEqual(details["nInserted"], len(expected))
                self.assertEqual([(e["index"], e["code"]) for e in details["writeErrors"]],
                                 [(1, 11000)] if ordered else [(1, 11000), (3, 11000)])
                self.assertEqual(sorted(c.distinct("_id")), expected)

    def test_find_filter_projection(self):
        self.seed({"_id": 1, "user": {"city": "北京"}, "tags": ["red", "blue", "pink"],
                   "items": [{"qty": 3}, {"qty": 6}], "note": None},
                  {"_id": 2, "user": {"city": "上海"}, "tags": ["red"]})
        query = {"$and": [{"user.city": {"$in": ["北京", "南京"]}},
                          {"tags": {"$all": ["red", "blue"]}},
                          {"items": {"$elemMatch": {"qty": {"$gt": 4, "$lte": 6}}}},
                          {"note": {"$exists": True}}]}
        self.assertEqual(self.c.find_one(query, {"_id": 0, "user.city": 1, "tags": {"$slice": -1}}),
                         {"user": {"city": "北京"}, "tags": ["pink"]})
        self.assertEqual(self.c.find_one({"$or": [{"user.city": {"$regex": "^上"}}, {"_id": 8}]},
                                         {"tags": 0}), {"_id": 2, "user": {"city": "上海"}})

    def test_find_sort_skip_limit_and_options(self):
        self.seed(*[{"_id": i, "rank": i % 2} for i in range(7)])
        # A non-alphabetic sort key order is significant.
        cursor = (self.c.find({"_id": {"$nin": [6]}}, {"_id": 1})
                  .sort([("rank", 1), ("_id", -1)]).skip(1).limit(3)
                  .hint([("_id", 1)]).max_time_ms(3000).comment("page"))
        self.assertEqual([d["_id"] for d in cursor], [2, 0, 5])
        self.assertEqual(len(list(self.c.find().limit(-2))), 2)
        self.assertIn("queryPlanner", self.c.find({"_id": 1}).explain())

    def test_get_more_and_close(self):
        self.seed(*[{"_id": i} for i in range(7)])
        cursor = self.c.find().sort("_id").batch_size(2)
        self.assertEqual([d["_id"] for d in cursor], list(range(7)))
        self.assertGreaterEqual(self.commands.names.count("getmore"), 3)
        with self.c.find().sort("_id").batch_size(2) as cursor:
            self.assertEqual(next(cursor), {"_id": 0})
            self.assertTrue(cursor.cursor_id)
        self.assertIn("killcursors", self.commands.names)

    def test_find_raw_batches(self):
        self.seed(*[{"_id": i, "v": 1} for i in range(5)])
        cursor = self.c.find_raw_batches({"v": 1}, {"_id": 1}, sort=[("_id", -1)],
                                         skip=1, batch_size=2)
        batches = [bson.decode_all(b) for b in cursor]
        self.assertEqual(cursor.cursor_id, 0)
        # PyMongo 3.x exposes the final empty OP_REPLY on an exact batch boundary.
        if SDK < (4, 0) and batches and batches[-1] == []:
            batches.pop()
        self.assertEqual(batches, [[{"_id": 3}, {"_id": 2}], [{"_id": 1}, {"_id": 0}]])

    def test_raw_query_error(self):
        with self.assertRaises(OperationFailure) as caught:
            list(self.c.find_raw_batches({"v": {"$badOperator": 1}}))
        self.assertEqual(caught.exception.code, 2)

    def test_cursor_not_found(self):
        self.seed(*[{"_id": i} for i in range(3)])
        with self.c.find().sort("_id").batch_size(2) as cursor:
            self.assertEqual(next(cursor), {"_id": 0})
            self.assertEqual(next(cursor), {"_id": 1})
            cursor_id = cursor.cursor_id
            reply = self.db.command("killCursors", self.c.name, cursors=[cursor_id])
            self.assertEqual(reply["cursorsKilled"], [cursor_id])
            with self.assertRaises(CursorNotFound) as caught:
                next(cursor)
            self.assertEqual(caught.exception.code, 43)

    def test_exhaust_cursor(self):
        self.seed(*[{"_id": i} for i in range(5)])
        cursor = self.c.find(cursor_type=CursorType.EXHAUST, batch_size=2).sort("_id")
        self.assertEqual([d["_id"] for d in cursor], list(range(5)))

    def test_count_and_distinct(self):
        self.seed({"_id": 1, "v": "a"}, {"_id": 2, "v": "b"}, {"_id": 3, "v": "a"})
        self.assertEqual(self.c.distinct("v", {"_id": {"$ne": 2}}), ["a"])
        # count_documents uses an aggregation pipeline.
        self.assertEqual(self.db.command("count", self.c.name, query={"v": "a"})["n"], 2)

    def test_bad_filter_and_recovery(self):
        with self.assertRaises(OperationFailure) as caught:
            self.c.find_one({"v": {"$badOperator": 1}})
        self.assertEqual(caught.exception.code, 2)
        self.assertIsNone(self.c.find_one({}))

    def test_update_one_and_noop(self):
        self.seed({"_id": 1, "qty": 5, "old": "x", "obsolete": True})
        result = self.c.update_one({"qty": {"$gte": 4}}, {
            "$inc": {"qty": 3}, "$rename": {"old": "new"}, "$unset": {"obsolete": ""},
            "$set": {"nested.done": True},
        })
        self.assertEqual((result.matched_count, result.modified_count), (1, 1))
        self.assertEqual(self.c.find_one(), {"_id": 1, "qty": 8, "new": "x", "nested": {"done": True}})
        for key, matched in [(1, 1), (2, 0)]:
            result = self.c.update_one({"_id": key}, {"$set": {"qty": 8}})
            self.assertEqual((result.matched_count, result.modified_count), (matched, 0))

    def test_update_many_collation_and_upsert(self):
        self.seed({"_id": 1, "v": "foo"}, {"_id": 2, "v": "FOO"}, {"_id": 3, "v": "bar"})
        result = self.c.update_many({"v": "foo"}, {"$set": {"matched": True}},
                                    collation=Collation("en", strength=2))
        self.assertEqual((result.matched_count, result.modified_count), (2, 2))
        self.assertEqual(sorted(self.c.distinct("_id", {"matched": True})), [1, 2])
        result = self.c.update_many({"_id": 4}, {"$inc": {"visits": 1}}, upsert=True)
        self.assertEqual(result.upserted_id, 4)
        self.assertEqual(self.c.find_one(4)["visits"], 1)

    def test_update_one_upsert(self):
        query = {"sku": "book"}
        result = self.c.update_one(query, {"$inc": {"qty": 1}, "$setOnInsert": {"new": 1}}, upsert=True)
        self.assertIsInstance(result.upserted_id, ObjectId)
        self.assertEqual((result.matched_count, result.modified_count), (0, 0))
        again = self.c.update_one(query, {"$inc": {"qty": 1}, "$setOnInsert": {"new": 2}}, upsert=True)
        self.assertIsNone(again.upserted_id)
        self.assertEqual(self.rows(), [{"_id": result.upserted_id, "sku": "book", "qty": 2, "new": 1}])

    def test_update_arrays(self):
        self.seed({"_id": 1, "a": [1, 2, 3], "b": [{"n": 2}, {"n": 4}]})
        self.c.update_one({"b.n": 2}, {"$inc": {"b.$.n": 1}, "$addToSet": {"a": 2}})
        self.c.update_one({}, {"$set": {"b.$[elem].ok": True}, "$pull": {"a": 1}},
                          array_filters=[{"elem.n": {"$gte": 4}}])
        self.c.update_one({}, {"$push": {"a": {"$each": [4, 5]}}})
        self.assertEqual(self.c.find_one(), {"_id": 1, "a": [2, 3, 4, 5], "b": [{"n": 3}, {"n": 4, "ok": True}]})

    def test_update_conflicting_paths(self):
        self.seed({"_id": 1, "n": 1})
        with self.assertRaises(WriteError) as caught:
            self.c.update_one({}, {"$inc": {"n": 1}, "$set": {"n": 3}})
        self.assertEqual(caught.exception.code, 40)
        self.assertEqual(self.c.find_one(1)["n"], 1)

    def test_immutable_id(self):
        self.seed({"_id": 1})
        with self.assertRaises(WriteError) as caught:
            self.c.update_one({"_id": 1}, {"$set": {"_id": 2}})
        self.assertEqual(caught.exception.code, 66)
        self.assertEqual(self.rows(), [{"_id": 1}])

    def test_replace_one(self):
        self.seed({"_id": 1, "old": True})
        result = self.c.replace_one({"old": True}, {"v": 1})
        self.assertEqual((result.matched_count, result.modified_count), (1, 1))
        result = self.c.replace_one({"_id": 2}, {"v": 2}, upsert=True)
        self.assertEqual(result.upserted_id, 2)
        self.assertEqual(self.rows(), [{"_id": 1, "v": 1}, {"_id": 2, "v": 2}])

    def test_find_one_and_update(self):
        self.seed({"_id": 1, "v": 1}, {"_id": 2, "v": 2})
        old = self.c.find_one_and_update({}, {"$inc": {"v": 1}}, sort=[("v", -1)], projection={"v": 0})
        self.assertEqual(old, {"_id": 2})
        self.assertEqual(self.c.find_one(2)["v"], 3)
        result = self.c.find_one_and_update({"_id": 3}, {"$inc": {"v": 1}}, upsert=True,
                                            return_document=ReturnDocument.AFTER)
        self.assertEqual(result, {"_id": 3, "v": 1})

    def test_find_one_and_replace_delete(self):
        self.seed({"_id": 1, "old": True}, {"_id": 2, "old": True})
        self.assertEqual(self.c.find_one_and_replace({"_id": 1}, {"v": 1}), {"_id": 1, "old": True})
        self.assertEqual(self.c.find_one_and_delete({}, sort=[("_id", 1)]), {"_id": 1, "v": 1})
        self.assertIsNone(self.c.find_one_and_delete({"_id": 42}))
        self.assertEqual(self.rows(), [{"_id": 2, "old": True}])

    def test_delete_one_and_many(self):
        self.seed(*[{"_id": i} for i in range(5)])
        self.assertEqual(self.c.delete_one({"_id": 0}).deleted_count, 1)
        self.assertEqual(self.c.delete_one({"_id": 0}).deleted_count, 0)
        self.assertEqual(self.c.delete_many({"_id": {"$gte": 3}}).deleted_count, 2)
        self.assertEqual(self.rows(), [{"_id": 1}, {"_id": 2}])
        self.assertEqual(self.c.delete_many({}).deleted_count, 2)
        self.assertEqual(self.c.delete_many({}).deleted_count, 0)
        self.assertEqual(self.rows(), [])

    def test_ordered_mixed_bulk(self):
        result = self.c.bulk_write([
            InsertOne({"_id": 1}), InsertOne({"_id": 2}), InsertOne({"_id": 3}),
            UpdateOne({"_id": 1}, {"$set": {"first": True}}),
            ReplaceOne({"_id": 2}, {"replaced": True}),
            UpdateMany({}, {"$inc": {"v": 1}}),
            UpdateOne({"_id": 4}, {"$set": {"v": 2}}, upsert=True),
            DeleteOne({"_id": 3}), DeleteMany({"v": 2}),
        ])
        self.assertEqual((result.inserted_count, result.matched_count, result.modified_count,
                          result.deleted_count, result.upserted_ids), (3, 5, 5, 2, {6: 4}))
        self.assertEqual(self.rows(), [{"_id": 1, "first": True, "v": 1},
                                       {"_id": 2, "replaced": True, "v": 1}])

    def test_unordered_mixed_bulk_errors(self):
        self.seed({"_id": 1}, {"_id": 2}, {"_id": 3})
        with self.assertRaises(BulkWriteError) as caught:
            self.c.bulk_write([
                UpdateOne({"_id": 1}, {"$set": {"ok": True}}),
                InsertOne({"_id": 2}), DeleteOne({"_id": 3}), InsertOne({"_id": 4}),
            ], ordered=False)
        details = caught.exception.details
        self.assertEqual((details["nInserted"], details["nModified"], details["nRemoved"]), (1, 1, 1))
        self.assertEqual([(e["index"], e["code"]) for e in details["writeErrors"]], [(1, 11000)])
        self.assertEqual(self.rows(), [{"_id": 1, "ok": True}, {"_id": 2}, {"_id": 4}])

    def test_unacknowledged_insert(self):
        c = self.c.with_options(write_concern=WriteConcern(w=0))
        self.assertFalse(c.insert_one({"_id": 1}).acknowledged)
        self.assertFalse(c.insert_many([{"_id": 2}, {"_id": 3}], ordered=False).acknowledged)
        # The next request on the same socket must see the write, not a stray reply.
        self.assertEqual(self.rows(), [{"_id": 1}, {"_id": 2}, {"_id": 3}])

    def test_unacknowledged_update(self):
        self.seed({"_id": 1}, {"_id": 2})
        c = self.c.with_options(write_concern=WriteConcern(w=0))
        self.assertFalse(c.update_one({"_id": 3}, {"$set": {"n": 1}}, upsert=True).acknowledged)
        self.assertFalse(c.update_many({}, {"$inc": {"n": 1}}).acknowledged)
        self.assertEqual(self.rows(), [{"_id": 1, "n": 1}, {"_id": 2, "n": 1}, {"_id": 3, "n": 2}])

    def test_unacknowledged_delete(self):
        self.seed({"_id": 1}, {"_id": 2}, {"_id": 3})
        c = self.c.with_options(write_concern=WriteConcern(w=0))
        self.assertFalse(c.delete_one({}).acknowledged)
        self.assertEqual(len(self.rows()), 2)
        self.assertFalse(c.delete_many({}).acknowledged)
        self.assertEqual(self.rows(), [])

    def test_unacknowledged_ordered_bulk(self):
        self.seed({"_id": 1, "v": 0})
        c = self.c.with_options(write_concern=WriteConcern(w=0))
        result = c.bulk_write([
            InsertOne({"_id": 2}), InsertOne({"_id": 1}),
            UpdateOne({"_id": 1}, {"$inc": {"v": 1}}),
        ])
        self.assertFalse(result.acknowledged)
        self.assertEqual(self.rows(), [{"_id": 1, "v": 0}, {"_id": 2}])

    def test_unacknowledged_ordered_bulk_success(self):
        c = self.c.with_options(write_concern=WriteConcern(w=0))
        result = c.bulk_write([
            InsertOne({"_id": 1}), UpdateOne({"_id": 1}, {"$inc": {"v": 1}}),
        ])
        self.assertFalse(result.acknowledged)
        self.assertEqual(self.rows(), [{"_id": 1, "v": 1}])

    def test_invalid_write_concern(self):
        # Standalone MongoDB 8.0 rejects this command before inserting.
        c = self.c.with_options(write_concern=WriteConcern(w=2, wtimeout=1000))
        with self.assertRaises(OperationFailure) as caught:
            c.insert_one({"_id": 1})
        self.assertEqual(caught.exception.code, 2)
        self.assertIsNone(self.c.find_one(1))

    def test_session_and_concerns(self):
        c = self.c.with_options(read_concern=ReadConcern("local"), write_concern=WriteConcern(w=1, j=True))
        with self.client.start_session(causal_consistency=False) as session:
            c.insert_one({"_id": 1}, session=session)
            self.assertEqual(c.find_one(1, session=session), {"_id": 1})

    if SDK < (4, 0):
        def test_legacy_helpers(self):
            self.assertEqual(self.c.insert({"_id": 1, "v": 1}), 1)
            self.c.save({"_id": 2, "v": 2})
            self.assertEqual(self.c.update({}, {"$inc": {"v": 1}}, multi=True)["n"], 2)
            self.assertEqual(self.c.count({"v": 2}), 1)
            self.assertEqual(self.c.find_and_modify(query={"_id": 1}, remove=True)["v"], 2)
            self.assertEqual(self.c.remove({"_id": 2})["n"], 1)
            self.assertEqual(self.rows(), [])

    if SDK >= (3, 11):
        def test_write_hints(self):
            self.seed({"_id": 1})
            self.assertEqual(self.c.update_one({"_id": 1}, {"$set": {"v": 1}}, hint="_id_").modified_count, 1)
            self.assertEqual(self.c.find_one_and_update({"_id": 1}, {"$inc": {"v": 1}}, hint="_id_")["v"], 1)
            self.assertEqual(self.c.delete_one({"_id": 1}, hint="_id_").deleted_count, 1)

    if SDK >= (4, 1):
        def test_let_and_comment(self):
            self.seed({"_id": 1}, {"_id": 2})
            result = self.c.update_many({"$expr": {"$eq": ["$_id", "$$key"]}}, {"$set": {"v": 1}},
                                        let={"key": 2}, comment="update")
            self.assertEqual(result.modified_count, 1)
            self.assertEqual(self.c.delete_many({"v": 1}, comment="delete").deleted_count, 1)
            self.assertEqual(self.rows(), [{"_id": 1}])

    if SDK >= (4, 9):
        def test_client_bulk_write(self):
            other = self.db["other"]
            a, b = self.c.full_name, other.full_name
            result = self.client.bulk_write([
                InsertOne({"_id": 1}, namespace=a), InsertOne({"_id": 2}, namespace=b),
                UpdateOne({"_id": 1}, {"$inc": {"v": 1}}, namespace=a),
                DeleteOne({"_id": 2}, namespace=b),
            ], verbose_results=True)
            self.assertEqual((result.inserted_count, result.modified_count, result.deleted_count), (2, 1, 1))
            self.assertEqual(result.update_results[2].matched_count, 1)
            self.assertEqual(self.rows(), [{"_id": 1, "v": 1}])
            self.assertIsNone(other.find_one())
            self.assertIn("bulkwrite", self.commands.names)

        def test_client_bulk_write_partial(self):
            from pymongo.errors import ClientBulkWriteException

            namespace = self.c.full_name
            with self.assertRaises(ClientBulkWriteException) as caught:
                self.client.bulk_write([
                    InsertOne({"_id": i}, namespace=namespace) for i in (1, 1, 2)
                ], ordered=False)
            error = caught.exception
            self.assertIsNone(error.error)
            self.assertEqual([(e["idx"], e["code"]) for e in error.write_errors], [(1, 11000)])
            self.assertEqual(error.partial_result.inserted_count, 2)
            self.assertEqual(self.rows(), [{"_id": 1}, {"_id": 2}])

    if SDK >= (4, 11):
        def test_sorted_update_and_replace(self):
            self.seed({"_id": 1}, {"_id": 2})
            self.c.update_one({}, {"$set": {"last": True}}, sort={"_id": -1})
            self.c.replace_one({}, {"first": True}, sort={"_id": 1})
            self.assertEqual(self.rows(), [{"_id": 1, "first": True}, {"_id": 2, "last": True}])


if __name__ == "__main__":
    ADDRESS, expected = sys.argv[1:]
    if expected != "latest" and expected != pymongo.version:
        raise RuntimeError("expected PyMongo %s, got %s" % (expected, pymongo.version))
    unittest.main(argv=[sys.argv[0]], verbosity=2)
