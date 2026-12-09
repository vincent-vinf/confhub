import asyncio
import importlib.util
import json
import unittest
from types import SimpleNamespace
from unittest.mock import AsyncMock, patch

from confhub import Forbidden, Key, NATSOptions, Snapshot, TooLarge, Unauthorized, Unavailable
from confhub.nats import NATSTransport


@unittest.skipUnless(importlib.util.find_spec("nats"), "requires confhub-sdk[nats]")
class NativeRequestTest(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        with (
            patch("confhub.nats.ssl.SSLContext") as tls,
            patch("confhub.nats.ssl.PEM_cert_to_DER_cert", return_value=b"cert"),
            patch(
                "confhub.nats.Path.read_bytes",
                return_value=(b"-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----"),
            ),
        ):
            self.tls = tls.return_value
            self.options = NATSOptions("ca.pem", "cert.pem", "key.pem", "app")
            self.transport = NATSTransport(["tls://broker:4222"], self.options, 1)
        self.connection = SimpleNamespace(
            connect=AsyncMock(),
            request=AsyncMock(),
            close=AsyncMock(),
            is_closed=False,
            is_connected=True,
            last_error=None,
        )
        self.transport._factory = lambda: self.connection
        self.addAsyncCleanup(self.transport.close)
        self.key = Key("demo")
        self.value = Snapshot(self.key, 1, "id", 1, 1, "value", "text")
        self.response = json.dumps({"status": "ok", "snapshot": self.value.to_dict()}).encode()
        self.connection.request.return_value = SimpleNamespace(data=self.response)

    async def test_native_request_with_mtls_and_exact_payload(self):
        self.assertEqual(await self.transport.get(self.key, '{"tag":"value"}'), self.value)
        self.connection.connect.assert_awaited_once_with(
            servers=["tls://broker:4222"],
            tls=self.tls,
            inbox_prefix="_INBOX.confhub.app",
            allow_reconnect=True,
            connect_timeout=1,
            error_cb=self.transport._broker_error,
        )
        self.connection.request.assert_awaited_once()
        args, kwargs = self.connection.request.await_args
        self.assertEqual(args[0], "confhub.client.v1.get.app")
        self.assertEqual(json.loads(args[1]), {"key": self.key.to_dict(), "tags": {"tag": "value"}})
        self.assertGreater(kwargs["timeout"], 0)
        self.assertLessEqual(kwargs["timeout"], 1)

    async def test_request_limit_is_inclusive_and_checked_before_network(self):
        empty = json.dumps({"key": self.key.to_dict(), "tags": {"x": ""}}, separators=(",", ":"))
        fill = "x" * ((256 << 10) - len(empty))
        with self.assertRaises(TooLarge):
            await self.transport.get(self.key, json.dumps({"x": fill + "x"}))
        self.connection.connect.assert_not_awaited()
        self.connection.request.assert_not_awaited()
        self.assertEqual(await self.transport.get(self.key, json.dumps({"x": fill})), self.value)
        self.assertEqual(len(self.connection.request.await_args.args[1]), 256 << 10)

    async def test_broker_limit_checked_before_request_and_native_rejection_is_too_large(self):
        from nats.errors import MaxPayloadError

        self.connection.max_payload = 1
        with self.assertRaises(TooLarge):
            await self.transport.get(self.key, "{}")
        self.connection.request.assert_not_awaited()
        self.connection.max_payload = 1024
        self.connection.request.side_effect = MaxPayloadError()
        with self.assertRaises(TooLarge):
            await self.transport.get(self.key, "{}")
        self.connection.request.assert_awaited_once()

    async def test_reply_limit_uses_negotiated_max_payload(self):
        self.connection.max_payload = 1024
        raw = self.response.ljust(1024, b" ")
        self.connection.request.return_value = SimpleNamespace(data=raw)
        self.assertEqual(await self.transport.get(self.key, "{}"), self.value)
        self.connection.request.return_value = SimpleNamespace(data=raw + b" ")
        with self.assertRaises(TooLarge):
            await self.transport.get(self.key, "{}")

    async def test_broker_connect_rejection_survives_request_deadline(self):
        from nats.errors import Error

        async def rejected_connect(*, error_cb, **_):
            await error_cb(Error("nats: 'Authorization Violation'"))
            await asyncio.Future()  # nats-py retries CONNECT until the SDK deadline.

        self.connection.connect.side_effect = rejected_connect
        self.transport._timeout = 0.05
        with self.assertRaises(Unauthorized):
            await self.transport.get(self.key, "{}")

    async def test_broker_acl_denial_is_not_a_request_timeout(self):
        from nats.errors import Error, TimeoutError

        async def denied_request(*_, **__):
            callback = self.connection.connect.await_args.kwargs["error_cb"]
            await callback(
                Error('nats: permissions violation for subscription to "_inbox.confhub.app.mux.*"')
            )
            raise TimeoutError()

        self.connection.request.side_effect = denied_request
        with self.assertRaises(Forbidden):
            await self.transport.get(self.key, "{}")
        self.connection.request.side_effect = None
        self.assertEqual(await self.transport.get(self.key, "{}"), self.value)
        self.connection.request.side_effect = TimeoutError()
        with self.assertRaises(Unavailable):
            await self.transport.get(self.key, "{}")

    async def test_native_no_responders_and_auth_errors(self):
        from nats.errors import AuthorizationError, NoRespondersError

        for error, expected in (
            (NoRespondersError(), Unavailable),
            (AuthorizationError(), Unauthorized),
        ):
            self.connection.request.side_effect = error
            with self.subTest(error=type(error)), self.assertRaises(expected):
                await self.transport.get(self.key, "{}")
