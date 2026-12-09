"""Native asyncio transport for the public ConfHub protocol."""

import asyncio
import inspect
import json
import os
import random
import socket
import time
from collections.abc import Awaitable, Callable, Mapping, Sequence
from dataclasses import dataclass
from types import TracebackType
from typing import Protocol
from urllib.parse import urlsplit

import aiohttp

from .cache import DiskCache
from .nats import NATSOptions, NATSTransport, validate_addresses
from .types import (
    MAX_WIRE_BYTES,
    BadRequest,
    Closed,
    Forbidden,
    Key,
    NotFound,
    Snapshot,
    TooLarge,
    Unauthorized,
    Unavailable,
)

Callback = Callable[[Snapshot], Awaitable[None] | None]


class _WatchConnection(Protocol):
    async def close(self) -> bool: ...


@dataclass
class _Subscription:
    callback: Callback
    pending: asyncio.Queue[Snapshot]
    last: Snapshot | None = None
    worker: asyncio.Task[None] | None = None


def _local_ip() -> str:
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as connection:
            connection.connect(("192.0.2.1", 9))
            return str(connection.getsockname()[0])
    except OSError:
        return "127.0.0.1"


class AsyncClient:
    def __init__(
        self,
        addresses: Sequence[str],
        *,
        tags: Mapping[str, str] | None = None,
        timeout: float = 2.0,
        cache_dir: str | os.PathLike[str] | None = None,
        nats: NATSOptions | None = None,
        account: str = "",
        username: str = "",
        password: str = "",
    ) -> None:
        if isinstance(addresses, str) or not addresses or timeout <= 0:
            raise ValueError("server addresses and a positive timeout are required")
        if nats is not None and (account or username or password):
            raise ValueError("ConfHub credentials are not supported with NATS; use mTLS")
        name = username or account
        if account and username and account != username:
            raise ValueError("account and username must match")
        if bool(name) != bool(password):
            raise ValueError("username and password must be provided together")
        if nats is not None:
            validate_addresses(addresses)
        else:
            for address in addresses:
                parsed = urlsplit(address)
                if (
                    parsed.scheme not in ("http", "https")
                    or not parsed.netloc
                    or parsed.username is not None
                    or parsed.query
                    or parsed.fragment
                ):
                    raise ValueError("invalid server address")
        context = {"sys.hostname": socket.gethostname(), "sys.ip": _local_ip()}
        context.update(tags or {})
        if len(context) > 64 or any(
            not isinstance(key, str)
            or not isinstance(value, str)
            or not key
            or len(key.encode()) > 128
            or len(value.encode()) > 512
            for key, value in context.items()
        ):
            raise ValueError("invalid routing tags")
        self._addresses = tuple(address.rstrip("/") for address in addresses)
        credentials = (name, password) if name else None
        self._nats = NATSTransport(self._addresses, nats, timeout) if nats is not None else None
        self._tags = json.dumps(context, sort_keys=True, ensure_ascii=False)
        self._timeout = timeout
        self._session: aiohttp.ClientSession | None = None
        self._closed = False
        self._loop: asyncio.AbstractEventLoop | None = None
        self._records: dict[Key, Snapshot] = {}
        cache_scope = self._addresses
        if self._nats is not None:
            options = self._nats.options
            identity = json.dumps(
                [
                    "nats",
                    options.subject,
                    options.inbox_prefix,
                    self._nats.cert_fingerprint,
                ]
            )
            cache_scope = (*cache_scope, identity)
        elif name:
            # HTTP cache entries stay separated by the account they were read for.
            cache_scope = (*cache_scope, "http", name)
        self._disk = DiskCache(cache_dir, cache_scope, self._tags)
        self._lock = asyncio.Lock()
        self.errors: asyncio.Queue[Exception] = asyncio.Queue(maxsize=1)
        self._subscriptions: dict[Key, _Subscription] = {}
        self._ws: _WatchConnection | None = None
        self._watcher: asyncio.Task[None] | None = None
        self._generation = 0
        self._wake = asyncio.Event()
        self._credentials = credentials
        self._token = ""
        self._token_expires = 0.0
        self._auth_lock = asyncio.Lock()

    def _check_loop(self) -> None:
        if self._closed:
            raise Closed("client closed")
        loop = asyncio.get_running_loop()
        if self._loop is not None and self._loop is not loop:
            raise RuntimeError("AsyncClient must be used on its original event loop")
        self._loop = loop

    async def _transport(self) -> aiohttp.ClientSession:
        self._check_loop()
        if self._session is None:
            self._session = aiohttp.ClientSession(
                timeout=aiohttp.ClientTimeout(total=self._timeout)
            )
        return self._session

    async def _ensure_token(self) -> str:
        if self._credentials is None:
            return ""
        async with self._auth_lock:
            if self._token and self._token_expires - time.monotonic() > 30:
                return self._token
            session = await self._transport()
            username, password = self._credentials
            payload = {"account": username, "username": username, "password": password}
            for address in self._addresses:
                try:
                    async with session.post(
                        address + "/api/client/login", json=payload
                    ) as response:
                        if response.status == 401:
                            raise Unauthorized("client authentication failed")
                        if response.status == 403:
                            raise Forbidden("client authentication is disabled")
                        if response.status != 200:
                            continue
                        body = await response.json()
                except (aiohttp.ClientError, asyncio.TimeoutError, ValueError, OSError):
                    continue
                token = body.get("token")
                expires_in = body.get("expires_in")
                if (
                    not isinstance(token, str)
                    or not token
                    or type(expires_in) is not int
                    or expires_in <= 0
                ):
                    continue
                self._token = token
                self._token_expires = time.monotonic() + expires_in
                return token
            raise Unavailable("client authentication is unavailable")

    def _clear_token(self, token: str) -> None:
        if self._token == token:
            self._token = ""
            self._token_expires = 0.0

    async def get(self, key: Key) -> Snapshot:
        if self._nats is None:
            return await self._get_http(key)
        self._check_loop()
        try:
            value = await self._nats.get(key, self._tags)
        except Unavailable:
            return await self._cached(key)
        return await self._accept_online(value)

    async def _accept_online(self, value: Snapshot) -> Snapshot:
        value = await self._accept(value)
        if value.deleted:
            raise NotFound(value)
        return value

    async def _get_http(self, key: Key) -> Snapshot:
        session = await self._transport()
        params = {**key.to_dict(), "tags": self._tags}
        for attempt in range(2):
            try:
                token = await self._ensure_token()
            except Unavailable:
                return await self._cached(key)
            headers = {"Authorization": f"Bearer {token}"} if token else {}
            unauthorized = False
            for address in self._addresses:
                try:
                    async with session.get(
                        address + "/api/client/config", params=params, headers=headers
                    ) as response:
                        if response.status == 401:
                            unauthorized = True
                            break
                        if response.status == 403:
                            raise Forbidden("configuration access denied")
                        if response.status not in (200, 404):
                            continue
                        raw = bytearray()
                        async for chunk in response.content.iter_chunked(65536):
                            raw.extend(chunk)
                            if len(raw) > MAX_WIRE_BYTES:
                                raise ValueError("configuration response too large")
                        value = Snapshot.from_dict(json.loads(raw))
                        if value.key != key or value.deleted != (response.status == 404):
                            raise ValueError("configuration response mismatch")
                except (aiohttp.ClientError, asyncio.TimeoutError, ValueError, OSError):
                    continue
                return await self._accept_online(value)
            if unauthorized and self._credentials is not None and attempt == 0:
                self._clear_token(token)
                continue
            if unauthorized:
                raise Unauthorized("client authentication failed")
            break
        if self._closed:
            raise Closed("client closed")
        return await self._cached(key)

    def _report(self, error: Exception) -> None:
        if self.errors.full():
            self.errors.get_nowait()
        self.errors.put_nowait(error)

    async def _accept_locked(self, value: Snapshot) -> Snapshot:
        if self._closed:
            raise Closed("client closed")
        previous = self._records.get(value.key)
        if previous is not None and (
            value.sequence < previous.sequence
            or (
                value.sequence == previous.sequence
                and (value.revision < previous.revision or value.id != previous.id)
            )
        ):
            return previous
        if value.deleted:
            from dataclasses import replace

            value = replace(value, content="", format="")
        self._records[value.key] = value
        transaction = asyncio.create_task(asyncio.to_thread(self._disk.write, value))
        cancelled = False
        while True:
            try:
                await asyncio.shield(transaction)
                break
            except asyncio.CancelledError:
                # An OS write can't be cancelled. Keep the state lock across
                # repeated cancellation until its atomic transaction finishes.
                cancelled = True
            except OSError as error:
                self._report(error)
                break
        if cancelled:
            raise asyncio.CancelledError
        return value

    async def _accept(self, value: Snapshot) -> Snapshot:
        async with self._lock:
            return await self._accept_locked(value)

    async def _cached(self, key: Key) -> Snapshot:
        async with self._lock:
            if self._closed:
                raise Closed("client closed")
            value = self._records.get(key)
            if value is not None:
                if value.deleted:
                    raise NotFound(value)
                return value.with_source("memory")
            disk = await asyncio.to_thread(self._disk.read, key)
            if self._closed:
                raise Closed("client closed")
            if disk is not None:
                self._records[key] = disk
                return disk
        raise Unavailable("no available server or cached configuration")

    async def close(self) -> None:
        self._closed = True
        self._generation += 1
        tasks = [sub.worker for sub in self._subscriptions.values() if sub.worker is not None]
        if self._watcher is not None:
            tasks.append(self._watcher)
        self._subscriptions.clear()
        pending = [task for task in tasks if task is not asyncio.current_task()]
        for task in pending:
            task.cancel()
        if pending:
            await asyncio.gather(*pending, return_exceptions=True)
        if self._ws is not None:
            await self._ws.close()
        if self._session is not None:
            await self._session.close()
        if self._nats is not None:
            await self._nats.close()
        # External get() callers may still be committing a cache transaction.
        # Wait for its ordering lock rather than letting writes escape shutdown.
        async with self._lock:
            pass

    async def subscribe(self, key: Key, callback: Callback) -> None:
        if not callable(callback):
            raise ValueError("callback is required")
        try:
            value = await self.get(key)
        except NotFound as error:
            value = error.snapshot
        async with self._lock:
            if self._closed:
                raise Closed("client closed")
            if key in self._subscriptions:
                raise ValueError("key already subscribed")
            sub = _Subscription(callback, asyncio.Queue(maxsize=1))
            self._subscriptions[key] = sub
            self._enqueue(sub, value if self._nats is None else self._records.get(key, value))
            sub.worker = asyncio.create_task(self._dispatch(key, sub))
            self._generation += 1
            self._wake.set()
            ws = self._ws
            if self._watcher is None:
                watch = self._watch if self._nats is None else self._poll
                self._watcher = asyncio.create_task(watch())
        if ws is not None:
            await ws.close()

    async def unsubscribe(self, key: Key) -> None:
        if self._nats is None:
            await self._transport()
        else:
            self._check_loop()
        async with self._lock:
            sub = self._subscriptions.pop(key, None)
            if sub is None:
                return
            self._generation += 1
            self._wake.set()
            ws = self._ws
        if sub.worker is not None and sub.worker is not asyncio.current_task():
            sub.worker.cancel()
            await asyncio.gather(sub.worker, return_exceptions=True)
        if ws is not None:
            await ws.close()

    def _enqueue(self, sub: _Subscription, value: Snapshot) -> None:
        if sub.last is not None and (
            sub.last.id,
            sub.last.version,
            sub.last.deleted,
            sub.last.rule_id,
            sub.last.beta,
            sub.last.content,
            sub.last.format,
        ) == (
            value.id,
            value.version,
            value.deleted,
            value.rule_id,
            value.beta,
            value.content,
            value.format,
        ):
            return
        sub.last = value
        if sub.pending.full():
            sub.pending.get_nowait()
        sub.pending.put_nowait(value)

    async def _dispatch(self, key: Key, sub: _Subscription) -> None:
        while not self._closed and self._subscriptions.get(key) is sub:
            value = await sub.pending.get()
            try:
                result: object
                if inspect.iscoroutinefunction(sub.callback):
                    result = sub.callback(value)
                else:
                    result = await asyncio.to_thread(sub.callback, value)
                if inspect.isawaitable(result):
                    await result
            except Exception as error:
                self._report(error)

    async def _poll(self) -> None:
        assert self._nats is not None
        while True:
            self._wake.clear()
            if not self._subscriptions:
                await self._wake.wait()
                continue
            try:
                await asyncio.wait_for(self._wake.wait(), self._nats.options.poll_interval)
                continue
            except asyncio.TimeoutError:
                pass
            for key, sub in tuple(self._subscriptions.items()):
                if self._subscriptions.get(key) is not sub:
                    continue
                try:
                    value = await self.get(key)
                except NotFound as error:
                    value = error.snapshot
                except Unavailable:
                    continue
                except (Unauthorized, Forbidden, TooLarge, BadRequest) as error:
                    self._report(error)
                    continue
                except Closed:
                    return
                async with self._lock:
                    if not self._closed and self._subscriptions.get(key) is sub:
                        # A concurrent Get may have already accepted a newer snapshot.
                        self._enqueue(sub, self._records.get(key, value))

    async def _watch(self) -> None:
        backoff = 0.5
        index = 0
        session = await self._transport()
        while not self._closed:
            async with self._lock:
                keys = tuple(self._subscriptions)
                generation = self._generation
                self._wake.clear()
            if not keys:
                await self._wake.wait()
                continue
            for _ in self._addresses:
                address = self._addresses[index % len(self._addresses)]
                index += 1
                token = ""
                try:
                    try:
                        token = await self._ensure_token()
                    except (Unauthorized, Forbidden, Unavailable) as error:
                        self._report(error)
                        break
                    headers = {"Authorization": f"Bearer {token}"} if token else {}
                    connected_at = asyncio.get_running_loop().time()
                    async with session.ws_connect(
                        address + "/api/client/watch",
                        params={"tags": self._tags},
                        headers=headers,
                        autoping=True,
                        max_msg_size=MAX_WIRE_BYTES,
                        timeout=aiohttp.ClientWSTimeout(ws_receive=35, ws_close=self._timeout),
                    ) as ws:
                        async with self._lock:
                            if self._closed or self._generation != generation:
                                break
                            self._ws = ws
                            for key in keys:
                                await ws.send_json({"op": "subscribe", "key": key.to_dict()})
                        async for message in ws:
                            if message.type != aiohttp.WSMsgType.TEXT:
                                break
                            value = Snapshot.from_dict(json.loads(message.data))
                            async with self._lock:
                                if (
                                    self._closed
                                    or self._generation != generation
                                    or self._ws is not ws
                                ):
                                    break
                                sub = self._subscriptions.get(value.key)
                                if sub is not None:
                                    accepted = await self._accept_locked(value)
                                    self._enqueue(sub, accepted)
                    if asyncio.get_running_loop().time() - connected_at >= 1:
                        backoff = 0.5
                    if self._generation != generation:
                        break
                except aiohttp.WSServerHandshakeError as error:
                    if error.status == 401:
                        self._clear_token(token)
                    continue
                except (aiohttp.ClientError, asyncio.TimeoutError, ValueError, OSError):
                    continue
                finally:
                    self._ws = None
            if self._closed:
                return
            if self._generation != generation:
                backoff = 0.5
                continue
            try:
                await asyncio.wait_for(
                    self._wake.wait(), min(30, backoff * random.uniform(0.8, 1.2))
                )
            except asyncio.TimeoutError:
                pass
            backoff = min(30, backoff * 2)

    async def __aenter__(self) -> "AsyncClient":
        if self._nats is None:
            await self._transport()
        else:
            self._check_loop()
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        traceback: TracebackType | None,
    ) -> None:
        await self.close()
