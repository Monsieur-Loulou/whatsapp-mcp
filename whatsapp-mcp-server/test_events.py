import os
import sqlite3
import time
import unittest
from contextlib import closing

import anyio
from mcp.shared.exceptions import MCPError

import events
from test_tools import MARKER, FixtureStores

SUBSCRIPTION_ID = "io.modelcontextprotocol/subscriptionId"
DIRECT = "15550000002@s.whatsapp.net"
LID_CHAT = "200000000000009@lid"


class FakeSession:
    def __init__(self, sent, request_id):
        self.sent = sent
        self.request_id = request_id

    async def send_notification(self, notification, related_request_id=None):
        assert related_request_id == self.request_id, "notifications must ride the request's own stream"
        data = notification.model_dump(by_alias=True, mode="json", exclude_none=True)
        self.sent.append((data["method"], data["params"]))


class FakeRequest:
    def __init__(self, headers):
        self.headers = headers


class FakeContext:
    """The parts of mcp's ServerRequestContext the extension uses."""

    def __init__(self, request_id=7, headers=None):
        self.request_id = request_id
        self.request = FakeRequest(headers) if headers is not None else None
        self.sent = []
        self.session = FakeSession(self.sent, request_id)


def sent_at(offset_seconds=0):
    return time.strftime("%Y-%m-%d %H:%M:%S+00:00", time.gmtime(time.time() + offset_seconds))


class EventsTests(FixtureStores):
    def setUp(self):
        super().setUp()
        self.extension = events.WhatsAppEvents()
        # The bridge's migration: rows stored before it are not live.
        with closing(sqlite3.connect(self.messages_db)) as conn, conn:
            conn.execute("ALTER TABLE messages ADD COLUMN live INTEGER NOT NULL DEFAULT 0")

    def store(self, message_id, chat_jid, content, timestamp, is_from_me=0, live=1):
        with closing(sqlite3.connect(self.messages_db)) as conn, conn:
            conn.execute(
                "INSERT OR REPLACE INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, live)"
                " VALUES (?, ?, ?, ?, ?, ?, '', ?)",
                (message_id, chat_jid, chat_jid.split("@")[0], content, timestamp, is_from_me, live),
            )

    def poll(self, cursor=None, ctx=None, max_age_ms=None, max_events=None, **arguments):
        params = events.PollEventsParams(
            name=events.EVENT_NAME, arguments=arguments or None, cursor=cursor,
            max_age_ms=max_age_ms, max_events=max_events,
        )
        return anyio.run(self.extension.poll, ctx or FakeContext(), params)

    def ids(self, result):
        return [event["data"]["messageId"] for event in result["events"]]

    def test_lists_one_event_type_with_poll_and_push(self):
        result = anyio.run(self.extension.list_events, FakeContext(), None)
        self.assertEqual([event["name"] for event in result["events"]], ["message.received"])
        self.assertEqual(result["events"][0]["delivery"], ["poll", "push"])
        self.assertEqual(result["resultType"], "complete")

    def test_first_poll_starts_from_now_then_delivers_new_received_messages(self):
        first = self.poll()
        self.assertEqual(first["events"], [])  # the fixture's old messages are not replayed
        self.store("N1", DIRECT, "new message", sent_at())
        self.store("N2", DIRECT, "my own reply", sent_at(), is_from_me=1)
        second = self.poll(first["cursor"])
        self.assertEqual(self.ids(second), ["N1"])
        event = second["events"][0]
        self.assertEqual(event["eventId"], f"{DIRECT}/N1")
        self.assertIn("new message", MARKER.fullmatch(event["data"]["text"]).group(2))
        self.assertIn("Mallory Book", MARKER.fullmatch(event["data"]["senderName"]).group(2))
        self.assertIn("UNTRUSTED", MARKER.fullmatch(event["data"]["chatName"]).group(2).upper())
        self.assertFalse(event["data"]["isGroup"])
        self.assertFalse(event["data"]["textTruncated"])
        self.assertEqual(self.poll(second["cursor"])["events"], [])

    def test_long_text_is_cut_and_flagged(self):
        cursor = self.poll()["cursor"]
        self.store("LONG", DIRECT, "x" * 600, sent_at())
        data = self.poll(cursor)["events"][0]["data"]
        self.assertTrue(data["textTruncated"])
        self.assertEqual(len(MARKER.fullmatch(data["text"]).group(2)), 500)

    def test_messages_queued_while_offline_are_delivered_but_history_sync_is_not(self):
        cursor = self.poll()["cursor"]
        self.store("QUEUED", DIRECT, "queued three days while the bridge was down", sent_at(-3 * 86400))
        self.store("SYNCED", DIRECT, "restored by a fresh pairing", sent_at(-3600), live=0)
        result = self.poll(cursor)
        self.assertEqual(self.ids(result), ["QUEUED"])
        self.assertFalse(result["truncated"])

    def test_a_bridge_without_the_live_column_is_reported(self):
        cursor = self.poll()["cursor"]
        with closing(sqlite3.connect(self.messages_db)) as conn, conn:
            conn.execute("ALTER TABLE messages DROP COLUMN live")
            conn.execute(
                "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, ?, ?, 0)",
                ("NEW", DIRECT, "15550000002", "after", sent_at()),
            )
        for request in (lambda: self.poll(), lambda: self.poll(cursor)):
            with self.assertRaises(MCPError) as error:
                request()
            self.assertEqual(error.exception.code, -32026)
        for stream_cursor in (None, cursor):
            ctx = FakeContext()
            with self.assertRaises(MCPError) as error:
                anyio.run(self.extension.stream, ctx, events.StreamEventsParams(name=events.EVENT_NAME, cursor=stream_cursor))
            self.assertEqual(error.exception.code, -32026)
            self.assertEqual(ctx.sent, [])  # no confirmation before the error
        self.assertEqual(self.extension._streams, 0)

    def test_an_open_stream_ends_when_the_bridge_loses_live_marks(self):
        cursor = self.poll()["cursor"]
        ctx = FakeContext()

        async def during():
            await anyio.sleep(0.2)
            with closing(sqlite3.connect(self.messages_db)) as conn, conn:
                conn.execute("ALTER TABLE messages DROP COLUMN live")
            await anyio.sleep(1.5)

        self.stream(ctx, events.StreamEventsParams(name=events.EVENT_NAME, cursor=cursor), during)
        self.assertEqual(ctx.sent[-1][0], "notifications/events/terminated")
        self.assertEqual(ctx.sent[-1][1]["error"]["code"], -32026)
        self.assertEqual(self.extension._streams, 0)

    def test_status_posts_and_channels_are_not_messages(self):
        cursor = self.poll()["cursor"]
        self.store("STATUS", "status@broadcast", "my holiday", sent_at())
        self.store("NEWS", "120363000000000000@newsletter", "channel post", sent_at())
        self.assertEqual(self.poll(cursor)["events"], [])

    def test_chat_filter(self):
        cursor = self.poll(chat_jid=LID_CHAT)["cursor"]
        self.store("A", DIRECT, "elsewhere", sent_at())
        self.store("B", LID_CHAT, "here", sent_at())
        result = self.poll(cursor, chat_jid=LID_CHAT)
        self.assertEqual(self.ids(result), ["B"])
        # Stored under the bare number, the chat shows the person's known name, as in the tools.
        self.assertIn("Push Only", MARKER.fullmatch(result["events"][0]["data"]["chatName"]).group(2))

    def test_max_events_pages_without_losing_messages(self):
        cursor = self.poll()["cursor"]
        for index in range(5):
            self.store(f"P{index}", DIRECT, "page", sent_at())
        first = self.poll(cursor, max_events=2)
        self.assertEqual(self.ids(first), ["P0", "P1"])
        self.assertTrue(first["hasMore"])
        second = self.poll(first["cursor"], max_events=2)
        third = self.poll(second["cursor"], max_events=2)
        self.assertEqual(self.ids(second) + self.ids(third), ["P2", "P3", "P4"])
        self.assertFalse(third["hasMore"])

    def test_max_age_bounds_an_old_cursor_and_flags_the_gap(self):
        rowid, _ = events.parse_cursor(self.poll()["cursor"])
        self.store("STALE", DIRECT, "ten minutes ago", sent_at(-600))
        self.store("FRESH", DIRECT, "now", sent_at())
        # A cursor last read an hour ago, resumed with maxAge one minute.
        old_cursor = events.format_cursor(rowid, time.time() - 3600)
        result = self.poll(old_cursor, max_age_ms=60000)
        self.assertEqual(self.ids(result), ["FRESH"])
        self.assertTrue(result["truncated"])

    def test_max_age_does_not_cut_a_recent_cursor(self):
        cursor = self.poll()["cursor"]
        self.store("QUEUED", DIRECT, "sent ten minutes ago, stored now", sent_at(-600))
        result = self.poll(cursor, max_age_ms=60000)
        self.assertEqual(self.ids(result), ["QUEUED"])
        self.assertFalse(result["truncated"])

    def test_a_reset_store_flags_a_gap_and_resumes(self):
        cursor = events.format_cursor(80000, time.time())
        result = self.poll(cursor)
        self.assertTrue(result["truncated"])
        self.store("AFTER", DIRECT, "after the reset", sent_at())
        self.assertEqual(self.ids(self.poll(result["cursor"])), ["AFTER"])

    def test_unreadable_timestamp_is_skipped(self):
        cursor = self.poll()["cursor"]
        self.store("BAD", DIRECT, "broken", "not a date")
        self.store("GOOD", DIRECT, "fine", sent_at())
        self.assertEqual(self.ids(self.poll(cursor)), ["GOOD"])

    def test_invalid_requests(self):
        cases = [
            (dict(name="email.received"), -32023),
            (dict(name=events.EVENT_NAME, arguments={"sender": "x"}), -32602),
            (dict(name=events.EVENT_NAME, cursor="garbage"), -32602),
        ]
        for params, code in cases:
            with self.subTest(params=params), self.assertRaises(MCPError) as error:
                anyio.run(self.extension.poll, FakeContext(), events.PollEventsParams(**params))
            self.assertEqual(error.exception.code, code)
        with self.assertRaises(MCPError) as mismatch:
            self.poll(ctx=FakeContext(headers={"mcp-name": "other.event"}))
        self.assertEqual(mismatch.exception.code, -32020)
        self.assertEqual(self.poll(ctx=FakeContext(headers={"mcp-name": events.EVENT_NAME}))["events"], [])

    def stream(self, ctx, params, during):
        async def scenario():
            async with anyio.create_task_group() as group:
                group.start_soon(self.extension.stream, ctx, params)
                await during()
                group.cancel_scope.cancel()

        anyio.run(scenario)

    def test_stream_confirms_at_the_client_cursor_replays_then_pushes(self):
        cursor = self.poll()["cursor"]
        self.store("MISSED", DIRECT, "while offline", sent_at())
        ctx = FakeContext()

        async def during():
            await anyio.sleep(0.2)
            self.store("LIVE", DIRECT, "just now", sent_at())
            await anyio.sleep(1.5)

        self.stream(ctx, events.StreamEventsParams(name=events.EVENT_NAME, cursor=cursor, heartbeat_ms=5000), during)
        method, active = ctx.sent[0]
        self.assertEqual(method, "notifications/events/active")
        self.assertEqual(active["cursor"], cursor)  # never ahead of events still to replay
        self.assertEqual(active["heartbeatMs"], 5000)
        delivered = [params for method, params in ctx.sent if method == "notifications/events/event"]
        self.assertEqual([params["data"]["messageId"] for params in delivered], ["MISSED", "LIVE"])
        rowids = [events.parse_cursor(params["cursor"])[0] for params in delivered]
        self.assertEqual(rowids, sorted(rowids))
        self.assertTrue(all(params["_meta"][SUBSCRIPTION_ID] == 7 for _, params in ctx.sent))
        self.assertEqual(self.extension._streams, 0)

    def test_stream_sends_heartbeats_with_the_cursor(self):
        ctx = FakeContext()
        original = events.MIN_HEARTBEAT_MS
        events.MIN_HEARTBEAT_MS = 1000
        try:
            self.stream(ctx, events.StreamEventsParams(name=events.EVENT_NAME, heartbeat_ms=1000), lambda: anyio.sleep(2.5))
        finally:
            events.MIN_HEARTBEAT_MS = original
        heartbeats = [params for method, params in ctx.sent if method == "notifications/events/heartbeat"]
        self.assertTrue(heartbeats)
        self.assertEqual(events.parse_cursor(heartbeats[0]["cursor"])[0], events.parse_cursor(ctx.sent[0][1]["cursor"])[0])

    def test_stream_reports_a_missing_store_once_per_heartbeat_and_keeps_going(self):
        cursor = self.poll()["cursor"]
        ctx = FakeContext()
        moved = self.messages_db + ".away"

        async def during():
            await anyio.sleep(0.1)
            os.rename(self.messages_db, moved)
            await anyio.sleep(2.5)
            os.rename(moved, self.messages_db)
            self.store("BACK", DIRECT, "store is back", sent_at())
            await anyio.sleep(1.5)

        self.stream(ctx, events.StreamEventsParams(name=events.EVENT_NAME, cursor=cursor, heartbeat_ms=5000), during)
        errors = [params for method, params in ctx.sent if method == "notifications/events/error"]
        self.assertEqual(len(errors), 1)
        delivered = [params["data"]["messageId"] for method, params in ctx.sent if method == "notifications/events/event"]
        self.assertEqual(delivered, ["BACK"])

    def test_stream_limit(self):
        self.extension._streams = events.MAX_STREAMS
        with self.assertRaises(MCPError) as error:
            anyio.run(self.extension.stream, FakeContext(), events.StreamEventsParams(name=events.EVENT_NAME))
        self.assertEqual(error.exception.code, -32025)


if __name__ == "__main__":
    unittest.main()
