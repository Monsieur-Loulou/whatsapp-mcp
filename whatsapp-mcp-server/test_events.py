import sqlite3
import time
import unittest
from contextlib import closing

import anyio
from mcp.shared.exceptions import MCPError

import events
from test_tools import MARKER, FixtureStores

SUBSCRIPTION_ID = "io.modelcontextprotocol/subscriptionId"


class FakeSession:
    def __init__(self, sent, request_id):
        self.sent = sent
        self.request_id = request_id

    async def send_notification(self, notification, related_request_id=None):
        assert related_request_id == self.request_id, "notifications must ride the request's own stream"
        data = notification.model_dump(by_alias=True, mode="json", exclude_none=True)
        self.sent.append((data["method"], data["params"]))


class FakeContext:
    """The parts of mcp's ServerRequestContext the extension uses."""

    def __init__(self, request_id=7):
        self.request_id = request_id
        self.sent = []
        self.session = FakeSession(self.sent, request_id)


def now_text(offset_seconds=0):
    return time.strftime("%Y-%m-%d %H:%M:%S+00:00", time.gmtime(time.time() + offset_seconds))


class EventsTests(FixtureStores):
    def setUp(self):
        super().setUp()
        self.extension = events.WhatsAppEvents()

    def store(self, message_id, chat_jid, content, timestamp, is_from_me=0):
        with closing(sqlite3.connect(self.messages_db)) as conn, conn:
            conn.execute(
                "INSERT OR REPLACE INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type)"
                " VALUES (?, ?, ?, ?, ?, ?, '')",
                (message_id, chat_jid, chat_jid.split("@")[0], content, timestamp, is_from_me),
            )

    def poll(self, cursor=None, **arguments):
        params = events.PollEventsParams(name=events.EVENT_NAME, arguments=arguments or None, cursor=cursor)
        return anyio.run(self.extension.poll, FakeContext(), params)

    def test_lists_one_event_type_with_poll_and_push(self):
        result = anyio.run(self.extension.list_events, FakeContext(), None)
        self.assertEqual([event["name"] for event in result["events"]], ["message.received"])
        self.assertEqual(result["events"][0]["delivery"], ["poll", "push"])
        self.assertEqual(result["resultType"], "complete")

    def test_first_poll_starts_from_now_then_delivers_new_received_messages(self):
        first = self.poll()
        self.assertEqual(first["events"], [])  # the fixture's old messages are not replayed
        self.store("N1", "15550000002@s.whatsapp.net", "new message", now_text())
        self.store("N2", "15550000002@s.whatsapp.net", "my own reply", now_text(), is_from_me=1)
        second = self.poll(first["cursor"])
        self.assertEqual([event["data"]["messageId"] for event in second["events"]], ["N1"])
        event = second["events"][0]
        self.assertEqual(event["eventId"], "15550000002@s.whatsapp.net/N1")
        self.assertIn("new message", MARKER.fullmatch(event["data"]["text"]).group(2))
        self.assertIn("Mallory Book", MARKER.fullmatch(event["data"]["senderName"]).group(2))
        self.assertFalse(event["data"]["isGroup"])
        self.assertEqual(self.poll(second["cursor"])["events"], [])

    def test_history_sync_of_old_messages_is_not_delivered(self):
        cursor = self.poll()["cursor"]
        self.store("OLD", "15550000002@s.whatsapp.net", "from last year", "2025-10-12 07:00:00+02:00")
        result = self.poll(cursor)
        self.assertEqual(result["events"], [])
        self.assertFalse(result["truncated"])

    def test_chat_filter(self):
        cursor = self.poll(chat_jid="200000000000009@lid")["cursor"]
        self.store("A", "15550000002@s.whatsapp.net", "elsewhere", now_text())
        self.store("B", "200000000000009@lid", "here", now_text())
        result = self.poll(cursor, chat_jid="200000000000009@lid")
        self.assertEqual([event["data"]["messageId"] for event in result["events"]], ["B"])

    def test_max_age_skips_older_backlog_and_flags_the_gap(self):
        cursor = self.poll()["cursor"]
        self.store("LATE", "15550000002@s.whatsapp.net", "ten minutes ago", now_text(-600))
        params = events.PollEventsParams(name=events.EVENT_NAME, cursor=cursor, max_age_ms=60000)
        rowid, start = events._parse_cursor(cursor)
        # Pretend the subscription began an hour ago, so the message falls after its start.
        params.cursor = events._format_cursor(rowid, start - 3600)
        result = anyio.run(self.extension.poll, FakeContext(), params)
        self.assertEqual(result["events"], [])
        self.assertTrue(result["truncated"])

    def test_invalid_requests(self):
        with self.assertRaises(MCPError) as unknown:
            anyio.run(self.extension.poll, FakeContext(), events.PollEventsParams(name="email.received"))
        self.assertEqual(unknown.exception.code, -32023)
        with self.assertRaises(MCPError) as bad_argument:
            self.poll(sender="x")
        self.assertEqual(bad_argument.exception.code, -32602)
        with self.assertRaises(MCPError) as bad_cursor:
            self.poll("garbage")
        self.assertEqual(bad_cursor.exception.code, -32602)

    def test_stream_confirms_replays_then_pushes_live_messages(self):
        cursor = self.poll()["cursor"]
        self.store("MISSED", "15550000002@s.whatsapp.net", "while offline", now_text())
        ctx = FakeContext()
        params = events.StreamEventsParams(name=events.EVENT_NAME, cursor=cursor, heartbeat_ms=5000)

        async def scenario():
            async with anyio.create_task_group() as group:
                group.start_soon(self.extension.stream, ctx, params)
                await anyio.sleep(0.2)
                self.store("LIVE", "15550000002@s.whatsapp.net", "just now", now_text())
                await anyio.sleep(1.5)
                group.cancel_scope.cancel()

        anyio.run(scenario)
        methods = [method for method, _ in ctx.sent]
        self.assertEqual(methods[0], "notifications/events/active")
        self.assertEqual(ctx.sent[0][1]["heartbeatMs"], 5000)
        delivered = [params["data"]["messageId"] for method, params in ctx.sent if method == "notifications/events/event"]
        self.assertEqual(delivered, ["MISSED", "LIVE"])
        self.assertTrue(all(params["_meta"][SUBSCRIPTION_ID] == 7 for _, params in ctx.sent))
        self.assertEqual(self.extension._streams, 0)

    def test_stream_sends_heartbeats_with_the_cursor(self):
        ctx = FakeContext()
        params = events.StreamEventsParams(name=events.EVENT_NAME)

        async def scenario():
            with anyio.move_on_after(1.5):
                await self.extension.stream(ctx, params)

        original = events.MIN_HEARTBEAT_MS
        events.MIN_HEARTBEAT_MS = 1000
        try:
            params.heartbeat_ms = 1000
            anyio.run(scenario)
        finally:
            events.MIN_HEARTBEAT_MS = original
        heartbeats = [params for method, params in ctx.sent if method == "notifications/events/heartbeat"]
        self.assertTrue(heartbeats)
        self.assertEqual(heartbeats[0]["cursor"], ctx.sent[0][1]["cursor"])


if __name__ == "__main__":
    unittest.main()
