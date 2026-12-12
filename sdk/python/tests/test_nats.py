import asyncio
import importlib.util
import json
import os
import shutil
import socket
import ssl
import subprocess
import tempfile
import unittest
from dataclasses import replace
from pathlib import Path
from unittest.mock import patch

from confhub import (
    AsyncClient,
    BadRequest,
    Closed,
    Forbidden,
    Key,
    NATSOptions,
    NotFound,
    Snapshot,
    TooLarge,
    Unauthorized,
    Unavailable,
)

MAX_REPLY = 1 << 20  # matches the fixture broker's max_payload


def reply(status: str, snapshot: Snapshot | None = None) -> bytes:
    envelope: dict[str, object] = {"status": status}
    if snapshot is not None:
        envelope["snapshot"] = snapshot.to_dict()
    return json.dumps(envelope).encode()


class NATSOptionsTest(unittest.TestCase):
    def test_validation(self):
        options = NATSOptions("reader", "test-password")
        self.assertEqual(options.subject, "confhub.client.v2")
        self.assertEqual(options.reply_prefix, "confhub.reply.v2")
        self.assertEqual(options.poll_interval, 2)
        self.assertNotIn("test-password", repr(options))
        self.assertIsNone(NATSOptions().user)
        self.assertIsNone(NATSOptions().password)
        self.assertEqual(NATSOptions("", ""), NATSOptions())
        for credentials in (("", None), (None, ""), (" ", ""), ("reader", "")):
            with self.subTest(credentials=credentials), self.assertRaises(ValueError):
                NATSOptions(*credentials)
        for kwargs in (
            {"cert_file": "client.pem"},
            {"key_file": "client.key"},
            {"tls": False, "ca_file": "ca.pem"},
        ):
            with self.subTest(kwargs=kwargs), self.assertRaises(ValueError):
                NATSOptions(**kwargs)
        with self.assertRaisesRegex(ValueError, "tls=False"):
            AsyncClient(["tls://broker:4222"], nats=NATSOptions(tls=False))
        for field in ("user", "password"):
            for invalid in ("", " \t\n", None):
                with self.subTest(field=field), self.assertRaisesRegex(ValueError, field):
                    replace(options, **{field: invalid})
        key = Key("demo")
        self.assertEqual(
            options.request_subject(key), "confhub.client.v2.read.public.DEFAULT_GROUP"
        )
        self.assertRegex(
            options.reply_subject(key, "nonce"),
            r"^confhub\.reply\.v2\.read\.public\.DEFAULT_GROUP\.nonce$",
        )
        site = NATSOptions("reader", "test-password", subject="confhub.client.v2.edge-01")
        self.assertEqual(site.reply_prefix, "confhub.reply.v2.edge-01")
        longest = "confhub.client" + "a" * (128 - len("confhub.client"))
        self.assertEqual(len(longest), 128)
        replace(options, subject=longest)
        for subject in (
            "",
            "confhub.clien",
            "other.subject",
            "confhub.client.*",
            "confhub.client.>",
            "confhub.client.v2..edge",
            "confhub.client.v2 edge",
            "confhub.client.v2\0edge",
            "confhub.client.v2/edge",
            "confhub.client.v2.é",
            "_INBOX.confhub.client",
            "confhub.client." + "a" * 120,
        ):
            with self.subTest(subject=subject), self.assertRaises(ValueError):
                replace(options, subject=subject)
        for interval in (0, 0.099, float("nan"), float("inf")):
            with self.subTest(interval=interval), self.assertRaises(ValueError):
                replace(options, poll_interval=interval)
        for address in (
            "broker:4222",
            "tls://reader:password@broker:4222",
            "https://broker:4222",
            "nats://@broker:4222",
            "nats://user:pass@broker:4222",
            "nats://broker:0",
            "nats://broker:65536",
            "nats://broker:4222?",
            "nats://broker:4222/path",
        ):
            with self.subTest(address=address), self.assertRaises(ValueError):
                AsyncClient([address], nats=options)

    def test_subjects_carry_namespace_and_group(self):
        options = NATSOptions(
            "reader", "test-password", subject="confhub.client.v2.edge-01"
        )
        alpha = Key("demo", namespace="fleet", group="edge-01")
        beta = Key("demo", namespace="fleet", group="edge-02")
        self.assertEqual(
            options.request_subject(alpha),
            "confhub.client.v2.edge-01.read.fleet.edge-01",
        )
        self.assertEqual(
            options.reply_subject(alpha, "nonce"),
            "confhub.reply.v2.edge-01.read.fleet.edge-01.nonce",
        )
        self.assertNotEqual(options.request_subject(alpha), options.request_subject(beta))
        self.assertNotEqual(
            options.reply_subject(alpha, "nonce"), options.reply_subject(beta, "nonce")
        )

    def test_rejects_http_credentials_in_nats_mode(self):
        options = NATSOptions("reader", "test-password")
        for credentials in (
            {"account": "reader"},
            {"username": "reader"},
            {"password": "secret"},
            {"username": "reader", "password": "secret"},
        ):
            with self.subTest(fields=tuple(credentials)), self.assertRaises(ValueError):
                AsyncClient(["nats://broker:4222"], nats=options, **credentials)


@unittest.skipUnless(
    importlib.util.find_spec("nats") and shutil.which("nats-server"),
    "requires confhub-sdk[nats], nats-server",
)
class NATSIntegrationTest(unittest.IsolatedAsyncioTestCase):
    @classmethod
    def setUpClass(cls):
        directory = tempfile.TemporaryDirectory()
        cls.addClassCleanup(directory.cleanup)
        cls.root = Path(directory.name)

    async def asyncSetUp(self):
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            self.port = sock.getsockname()[1]
        self.address = f"nats://127.0.0.1:{self.port}"
        self.options = NATSOptions(
            "reader", "test-password", subject="confhub.client.v2.test", poll_interval=0.1
        )
        self.config = self.root / f"nats-{self.port}.conf"
        self.configure_broker()
        await self.start_broker()

    def configure_broker(
        self, *, password="test-password", deny_publish=None, deny_subscribe=None,
        anonymous=False, tls=False, mutual_tls=False,
    ):
        config = f"listen: 127.0.0.1:{self.port}\nmax_payload: 1048576\n"
        if not anonymous:
            deny = ";".join(
                f'{op}: {{ deny: ["{subject}"] }}'
                for op, subject in (("publish", deny_publish), ("subscribe", deny_subscribe))
                if subject is not None
            )
            permissions = f" permissions: {{ {deny} }}" if deny else ""
            config += (
                'authorization { users: ['
                f'{{ user: "reader"; password: "{password}";{permissions} }},'
                '{ user: "responder"; password: "responder-test" } ] }\n'
            )
        if tls:
            config += (
                f'tls {{ cert_file: "{self.root / "server.pem"}"; '
                f'key_file: "{self.root / "server.key"}"; '
                f'ca_file: "{self.root / "server.pem"}"; '
                f'verify: {str(mutual_tls).lower()} }}\n'
            )
        self.config.write_text(config)

    async def start_broker(self):
        self.process = await asyncio.create_subprocess_exec(
            "nats-server",
            "-c",
            os.fspath(self.config),
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        self.addAsyncCleanup(self.stop_broker, self.process)
        for _ in range(100):
            if self.process.returncode is not None:
                self.fail(f"nats-server exited with {self.process.returncode}")
            try:
                _, writer = await asyncio.open_connection("127.0.0.1", self.port)
            except OSError:
                await asyncio.sleep(0.02)
            else:
                writer.close()
                await writer.wait_closed()
                return
        self.fail("nats-server did not start")

    async def stop_broker(self, process):
        if process.returncode is None:
            process.terminate()
            await asyncio.wait_for(process.wait(), 5)

    async def responder(self, callback, *, anonymous=False, tls=None):
        import nats

        address = self.address.replace("127.0.0.1", "localhost") if tls else self.address
        connection = await nats.connect(
            address,
            user=None if anonymous else "responder",
            password=None if anonymous else "responder-test",
            tls=tls,
        )
        self.addAsyncCleanup(connection.close)
        await connection.subscribe(
            f"{self.options.subject}.read.>", cb=callback(connection)
        )
        await connection.flush()
        return connection

    async def test_plaintext_anonymous_and_requires_tls_for_entire_pool(self):
        await self.stop_broker(self.process)
        self.configure_broker(anonymous=True)
        await self.start_broker()
        key = Key("demo")
        value = Snapshot(key, 1, "id", 1, 1, "anonymous", "text")

        def respond(connection):
            async def handler(message):
                await connection.publish(message.reply, reply("ok", value))

            return handler

        await self.responder(respond, anonymous=True)
        for options in (replace(self.options, user=None, password=None), self.options):
            async with AsyncClient([self.address], nats=options) as client:
                self.assertEqual(await client.get(key), value)
        addresses = [self.address.replace("nats://", "tls://"), self.address]
        with self.assertRaisesRegex(ValueError, "mixed NATS address schemes"):
            AsyncClient(addresses, nats=self.options)
        async with AsyncClient(
            addresses, nats=replace(self.options, tls=True), timeout=0.3
        ) as client:
            with self.assertRaises(Unavailable):
                await client.get(key)

    @unittest.skipUnless(shutil.which("openssl"), "requires openssl")
    async def test_verified_tls_with_and_without_password_and_optional_mtls(self):
        await self.stop_broker(self.process)
        cert = self.root / "server.pem"
        private_key = self.root / "server.key"
        subprocess.run(
            [
                "openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                "-subj", "/CN=localhost", "-addext", "subjectAltName=DNS:localhost",
                "-keyout", os.fspath(private_key), "-out", os.fspath(cert),
            ],
            check=True,
            capture_output=True,
        )
        key = Key("demo")
        value = Snapshot(key, 1, "id", 1, 1, "encrypted", "text")
        nats_address = self.address.replace("127.0.0.1", "localhost")
        tls_address = nats_address.replace("nats://", "tls://")

        def respond(connection):
            async def handler(message):
                await connection.publish(message.reply, reply("ok", value))

            return handler

        for anonymous, mutual_tls in ((True, False), (False, False), (True, True)):
            with self.subTest(anonymous=anonymous, mutual_tls=mutual_tls):
                self.configure_broker(anonymous=anonymous, tls=True, mutual_tls=mutual_tls)
                await self.start_broker()
                context = ssl.create_default_context(cafile=cert)
                options = replace(self.options, ca_file=cert)
                if anonymous:
                    options = replace(options, user=None, password=None)
                if mutual_tls:
                    context.load_cert_chain(cert, private_key)
                    options = replace(options, cert_file=cert, key_file=private_key)
                responder = await self.responder(respond, anonymous=anonymous, tls=context)
                for addresses in ([tls_address], [nats_address], [tls_address, nats_address]):
                    async with AsyncClient(addresses, nats=options) as client:
                        self.assertEqual(await client.get(key), value)
                if not mutual_tls:
                    for address, rejected in (
                        (tls_address, replace(options, ca_file=None)),  # untrusted CA
                        (self.address, options),  # trusted cert, wrong hostname
                        (nats_address, replace(options, ca_file=None, tls=False)),
                    ):
                        async with AsyncClient([address], nats=rejected, timeout=0.3) as client:
                            with self.assertRaises(Unavailable):
                                await client.get(key)
                await responder.close()
                await self.stop_broker(self.process)

    async def test_get_poll_tombstone_cache_and_close(self):
        key = Key("demo")
        live = Snapshot(key, 1, "id", 1, 1, "x" * 70000, "text")
        current = live
        requests = asyncio.Queue()
        replies = set()

        def respond(connection):
            async def handler(message):
                requests.put_nowait(json.loads(message.data))
                replies.add(message.reply)
                if current is None:
                    await connection.publish(message.reply, reply("unavailable"))
                    return
                await connection.publish(message.reply, reply("ok", current))

            return handler

        await self.responder(respond)
        with patch("confhub.client.aiohttp.ClientSession", side_effect=AssertionError("HTTP used")):
            async with AsyncClient(
                [self.address], tags={"app": "demo"}, nats=self.options
            ) as client:
                self.assertEqual(await client.get(key), live)
                request = await requests.get()
                self.assertEqual(request["op"], "get")
                self.assertEqual(request["data_id"], key.name)
                self.assertEqual(request["tags"]["app"], "demo")
                self.assertEqual(set(request), {"op", "data_id", "tags"})
                current = None
                with self.assertRaises(Unavailable):
                    await client.get(key)
                current = live
                events = asyncio.Queue()

                async def callback(value):
                    events.put_nowait(value)

                await client.subscribe(key, callback)
                self.assertEqual((await asyncio.wait_for(events.get(), 1)).content, live.content)
                current = live
                with self.assertRaises(asyncio.TimeoutError):
                    await asyncio.wait_for(events.get(), 0.25)
                current = replace(live, sequence=2, version=2, content="changed")
                self.assertEqual((await asyncio.wait_for(events.get(), 1)).content, "changed")
                current = replace(live, sequence=3, deleted=True)
                self.assertTrue((await asyncio.wait_for(events.get(), 1)).deleted)
                current = live  # stale data must not resurrect the config
                with self.assertRaises(NotFound):
                    await client.get(key)
                await client.unsubscribe(key)
                self.assertGreaterEqual(len(replies), 5)
                for subject in replies:
                    self.assertRegex(
                        subject,
                        r"^confhub\.reply\.v2\.test\.read\.public\.DEFAULT_GROUP\.[0-9a-f]{24}$",
                    )
            with self.assertRaises(Closed):
                await client.get(key)

    async def test_status_errors_bypass_cache_and_poll_recovers(self):
        key = Key("demo")
        live = Snapshot(key, 1, "id", 1, 1, "private", "text")
        status = "ok"
        current = live
        requests = []
        events = asyncio.Queue()

        def respond(connection):
            async def handler(message):
                requests.append(json.loads(message.data))
                body = reply(status, current) if status == "ok" else reply(status)
                await connection.publish(message.reply, body)

            return handler

        async def callback(value):
            events.put_nowait(value)

        await self.responder(respond)
        cache_dir = self.root / "status-cache"
        async with AsyncClient([self.address], nats=self.options, cache_dir=cache_dir) as client:
            self.assertEqual(await client.get(key), live)
        errors = {
            "unauthorized": Unauthorized,
            "forbidden": Forbidden,
            "too_large": TooLarge,
            "bad_request": BadRequest,
        }
        for status, error_type in errors.items():
            with self.subTest(disk=status):
                async with AsyncClient(
                    [self.address], nats=self.options, cache_dir=cache_dir
                ) as client:
                    with self.assertRaises(error_type):
                        await client.get(key)
        status = "ok"
        async with AsyncClient([self.address], nats=self.options, cache_dir=cache_dir) as client:
            await client.subscribe(key, callback)
            self.assertEqual(await asyncio.wait_for(events.get(), 1), live)
            for status, error_type in errors.items():
                with self.subTest(memory_and_poll=status):
                    with self.assertRaises(error_type):
                        await client.get(key)
                    while not client.errors.empty():
                        client.errors.get_nowait()
                    self.assertIsInstance(
                        await asyncio.wait_for(client.errors.get(), 1), error_type
                    )
            current = replace(live, sequence=2, version=2, content="recovered")
            status = "ok"
            self.assertEqual(await asyncio.wait_for(events.get(), 1), current)
        self.assertTrue(requests)
        for request in requests:
            self.assertEqual(request["op"], "get")
            self.assertEqual(request["data_id"], key.name)
            self.assertNotIn("namespace", request)
            self.assertNotIn("group", request)
            self.assertNotIn("account", request)
            self.assertNotIn("username", request)
            self.assertNotIn("password", request)

    async def test_disk_cache_is_scoped_by_nats_authentication_identity(self):
        key = Key("demo")
        live = Snapshot(key, 1, "id", 1, 1, "private config", "text")
        answer = True

        def respond(connection):
            async def handler(message):
                body = reply("ok", live) if answer else reply("unavailable")
                await connection.publish(message.reply, body)

            return handler

        await self.responder(respond)
        cache_dir = self.root / f"cache-{self.port}"
        async with AsyncClient([self.address], nats=self.options, cache_dir=cache_dir) as client:
            self.assertEqual(await client.get(key), live)
            root = client._disk._root
            self.assertTrue(client._disk._file(key).is_file())
            answer = False
            with self.assertRaises(Unavailable):
                await client.get(key)
        async with AsyncClient([self.address], nats=self.options, cache_dir=cache_dir) as client:
            with self.assertRaises(Unavailable):
                await client.get(key)
        for addresses, options, same_root in (
            ([self.address], replace(self.options, password="rotated"), True),
            ([self.address], replace(self.options, user="another-user"), False),
            ([self.address], replace(self.options, user=None, password=None), False),
            ([self.address], replace(self.options, tls=True), False),
            ([self.address], replace(self.options, subject="confhub.client.v2.other"), False),
            (["nats://127.0.0.1:1"], self.options, False),
        ):
            async with AsyncClient(addresses, nats=options, cache_dir=cache_dir) as client:
                self.assertEqual(client._disk._root == root, same_root)
        for other_key in (Key("another"), Key("demo", group="other"), Key("demo", namespace="other")):
            self.assertNotEqual(client._disk._file(key), client._disk._file(other_key))

    async def test_rejects_bad_envelopes_and_enforces_reply_limit(self):
        key = Key("demo")
        live = Snapshot(key, 1, "id", 1, 1, "secret", "text")
        body = b""

        def respond(connection):
            async def handler(message):
                await connection.publish(message.reply, body)

            return handler

        await self.responder(respond)
        async with AsyncClient([self.address], timeout=0.5, nats=self.options) as client:
            for name, invalid in {
                "legacy marker": b"E",
                "invalid JSON": b"{",
                "non-object": b"[]",
                "missing status": b"{}",
                "unknown status": reply("unknown"),
                "missing snapshot": reply("ok"),
                "wrong key": reply("ok", replace(live, key=Key("other"))),
            }.items():
                body = invalid
                with self.subTest(case=name), self.assertRaises(Unavailable):
                    await client.get(key)
            raw = reply("ok", live)
            body = raw.ljust(MAX_REPLY)
            self.assertEqual(await client.get(key), live)

    async def test_broker_denials_do_not_use_warm_disk_cache(self):
        key = Key("broker-denials")
        live = Snapshot(key, 1, "id", 1, 1, "private", "text")

        def respond(connection):
            async def handler(message):
                await connection.publish(message.reply, reply("ok", live))

            return handler

        await self.responder(respond)
        cache_dir = self.root / "broker-denials-cache"
        async with AsyncClient([self.address], nats=self.options, cache_dir=cache_dir) as client:
            self.assertEqual(await client.get(key), live)

        for settings, error in (
            ({"password": "rotated"}, Unauthorized),
            ({"deny_publish": self.options.request_subject(key)}, Forbidden),
            ({"deny_subscribe": self.options.reply_subject(key, "*")}, Forbidden),
            # The broker still requires credentials; the SDK does not synthesize them.
            ({}, Unauthorized),
        ):
            with self.subTest(error=error, fields=tuple(settings)):
                await self.stop_broker(self.process)
                self.configure_broker(**settings)
                await self.start_broker()
                async with AsyncClient(
                    [self.address],
                    nats=self.options if settings else replace(self.options, user=None, password=None),
                    cache_dir=cache_dir,
                    timeout=0.5,
                ) as client:
                    with self.assertRaises(error):
                        await client.get(key)

    async def test_reconnect_with_rotated_password_does_not_serve_warm_memory(self):
        key = Key("demo")
        value = Snapshot(key, 1, "id", 1, 1, "private", "text")

        def respond(connection):
            async def handler(message):
                await connection.publish(message.reply, reply("ok", value))

            return handler

        responder = await self.responder(respond)
        async with AsyncClient([self.address], nats=self.options, timeout=0.5) as client:
            self.assertEqual(await client.get(key), value)
            await responder.close()
            await self.stop_broker(self.process)
            self.configure_broker(password="rotated")
            await self.start_broker()
            await self.responder(respond)
            deadline = asyncio.get_running_loop().time() + 8
            while True:
                try:
                    await client.get(key)
                except Unauthorized:
                    break
                except Unavailable:
                    self.assertLess(asyncio.get_running_loop().time(), deadline)
                    await asyncio.sleep(0.1)
                else:
                    self.fail("reconnect returned a configuration with revoked credentials")
        async with AsyncClient(
            [self.address], nats=replace(self.options, password="rotated")
        ) as client:
            self.assertEqual(await client.get(key), value)

    async def test_reconnects_and_close_interrupts_a_pull(self):
        key = Key("demo")
        seen = asyncio.Event()
        value = Snapshot(key, 1, "id", 1, 1, "hello", "text")
        answer = True

        def respond(connection):
            async def handler(message):
                seen.set()
                if answer:
                    await connection.publish(message.reply, reply("ok", value))

            return handler

        await self.responder(respond)
        async with AsyncClient([self.address], nats=self.options) as client:
            self.assertEqual(await client.get(key), value)
            await self.stop_broker(self.process)
            await self.start_broker()
            await self.responder(respond)
            deadline = asyncio.get_running_loop().time() + 8
            while True:
                try:
                    self.assertEqual(await client.get(key), value)
                    break
                except Unavailable:
                    self.assertLess(asyncio.get_running_loop().time(), deadline)
                    await asyncio.sleep(0.1)
            answer = False
            seen.clear()
            pull = asyncio.create_task(client.get(key))
            await asyncio.wait_for(seen.wait(), 1)
            await client.close()
            with self.assertRaises(Closed):
                await pull
