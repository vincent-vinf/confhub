"""Optional, mutually authenticated NATS business configuration transport."""

import asyncio
import hashlib
import json
import math
import os
import re
import ssl
import tempfile
import uuid
from collections.abc import Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING
from urllib.parse import urlsplit

from .types import (
    MAX_WIRE_BYTES,
    Closed,
    Forbidden,
    Key,
    Snapshot,
    Unauthorized,
    Unavailable,
)

if TYPE_CHECKING:
    from nats.aio.client import Client as NATSClient

_CHUNK_BYTES = 32 << 10
_FRAME_HEADER_BYTES = 5  # marker + uint32 big-endian byte offset
_REPLY_SUBJECT_BYTES = 192
_INBOX_SUFFIX_BYTES = 1 + 32  # dot and UUID hex
_CERT_PEM = re.compile(rb"-----BEGIN CERTIFICATE-----.*?-----END CERTIFICATE-----", re.S)


@dataclass(frozen=True)
class NATSOptions:
    ca_file: str | os.PathLike[str]
    cert_file: str | os.PathLike[str]
    key_file: str | os.PathLike[str]
    inbox_prefix: str
    subject: str = "confhub.client.v1.get"
    poll_interval: float = 2.0

    @property
    def request_subject(self) -> str:
        return f"{self.subject}.{self.inbox_prefix.removeprefix('_INBOX.')}"

    def __post_init__(self) -> None:
        if not re.fullmatch(r"_INBOX\.[A-Za-z0-9_-]+", self.inbox_prefix):
            raise ValueError("NATS inbox prefix must be _INBOX.<single literal token>")
        if len(self.inbox_prefix) + _INBOX_SUFFIX_BYTES > _REPLY_SUBJECT_BYTES:
            raise ValueError("NATS inbox prefix is too long for a reply subject")
        if (
            len(self.subject) > 128
            or self.subject.startswith("_INBOX.")
            or not re.fullmatch(r"[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*", self.subject)
        ):
            raise ValueError("NATS subject must be a literal request subject of at most 128 bytes")
        if not math.isfinite(self.poll_interval) or self.poll_interval < 0.1:
            raise ValueError("NATS poll_interval must be at least 0.1 seconds")


def validate_addresses(addresses: Sequence[str]) -> None:
    for address in addresses:
        parsed = urlsplit(address)
        if (
            not address.startswith("tls://")
            or not parsed.hostname
            or parsed.port == 0
            or parsed.netloc.endswith(":")
            or parsed.username is not None
            or parsed.path not in ("", "/")
            or any(c.isspace() or ord(c) < 32 or ord(c) == 127 for c in address)
            or any(c in address for c in ",?#\\")
        ):
            raise ValueError("NATS addresses must be explicit tls:// URLs without user information")


class NATSTransport:
    def __init__(
        self,
        addresses: Sequence[str],
        options: NATSOptions,
        timeout: float,
        credentials: tuple[str, str] | None = None,
    ) -> None:
        try:
            from nats.aio.client import Client
            from nats.errors import Error
        except ImportError as exc:
            raise ImportError("NATS transport requires confhub-sdk[nats]") from exc

        # Unlike create_default_context(), this starts without system trust roots.
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        context.minimum_version = ssl.TLSVersion.TLSv1_2
        context.load_verify_locations(cafile=os.fspath(options.ca_file))
        # Load and fingerprint the same certificate bytes, even if the original
        # path is atomically replaced during certificate rotation.
        chain = _CERT_PEM.findall(Path(options.cert_file).read_bytes())
        if not chain:
            raise ValueError("NATS client certificate must be PEM")
        self.cert_fingerprint = hashlib.sha256(
            ssl.PEM_cert_to_DER_cert(chain[0].decode("ascii"))
        ).hexdigest()
        with tempfile.TemporaryDirectory(prefix="confhub-nats-") as directory:
            cert_file = Path(directory) / "cert.pem"
            cert_file.write_bytes(b"\n".join(chain) + b"\n")
            # Copy only the public certificate chain and suppress password prompts.
            context.load_cert_chain(os.fspath(cert_file), os.fspath(options.key_file), password=b"")
        self._tls = context
        self._factory = Client
        self._transport_error = Error
        self._connection: NATSClient | None = None
        self._connect_lock = asyncio.Lock()
        self._active: set[asyncio.Task[Snapshot]] = set()
        self._closed = False
        self._addresses = tuple(addresses)
        self._timeout = timeout
        self._credentials = credentials
        self.options = options

    async def _connect(self) -> "NATSClient":
        async with self._connect_lock:
            if self._closed:
                raise Closed("client closed")
            if self._connection is not None and not self._connection.is_closed:
                if not self._connection.is_connected:
                    raise Unavailable("NATS reconnecting")
                return self._connection

            connection = self._factory()
            try:
                # nats-py >=2.17 retains mandatory TLS across reconnects and
                # ignores discovery addresses from the pre-TLS INFO greeting.
                await connection.connect(
                    servers=list(self._addresses),
                    tls=self._tls,
                    inbox_prefix=self.options.inbox_prefix,
                    allow_reconnect=True,
                    connect_timeout=math.ceil(self._timeout),
                )
            except BaseException:
                await self._close_connection(connection)
                raise
            self._connection = connection
            return connection

    async def _receive(self, key: Key, tags: str, deadline: float) -> Snapshot:
        connection = await self._connect()
        inbox = f"{self.options.inbox_prefix}.{uuid.uuid4().hex}"
        payload = {"key": key.to_dict(), "tags": json.loads(tags)}
        if self._credentials is not None:
            payload["username"], payload["password"] = self._credentials
        request = json.dumps(payload).encode()
        subscription = await connection.subscribe(
            inbox, pending_msgs_limit=65536, pending_bytes_limit=2 * MAX_WIRE_BYTES
        )
        try:
            # SUB and PUB are buffered in order on the same connection.
            await connection.publish(self.options.request_subject, request, reply=inbox)
            raw = bytearray()
            while True:
                if self._closed:
                    raise Closed("client closed")
                remaining = deadline - asyncio.get_running_loop().time()
                if remaining <= 0:
                    raise asyncio.TimeoutError
                message = await subscription.next_msg(timeout=remaining)
                chunk = message.data
                marker = chunk[:1]
                if chunk == b"A":
                    raise Unauthorized("client authentication required")
                if chunk == b"D":
                    raise Forbidden("configuration access denied")
                if chunk == b"E":
                    raise Unavailable("NATS configuration unavailable")
                if (
                    not _FRAME_HEADER_BYTES <= len(chunk) <= _CHUNK_BYTES
                    or marker not in (b"C", b"F")
                    or (marker == b"C" and len(chunk) == _FRAME_HEADER_BYTES)
                ):
                    raise Unavailable("invalid NATS configuration response frame")
                if int.from_bytes(chunk[1:_FRAME_HEADER_BYTES], "big") != len(raw):
                    raise Unavailable("invalid NATS configuration response offset")
                if len(raw) + len(chunk) - _FRAME_HEADER_BYTES > MAX_WIRE_BYTES:
                    raise Unavailable("NATS configuration response too large")
                raw.extend(chunk[_FRAME_HEADER_BYTES:])
                if marker == b"F":
                    value = Snapshot.from_dict(json.loads(raw))
                    if value.key != key:
                        raise Unavailable("NATS configuration response key mismatch")
                    return value
        finally:
            try:
                await subscription.unsubscribe()
            except self._transport_error:
                pass  # The connection may have closed during the request.

    async def get(self, key: Key, tags: str) -> Snapshot:
        if self._closed:
            raise Closed("client closed")
        deadline = asyncio.get_running_loop().time() + self._timeout
        task = asyncio.create_task(self._receive(key, tags, deadline))
        self._active.add(task)
        try:
            return await asyncio.wait_for(task, self._timeout)
        except asyncio.CancelledError:
            if self._closed:
                raise Closed("client closed") from None
            raise
        except (
            self._transport_error,
            OSError,
            ValueError,
            RecursionError,
            asyncio.TimeoutError,
        ) as exc:
            raise Unavailable("NATS configuration request failed") from exc
        finally:
            self._active.discard(task)

    async def close(self) -> None:
        self._closed = True
        active = tuple(self._active)
        for task in active:
            task.cancel()
        if active:
            await asyncio.gather(*active, return_exceptions=True)
        if self._connection is not None and not self._connection.is_closed:
            await self._close_connection(self._connection)

    async def _close_connection(self, connection: "NATSClient") -> None:
        try:
            await connection.close()
        except (self._transport_error, OSError):
            pass  # A dead socket may fail while flushing pending commands.
