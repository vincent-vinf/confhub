"""Optional, mutually authenticated NATS business configuration transport."""

import asyncio
import hashlib
import json
import logging
import math
import os
import re
import secrets
import ssl
import tempfile
from collections.abc import Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING
from urllib.parse import urlsplit

from .types import (
    BadRequest,
    Closed,
    Forbidden,
    Key,
    Snapshot,
    TooLarge,
    Unauthorized,
    Unavailable,
)

if TYPE_CHECKING:
    from nats.aio.client import Client as NATSClient

_MAX_REQUEST_BYTES = 256 << 10
_REPLY_ERRORS = {
    "unauthorized": (Unauthorized, "client authentication required"),
    "forbidden": (Forbidden, "configuration access denied"),
    "too_large": (TooLarge, "NATS configuration request or response too large"),
    "bad_request": (BadRequest, "invalid NATS configuration request"),
    "unavailable": (Unavailable, "NATS configuration unavailable"),
}
_CERT_PEM = re.compile(rb"-----BEGIN CERTIFICATE-----.*?-----END CERTIFICATE-----", re.S)


_KEY_TOKEN = re.compile(r"[A-Za-z0-9_-]{1,64}")


@dataclass(frozen=True)
class NATSOptions:
    ca_file: str | os.PathLike[str]
    cert_file: str | os.PathLike[str]
    key_file: str | os.PathLike[str]
    # The request prefix carries the site, for example "confhub.client.v2.edge-01".
    # A read appends ".read.<namespace>.<group>", so the broker ACL decides which
    # configuration groups this identity may ask for.
    subject: str = "confhub.client.v2"
    poll_interval: float = 2.0

    @property
    def reply_prefix(self) -> str:
        return self.subject.replace("confhub.client", "confhub.reply", 1)

    def request_subject(self, key: Key) -> str:
        return f"{self.subject}.read.{key.namespace}.{key.group}"

    def reply_subject(self, key: Key, nonce: str) -> str:
        return f"{self.reply_prefix}.read.{key.namespace}.{key.group}.{nonce}"

    def __post_init__(self) -> None:
        if (
            len(self.subject) > 128
            or self.subject.startswith("_INBOX.")
            or not re.fullmatch(r"[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*", self.subject)
        ):
            raise ValueError("NATS subject must be a literal request subject of at most 128 bytes")
        if not self.subject.startswith("confhub.client"):
            raise ValueError('NATS subject must start with "confhub.client"')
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
    ) -> None:
        try:
            from nats.aio.client import Client
            from nats.errors import (
                AuthenticationExpiredError,
                AuthorizationError,
                Error,
                MaxPayloadError,
            )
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
        self._authorization_errors = (AuthorizationError, AuthenticationExpiredError)
        self._broker_denial: type[Unauthorized] | type[Forbidden] | None = None
        self._max_payload_error = MaxPayloadError
        self._connection: NATSClient | None = None
        self._connect_lock = asyncio.Lock()
        self._active: set[asyncio.Task[Snapshot]] = set()
        self._closed = False
        self._addresses = tuple(addresses)
        self._timeout = timeout
        self.options = options

    def _classify_broker_denial(
        self, error: Exception | None
    ) -> type[Unauthorized] | type[Forbidden] | None:
        if isinstance(error, self._authorization_errors):
            return Unauthorized
        if isinstance(error, self._transport_error):
            # nats-py reports CONNECT rejections and async ACL violations as generic Error.
            message = str(error).lower().removeprefix("nats: ").strip("'\"")
            if message in (
                "authorization violation",
                "authentication violation",
                "authentication expired",
            ):
                return Unauthorized
            if message.startswith("permissions violation for "):
                # This connection is dedicated to the app request subject and reply inbox.
                return Forbidden
        return None

    async def _broker_error(self, error: Exception) -> None:
        denial = self._classify_broker_denial(error)
        if denial is not None:
            self._broker_denial = denial
        else:
            logging.getLogger("nats.aio.client").error("nats: encountered error", exc_info=error)

    def _raise_broker_denial(self, error: Exception) -> None:
        denial = self._classify_broker_denial(error) or self._broker_denial
        # nats-py can close on an async authorization violation without calling error_cb.
        if denial is None and self._connection is not None and self._connection.is_closed:
            if isinstance(self._connection.last_error, self._authorization_errors):
                denial = Unauthorized
        if denial is not None:
            raise denial("NATS broker denied authentication or access") from error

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
                    allow_reconnect=True,
                    connect_timeout=math.ceil(self._timeout),
                    error_cb=self._broker_error,
                )
            except BaseException:
                await self._close_connection(connection)
                raise
            self._connection = connection
            return connection

    async def _receive(self, key: Key, tags: str, deadline: float) -> Snapshot:
        if not _KEY_TOKEN.fullmatch(key.namespace) or not _KEY_TOKEN.fullmatch(key.group):
            raise BadRequest("namespace and group must each be one subject token")
        # The subject fixes the group; the body names the configuration inside it.
        payload = {"op": "get", "data_id": key.name, "tags": json.loads(tags)}
        request = json.dumps(payload, separators=(",", ":")).encode()
        if len(request) > _MAX_REQUEST_BYTES:
            raise TooLarge("NATS configuration request too large")
        connection = await self._connect()
        max_payload = getattr(connection, "max_payload", None)
        limit = max_payload if isinstance(max_payload, int) and max_payload > 0 else 0
        if limit and len(request) > limit:
            raise TooLarge("NATS configuration request exceeds broker max payload")
        remaining = deadline - asyncio.get_running_loop().time()
        if remaining <= 0:
            raise asyncio.TimeoutError
        # Subscribe to a reply inside the same group instead of the connection's
        # shared _INBOX: a certificate that may read a group may also read its
        # replies, and no other certificate can subscribe to them.
        reply_subject = self.options.reply_subject(key, secrets.token_hex(12))
        subscription = await connection.subscribe(reply_subject)
        try:
            await connection.publish(self.options.request_subject(key), request, reply=reply_subject)
            await connection.flush()
            message = await subscription.next_msg(timeout=remaining)
        finally:
            await subscription.unsubscribe()
        self._broker_denial = None  # A reply proves that both sides of the broker ACL allowed it.
        if limit and len(message.data) > limit:
            raise TooLarge("NATS configuration response too large")
        reply = json.loads(message.data.decode())
        status = reply.get("status") if isinstance(reply, dict) else None
        if status != "ok":
            if isinstance(status, str) and status in _REPLY_ERRORS:
                error_type, description = _REPLY_ERRORS[status]
                raise error_type(description)
            raise Unavailable("invalid NATS configuration response status")
        value = Snapshot.from_dict(reply.get("snapshot"))
        if value.key != key:
            raise Unavailable("NATS configuration response key mismatch")
        return value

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
        except self._max_payload_error as exc:
            raise TooLarge("NATS configuration request exceeds broker max payload") from exc
        except (
            self._transport_error,
            OSError,
            ValueError,
            RecursionError,
            asyncio.TimeoutError,
            Unavailable,
        ) as exc:
            self._raise_broker_denial(exc)
            if isinstance(exc, Unavailable):
                raise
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
