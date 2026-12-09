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

MAX_REPLY = 768 << 10


def reply(status: str, snapshot: Snapshot | None = None) -> bytes:
    envelope: dict[str, object] = {"status": status}
    if snapshot is not None:
        envelope["snapshot"] = snapshot.to_dict()
    return json.dumps(envelope).encode()


class NATSOptionsTest(unittest.TestCase):
    def test_validation(self):
        with self.assertRaises(TypeError):
            NATSOptions("ca.pem", "cert.pem", "key.pem")
        options = NATSOptions("ca.pem", "cert.pem", "key.pem", app="app-1_")
        self.assertEqual(options.subject, "confhub.client.v1.get")
        self.assertEqual(options.request_subject, "confhub.client.v1.get.app-1_")
        self.assertEqual(options.inbox_prefix, "_INBOX.confhub.app-1_")
        self.assertEqual(options.poll_interval, 2)
        self.assertEqual(
            replace(options, subject="custom.get").request_subject, "custom.get.app-1_"
        )
        replace(options, app="a" * 64)
        for app in ("", "_INBOX.app", "a.b", "*", ">", "foo\n", "α", "a" * 65):
            with self.subTest(app=app), self.assertRaises(ValueError):
                replace(options, app=app)
        replace(options, subject="a" * 128)
        replace(options, subject="CONFHUB-v1._get")
        for subject in (
            "",
            ".x",
            "x..y",
            "x.*",
            "x.>",
            "x y",
            "x\0y",
            "x/y",
            "xé",
            "_INBOX.app",
            "a" * 129,
        ):
            with self.subTest(subject=subject), self.assertRaises(ValueError):
                replace(options, subject=subject)
        for interval in (0, 0.099, float("nan"), float("inf")):
            with self.subTest(interval=interval), self.assertRaises(ValueError):
                replace(options, poll_interval=interval)
        for address in (
            "broker:4222",
            "nats://broker:4222",
            "https://broker:4222",
            "tls://@broker:4222",
            "tls://user:pass@broker:4222",
            "tls://broker:0",
            "tls://broker:65536",
            "tls://broker:4222?",
            "tls://broker:4222/path",
        ):
            with self.subTest(address=address), self.assertRaises(ValueError):
                AsyncClient([address], nats=options)

    def test_rejects_nats_credentials(self):
        options = NATSOptions("ca.pem", "cert.pem", "key.pem", app="app")
        for credentials in (
            {"account": "reader"},
            {"username": "reader"},
            {"password": "secret"},
            {"username": "reader", "password": "secret"},
        ):
            with self.subTest(fields=tuple(credentials)), self.assertRaises(ValueError):
                AsyncClient(["tls://broker:4222"], nats=options, **credentials)


@unittest.skipUnless(
    importlib.util.find_spec("nats") and shutil.which("nats-server") and shutil.which("openssl"),
    "requires confhub-sdk[nats], nats-server and openssl",
)
class NATSIntegrationTest(unittest.IsolatedAsyncioTestCase):
    @classmethod
    def setUpClass(cls):
        directory = tempfile.TemporaryDirectory()
        cls.addClassCleanup(directory.cleanup)
        cls.root = Path(directory.name)

        def openssl(*args):
            subprocess.run(["openssl", *args], cwd=cls.root, check=True, capture_output=True)

        for ca in ("ca", "wrong"):
            openssl(
                "req",
                "-x509",
                "-newkey",
                "rsa:2048",
                "-nodes",
                "-days",
                "1",
                "-subj",
                f"/CN={ca}",
                "-addext",
                "keyUsage=critical,keyCertSign,cRLSign",
                "-keyout",
                f"{ca}.key",
                "-out",
                f"{ca}.pem",
            )
        for name in ("server", "client", "client-alt"):
            openssl(
                "req",
                "-newkey",
                "rsa:2048",
                "-nodes",
                "-subj",
                f"/CN={name}",
                "-keyout",
                f"{name}.key",
                "-out",
                f"{name}.csr",
            )
            ext = cls.root / f"{name}.ext"
            ext.write_text(
                "subjectAltName=IP:127.0.0.1\nextendedKeyUsage=serverAuth\n"
                if name == "server"
                else "extendedKeyUsage=clientAuth\n"
            )
            openssl(
                "x509",
                "-req",
                "-in",
                f"{name}.csr",
                "-CA",
                "ca.pem",
                "-CAkey",
                "ca.key",
                "-CAcreateserial",
                "-days",
                "1",
                "-extfile",
                ext.name,
                "-out",
                f"{name}.pem",
            )

    async def asyncSetUp(self):
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            self.port = sock.getsockname()[1]
        self.address = f"tls://127.0.0.1:{self.port}"
        self.options = NATSOptions(
            self.root / "ca.pem",
            self.root / "client.pem",
            self.root / "client.key",
            app="app",
            subject="custom.confhub",
            poll_interval=0.1,
        )
        self.config = self.root / f"nats-{self.port}.conf"
        self.config.write_text(
            f"listen: 127.0.0.1:{self.port}\n"
            "max_payload: 1048576\n"
            f'tls {{ cert_file: "{self.root / "server.pem"}"; key_file: "{self.root / "server.key"}"; '
            f'ca_file: "{self.root / "ca.pem"}"; verify: true; min_version: "1.2" }}\n'
        )
        await self.start_broker()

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

    async def responder(self, callback):
        import nats

        context = ssl.create_default_context(cafile=self.options.ca_file)
        context.load_cert_chain(self.options.cert_file, self.options.key_file)
        connection = await nats.connect(self.address, tls=context)
        self.addAsyncCleanup(connection.close)
        await connection.subscribe("custom.confhub.app", cb=callback(connection))
        await connection.flush()
        return connection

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
                self.assertEqual(request["key"], key.to_dict())
                self.assertEqual(request["tags"]["app"], "demo")
                current = None
                self.assertEqual((await client.get(key)).source, "memory")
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
                        subject, r"^_INBOX\.confhub\.app\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$"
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
        copy_cert = self.root / "copied-cert.pem"
        copy_key = self.root / "copied-cert.key"
        shutil.copyfile(self.options.cert_file, copy_cert)
        shutil.copyfile(self.options.key_file, copy_key)
        copied = replace(self.options, cert_file=copy_cert, key_file=copy_key)
        cache_dir = self.root / "cache"
        async with AsyncClient([self.address], nats=self.options, cache_dir=cache_dir) as client:
            self.assertEqual(await client.get(key), live)
        answer = False
        async with AsyncClient([self.address], nats=copied, cache_dir=cache_dir) as client:
            self.assertEqual(await client.get(key), live.with_source("disk"))
        shutil.copyfile(self.root / "client-alt.pem", copy_cert)
        shutil.copyfile(self.root / "client-alt.key", copy_key)
        for isolated in (
            copied,
            replace(self.options, app="different"),
            replace(self.options, subject="other.subject"),
        ):
            async with AsyncClient([self.address], nats=isolated, cache_dir=cache_dir) as client:
                with self.assertRaises(Unavailable):
                    await client.get(key)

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
            body += b" "
            with self.assertRaises(TooLarge):
                await client.get(key)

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

        base = self.config.read_text().replace("verify: true", "verify_and_map: true")
        for identity, error in (("CN=unmapped", Unauthorized), ("CN=client", Forbidden)):
            with self.subTest(identity=identity):
                await self.stop_broker(self.process)
                self.config.write_text(
                    base + f'authorization {{ users: [{{ user: "{identity}"; '
                    f'permissions: {{ publish: {{ deny: ["{self.options.request_subject}"] }} }}'
                    " }] }\n"
                )
                await self.start_broker()
                async with AsyncClient(
                    [self.address], nats=self.options, cache_dir=cache_dir, timeout=0.5
                ) as client:
                    with self.assertRaises(error):
                        await client.get(key)

    async def test_verifies_private_ca_and_broker_name(self):
        for address, options in (
            (self.address, replace(self.options, ca_file=self.root / "wrong.pem")),
            (f"tls://localhost:{self.port}", self.options),
        ):
            with self.subTest(address=address), self.assertLogs("nats.aio.client", "ERROR"):
                async with AsyncClient([address], timeout=0.4, nats=options) as client:
                    with self.assertRaises(Unavailable):
                        await client.get(Key("demo"))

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
            while (await client.get(key)).source != "online":
                self.assertLess(asyncio.get_running_loop().time(), deadline)
                await asyncio.sleep(0.1)
            answer = False
            seen.clear()
            pull = asyncio.create_task(client.get(key))
            await asyncio.wait_for(seen.wait(), 1)
            await client.close()
            with self.assertRaises(Closed):
                await pull
