"""Optional NATS business configuration transport."""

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
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any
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
_KEY_TOKEN = re.compile(r"[A-Za-z0-9_-]{1,64}")
_CERT_PEM = re.compile(rb"-----BEGIN CERTIFICATE-----.*?-----END CERTIFICATE-----", re.S)


@dataclass(frozen=True)
class NATSOptions:
    user: str | None = None
    password: str | None = field(default=None, repr=False)
    # The request prefix carries the site, for example "confhub.client.v2.edge-01".
    # A read appends ".read.<namespace>.<group>", so the broker ACL decides which
    # configuration groups this identity may ask for.
    subject: str = "confhub.client.v2"
    poll_interval: float = 2.0
    tls: bool | None = field(default=None, kw_only=True)
    ca_file: str | os.PathLike[str] | None = field(default=None, kw_only=True)
    cert_file: str | os.PathLike[str] | None = field(default=None, kw_only=True)
    key_file: str | os.PathLike[str] | None = field(default=None, repr=False, kw_only=True)

    @property
    def reply_prefix(self) -> str:
        return self.subject.replace("confhub.client", "confhub.reply", 1)

    def request_subject(self, key: Key) -> str:
        return f"{self.subject}.read.{key.namespace}.{key.group}"

    def reply_subject(self, key: Key, nonce: str) -> str:
        return f"{self.reply_prefix}.read.{key.namespace}.{key.group}.{nonce}"

    def __post_init__(self) -> None:
        if self.user == "" and self.password == "":
            object.__setattr__(self, "user", None)
            object.__setattr__(self, "password", None)
        for name in ("user", "password"):
            value = getattr(self, name)
            if value is not None and (not isinstance(value, str) or not value.strip()):
                raise ValueError(f"NATS {name} must be nonblank")
        if (self.user is None) != (self.password is None):
            raise ValueError("NATS user and password must be provided together")
        if self.tls is not None and not isinstance(self.tls, bool):
            raise ValueError("NATS tls must be a boolean")
        if (self.cert_file is None) != (self.key_file is None):
            raise ValueError("NATS cert_file and key_file must be provided together")
        if self.tls is False and self._has_tls_files:
            raise ValueError("NATS tls=False conflicts with TLS files")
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

    @property
    def _has_tls_files(self) -> bool:
        return self.ca_file is not None or self.cert_file is not None


def _tls_enabled(addresses: Sequence[str], options: NATSOptions) -> bool:
    schemes: set[str] = set()
    for address in addresses:
        message = "NATS addresses must be explicit nats:// or tls:// URLs without user information"
        try:
            parsed = urlsplit(address)
            port = parsed.port
        except ValueError:
            raise ValueError(message) from None
        if (
            not address.startswith(("nats://", "tls://"))
            or not parsed.hostname
            or port == 0
            or parsed.netloc.endswith(":")
            or parsed.username is not None
            or parsed.path not in ("", "/")
            or any(c.isspace() or ord(c) < 32 or ord(c) == 127 for c in address)
            or any(c in address for c in ",?#\\")
        ):
            raise ValueError(message)
        schemes.add(parsed.scheme)
    explicit_tls = bool(options.tls or options._has_tls_files)
    if options.tls is False and "tls" in schemes:
        raise ValueError("NATS tls=False conflicts with tls:// addresses")
    if len(schemes) > 1 and not explicit_tls:
        raise ValueError("mixed NATS address schemes require tls=True or TLS files")
    return explicit_tls or "tls" in schemes


def _verified_tls(options: NATSOptions) -> tuple[ssl.SSLContext, str | None]:
    context = ssl.create_default_context(cafile=options.ca_file)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    if options.cert_file is None or options.key_file is None:
        return context, None
    # Load and fingerprint the same public certificate, including during rotation.
    chain = _CERT_PEM.findall(Path(options.cert_file).read_bytes())
    if not chain:
        raise ValueError("NATS client certificate must be PEM")
    fingerprint = hashlib.sha256(ssl.PEM_cert_to_DER_cert(chain[0].decode("ascii"))).hexdigest()
    with tempfile.TemporaryDirectory(prefix="confhub-nats-") as directory:
        cert_file = Path(directory) / "cert.pem"
        cert_file.write_bytes(b"\n".join(chain) + b"\n")
        # The key is never copied. Suppress interactive password prompts.
        context.load_cert_chain(cert_file, options.key_file, password=b"")
    return context, fingerprint


class NATSTransport:
    def __init__(
        self,
        addresses: Sequence[str],
        options: NATSOptions,
        timeout: float,
    ) -> None:
        use_tls = _tls_enabled(addresses, options)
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

        self._tls: ssl.SSLContext | None
        self._tls, cert_fingerprint = _verified_tls(options) if use_tls else (None, None)
        self.cache_identity = json.dumps(
            ["nats-v2", options.subject, options.user, use_tls, cert_fingerprint]
        )

        class ConfiguredClient(Client):
            async def _process_info(
                self, info: dict[str, Any], initial_connection: bool = False
            ) -> None:
                # Do not allow the broker to change the configured transport mode
                # or supply new endpoints, including over verified TLS.
                if initial_connection and not use_tls and info.get("tls_required"):
                    raise Error(
                        "NATS broker requires TLS but the client is configured for plaintext"
                    )
                filtered = {key: value for key, value in info.items() if key != "connect_urls"}
                await super()._process_info(filtered, initial_connection=initial_connection)

        self._factory = ConfiguredClient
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
            # Broker errors may contain arbitrary peer-provided text.
            logging.getLogger("nats.aio.client").error("NATS connection or protocol error")

    def _raise_broker_denial(self, error: Exception) -> None:
        denial = self._classify_broker_denial(error) or self._broker_denial
        # nats-py can close on an async authorization violation without calling error_cb.
        if denial is None and self._connection is not None and self._connection.is_closed:
            if isinstance(self._connection.last_error, self._authorization_errors):
                denial = Unauthorized
        if denial is not None:
            raise denial("NATS broker denied authentication or access") from None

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
                await connection.connect(
                    servers=list(self._addresses),
                    user=self.options.user,
                    password=self.options.password,
                    # nats-py treats a supplied context as a TLS requirement for the entire pool.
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
        # shared _INBOX: ACLs allow each user to receive only authorized replies.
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
            raise Unavailable("NATS configuration request failed") from None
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
