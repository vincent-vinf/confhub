import asyncio
import json
import unittest
from collections import Counter

from aiohttp import WSMsgType, web

from confhub import AsyncClient, Forbidden, Key, Unauthorized


class ClientAuthenticationTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.logins = 0
        self.tokens: set[str] = set()
        self.reject_once = False
        self.app = web.Application()
        self.app.router.add_post("/api/client/login", self.login)
        self.app.router.add_get("/api/client/config", self.config)
        self.app.router.add_get("/api/client/watch", self.watch)
        self.watch_header = ""
        self.runner = web.AppRunner(self.app)
        await self.runner.setup()
        site = web.TCPSite(self.runner, "127.0.0.1", 0)
        await site.start()
        self.address = "http://127.0.0.1:" + str(self.runner.addresses[0][1])

    async def asyncTearDown(self):
        await self.runner.cleanup()

    async def login(self, request):
        body = await request.json()
        if (
            body.get("username") != "reader"
            or body.get("account") != "reader"
            or body.get("password") != "secret"
        ):
            raise web.HTTPUnauthorized()
        self.logins += 1
        token = f"token-{self.logins}"
        self.tokens.add(token)
        return web.json_response({"token": token, "expires_in": 3600, "username": "reader"})

    async def watch(self, request):
        self.watch_header = request.headers.get("Authorization", "")
        socket = web.WebSocketResponse()
        await socket.prepare(request)
        message = await socket.receive()
        if message.type == WSMsgType.TEXT:
            raw_key = json.loads(message.data)["key"]
            await socket.send_json(
                {
                    "sequence": 1,
                    "id": "id",
                    "key": raw_key,
                    "revision": 1,
                    "version": 1,
                    "content": "value",
                    "format": "text",
                    "deleted": False,
                    "beta": False,
                }
            )
            await socket.receive()
        await socket.close()
        return socket

    async def config(self, request):
        token = request.headers.get("Authorization", "").removeprefix("Bearer ")
        if token not in self.tokens:
            raise web.HTTPUnauthorized()
        if self.reject_once:
            self.reject_once = False
            self.tokens.discard(token)
            raise web.HTTPUnauthorized()
        if request.query.get("namespace") == "prod":
            raise web.HTTPForbidden()
        return web.json_response(
            {
                "sequence": 1,
                "id": "id",
                "key": {
                    "namespace": request.query.get("namespace"),
                    "group": request.query.get("group"),
                    "name": request.query.get("name"),
                },
                "revision": 1,
                "version": 1,
                "content": "value",
                "format": "text",
                "deleted": False,
                "beta": False,
            }
        )

    async def test_concurrent_login_permission_and_refresh(self):
        async with AsyncClient([self.address], username="reader", password="secret") as client:
            key = Key("app", namespace="public", group="DEFAULT_GROUP")
            values = await asyncio.gather(*(client.get(key) for _ in range(20)))
            self.assertEqual(Counter(value.content for value in values), Counter({"value": 20}))
            self.assertEqual(self.logins, 1)
            with self.assertRaises(Forbidden):
                await client.get(Key("app", namespace="prod", group="DEFAULT_GROUP"))
            self.reject_once = True
            self.assertEqual((await client.get(key)).content, "value")
            self.assertEqual(self.logins, 2)

    async def test_websocket_uses_bearer_token(self):
        async with AsyncClient([self.address], username="reader", password="secret") as client:
            await client.subscribe(Key("app"), lambda value: None)
            for _ in range(100):
                if self.watch_header:
                    break
                await asyncio.sleep(0.02)
            self.assertEqual(self.watch_header, "Bearer token-1")

    async def test_wrong_credentials_fail_without_fallback(self):
        async with AsyncClient([self.address], account="reader", password="wrong") as client:
            with self.assertRaises(Unauthorized):
                await client.get(Key("app"))

    def test_credential_validation(self):
        with self.assertRaises(ValueError):
            AsyncClient(["http://127.0.0.1:1"], account="a", username="b", password="c")
        with self.assertRaises(ValueError):
            AsyncClient(["http://127.0.0.1:1"], username="a")
        with self.assertRaises(ValueError):
            AsyncClient(["tls://broker:4222"], username="a", password="b")
