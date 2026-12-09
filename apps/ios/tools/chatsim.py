#!/usr/bin/env python3
"""chatsim — a deterministic stand-in for the Memory gateway's chat surface.

Why this exists: the two chat bugs we keep hitting (a turn reported as failed
when the socket dies, and the conversation-events stream failing to resync)
only appear when the network misbehaves at a particular moment. A real
deployment cannot be told "drop this socket after the third token", so the
inner dev loop runs the *real app* against this instead.

    python3 chatsim.py --port 8788 --scenario drop-after-3

Endpoints the app needs (anything else answers 404 and is logged, so a missing
one is visible rather than silent):

    POST /api/chat                          the turn stream (SSE)
    GET  /api/conversations/<id>/events     run facts (SSE)
    GET  /api/conversations/<id>/history    recorded transcript (empty)
    GET  /api/agents                        [] — agent lookup stays unresolved
    GET  /api/session?room=...              empty session detail
    GET  /api/sessions                      []
    GET  /api/project/config                {}
    POST /api/token                         fake LiveKit grant (voice path)

Control surface (not part of the gateway — used by the dev loop and tests):

    GET  /__scenario      current scenario JSON
    POST /__scenario      replace it live: no restart, no app rebuild
    GET  /__timeline      every frame written this run, in order
    POST /__reset         clear the timeline
    GET  /__health        "ok" once the port is bound

Scenarios are data, so tuning a drop costs a JSON edit and a relaunch:

    {"chat":   {"mode": "drop_after", "frames": 3},
     "events": {"mode": "healthy"}}

chat modes:
    healthy                 full reply, then `done`
    drop_after              `frames` token frames, then a clean close: the body
                            ends with no `done`, which is what a lost network,
                            a sleeping phone or an upstream timeout looks like
    reset_after             as `drop_after`, but with a TCP RST (a killed
                            peer); already-queued bytes may be discarded
    drop_before_first_frame headers, then reset before any frame
    blackhole               silence for `seconds`, then reset (screen-lock analogue)
    stall                   keepalive comments for `seconds` (a slow link, not a drop)
    fail                    an `error` frame, then a clean close

events modes:
    healthy                 the run's current facts on connect, then more as
                            the turn progresses (working -> done)
    drop_after              `frames` frames (the connect frame counts), then a
                            clean close; the client must reconnect
    blackhole               silence for `seconds`, then reset
    silent                  headers and the connect frame, then nothing at all:
                            the client's 60 s idle timeout is what must recover
    facts                   overrides the facts the connect frame carries, so a
                            test need not race a live turn
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import socket
import struct
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

# The running process reports this on /__health so the dev loop can tell a
# stale server from the file it just synced, and restart it instead of serving
# yesterday's behaviour under today's scenario.
SOURCE_HASH = "unknown"

# The reply is split into fixed chunks so `drop_after: N` means the same thing
# on every run.
REPLY_CHUNKS = [
    "Hello ",
    "from ",
    "chatsim. ",
    "This ",
    "reply ",
    "is ",
    "deterministic.",
]

SCENARIOS: dict[str, dict] = {
    "healthy": {"chat": {"mode": "healthy"}, "events": {"mode": "healthy"}},
    "drop-after-3": {"chat": {"mode": "drop_after", "frames": 3}, "events": {"mode": "healthy"}},
    "reset-after-3": {"chat": {"mode": "reset_after", "frames": 3}, "events": {"mode": "healthy"}},
    "drop-before-first-frame": {
        "chat": {"mode": "drop_before_first_frame"},
        "events": {"mode": "healthy"},
    },
    "sleep-45": {"chat": {"mode": "blackhole", "seconds": 45}, "events": {"mode": "blackhole", "seconds": 45}},
    "stall-30": {"chat": {"mode": "stall", "seconds": 30}, "events": {"mode": "silent"}},
    "server-fail": {"chat": {"mode": "fail"}, "events": {"mode": "healthy"}},
    "events-drop-2": {"chat": {"mode": "healthy"}, "events": {"mode": "drop_after", "frames": 2}},
    "events-silent": {"chat": {"mode": "healthy"}, "events": {"mode": "silent"}},
}


class State:
    """Shared, lock-guarded server state: scenario, timeline and subscribers."""

    def __init__(self, scenario: dict):
        self.lock = threading.Lock()
        self.scenario = scenario
        self.timeline: list[dict] = []
        self.subscribers: list[EventSink] = []
        self.run_status: str | None = None
        self.run_id = "run-sim-1"
        self.turn_count = 0

    def set_scenario(self, scenario: dict) -> None:
        with self.lock:
            self.scenario = scenario

    def record(self, side: str, event: str, **detail) -> None:
        entry = {"t": round(time.time(), 3), "side": side, "event": event}
        if detail:
            entry["detail"] = detail
        with self.lock:
            self.timeline.append(entry)

    def facts(self) -> dict:
        with self.lock:
            return {
                "runId": self.run_id,
                "runStatus": self.run_status,
                "bucket": "working" if self.run_status in {"submitted", "working"} else None,
            }

    def connect_frame(self) -> dict:
        """The frame the gateway sends the moment an events stream connects:
        the conversation's current run facts, or the fieldless frame when there
        is no run yet (which the client drops)."""
        with self.lock:
            if self.run_status is None:
                return {"type": "refresh"}
            return {
                "type": "refresh",
                "runId": self.run_id,
                "runStatus": self.run_status,
                "bucket": "working" if self.run_status in {"submitted", "working"} else "done",
            }

    def publish(self, frame: dict) -> None:
        with self.lock:
            sinks = list(self.subscribers)
        for sink in sinks:
            sink.put(frame)

    def subscribe(self, sink: "EventSink") -> None:
        with self.lock:
            self.subscribers.append(sink)

    def unsubscribe(self, sink: "EventSink") -> None:
        with self.lock:
            if sink in self.subscribers:
                self.subscribers.remove(sink)


CHAT_MODES = {
    "healthy",
    "drop_after",
    "reset_after",
    "drop_before_first_frame",
    "blackhole",
    "stall",
    "fail",
}
EVENT_MODES = {"healthy", "drop_after", "blackhole", "silent"}


def validate_scenario(scenario: dict) -> str | None:
    """Reject a scenario that would otherwise run as something else.

    A typo'd mode or a mangled body used to fall back to `healthy`, which makes
    a failing test look like a broken app. Silence is the expensive outcome
    here; a 400 is cheap.
    """
    for side, modes in (("chat", CHAT_MODES), ("events", EVENT_MODES)):
        settings = scenario.get(side)
        if settings is None:
            continue
        if not isinstance(settings, dict):
            return f"{side} must be an object"
        mode = settings.get("mode")
        if mode is None:
            continue
        if mode not in modes:
            return f"unknown {side} mode {mode!r}; expected one of {sorted(modes)}"
    return None


class EventSink:
    """A queue of frames waiting for one events-stream connection."""

    def __init__(self):
        self.cond = threading.Condition()
        self.frames: list[dict] = []
        self.closed = False

    def put(self, frame: dict) -> None:
        with self.cond:
            self.frames.append(frame)
            self.cond.notify_all()

    def close(self) -> None:
        with self.cond:
            self.closed = True
            self.cond.notify_all()

    def next_frame(self, timeout: float) -> dict | None:
        deadline = time.monotonic() + timeout
        with self.cond:
            while not self.frames and not self.closed:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return None
                self.cond.wait(remaining)
            if self.frames:
                return self.frames.pop(0)
            return None


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "chatsim/1"

    # -- plumbing ---------------------------------------------------------

    @property
    def state(self) -> State:
        return self.server.state  # type: ignore[attr-defined]

    def log_message(self, fmt: str, *args) -> None:  # quieter than the default
        sys.stderr.write("[chatsim] %s\n" % (fmt % args))

    def _json(self, status: int, payload) -> None:
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(body)
        self.close_connection = True

    def _start_sse(self) -> None:
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream; charset=utf-8")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Transfer-Encoding", "chunked")
        self.send_header("Connection", "close")
        self.end_headers()
        self.close_connection = True

    def _chunk(self, payload: bytes) -> None:
        self.wfile.write(b"%X\r\n" % len(payload) + payload + b"\r\n")
        self.wfile.flush()

    def _frame(self, frame: dict) -> None:
        self._chunk(b"data: " + json.dumps(frame).encode() + b"\n\n")

    def _comment(self, text: str = "ping") -> None:
        self._chunk(b": " + text.encode() + b"\n\n")

    def _end_stream(self) -> None:
        # Terminating chunk: a clean end of the SSE body.
        self.wfile.write(b"0\r\n\r\n")
        self.wfile.flush()

    def _finish(self, why: str) -> None:
        """Close the connection cleanly without a terminal frame.

        This is what a dropped network, a sleeping phone or a load balancer
        timeout looks like to the client: the body ends, no `done` ever comes.
        Queued bytes are delivered before the FIN, unlike a reset.
        """
        self.state.record("conn", "close", reason=why)
        self.close_connection = True
        try:
            self.connection.shutdown(socket.SHUT_WR)
        except OSError:
            pass
        try:
            self.connection.close()
        except OSError:
            pass

    def _reset(self, why: str) -> None:
        """Drop the connection with a TCP RST, the way a killed socket looks."""
        self.state.record("conn", "reset", reason=why)
        try:
            self.connection.setsockopt(
                socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0)
            )
        except OSError:
            pass
        self.close_connection = True
        try:
            self.connection.close()
        except OSError:
            pass

    def _body(self) -> dict | None:
        """The request body as a JSON object, or `None` when it is not one.

        `None` is distinct from `{}` on purpose: a control request with a
        typo'd body must be refused, not silently treated as "no scenario".
        """
        length = int(self.headers.get("Content-Length") or 0)
        if not length:
            return {}
        try:
            body = json.loads(self.rfile.read(length) or b"{}")
        except ValueError as error:
            self.state.record("control", "bad_json", error=str(error))
            return None
        if not isinstance(body, dict):
            self.state.record("control", "bad_json", error="body is not an object")
            return None
        return body

    # -- routing ----------------------------------------------------------

    def do_GET(self) -> None:  # noqa: N802 (BaseHTTPRequestHandler API)
        url = urlparse(self.path)
        path, query = url.path, parse_qs(url.query)
        self.state.record("http", "request", method="GET", path=path)

        if path == "/__health":
            return self._json(200, {"ok": True, "pid": os.getpid(), "source": SOURCE_HASH})
        if path == "/__scenario":
            with self.state.lock:
                return self._json(200, self.state.scenario)
        if path == "/__timeline":
            with self.state.lock:
                return self._json(200, {"timeline": self.state.timeline})
        if path == "/api/agents":
            # One agent: the picker needs an entry before it will open a chat.
            return self._json(
                200,
                [
                    {
                        "id": "agent-chatsim",
                        "name": "alfred",
                        "toolCount": 0,
                        "isDefault": True,
                        "enabled": True,
                        "description": "chatsim agent",
                        "uiConfig": {"icon": "sparkles"},
                    }
                ],
            )
        if path == "/api/sessions":
            return self._json(200, [])
        if path == "/api/project/config":
            return self._json(200, {})
        if path == "/api/session":
            room = (query.get("room") or [""])[0]
            return self._json(
                200,
                {
                    "room": room,
                    "conversation_id": room,
                    "agent_definition_id": None,
                    "title": None,
                    "records": [],
                    "pending_approvals": [],
                },
            )
        if path.startswith("/api/conversations/") and path.endswith("/history"):
            conversation = path.split("/")[3]
            return self._json(
                200, {"conversation_id": conversation, "items": [], "pending_approvals": []}
            )
        if path.startswith("/api/conversations/") and path.endswith("/events"):
            conversation = path.split("/")[3]
            return self._events(conversation)
        return self._json(404, {"error": f"chatsim has no route for GET {path}"})

    def do_POST(self) -> None:  # noqa: N802
        url = urlparse(self.path)
        path = url.path
        body = self._body()
        self.state.record("http", "request", method="POST", path=path)
        if body is None:
            return self._json(400, {"error": "request body must be a JSON object"})

        if path == "/__scenario":
            problem = validate_scenario(body)
            if problem is not None:
                self.state.record("control", "rejected", error=problem)
                return self._json(400, {"error": problem})
            self.state.set_scenario(body)
            self.state.record("control", "scenario", scenario=body)
            return self._json(200, {"scenario": body})
        if path == "/__reset":
            with self.state.lock:
                self.state.timeline.clear()
            return self._json(200, {"ok": True})
        if path == "/api/token":
            return self._json(
                200,
                {
                    "token": "chatsim-livekit-token",
                    "url": "ws://127.0.0.1:7880",
                    "room": "chatsim",
                },
            )
        if path == "/api/chat":
            return self._chat(body)
        return self._json(404, {"error": f"chatsim has no route for POST {path}"})

    # -- the turn stream --------------------------------------------------

    def _chat(self, body: dict) -> None:
        chat = (self.state.scenario.get("chat") or {})
        mode = chat.get("mode", "healthy")
        delay = float(chat.get("delay_ms", 120)) / 1000.0
        conversation = body.get("conversationId") or body.get("conversation_id") or "conv-sim"

        with self.state.lock:
            self.state.turn_count += 1
            self.state.run_status = "working"
        self.state.record("chat", "turn_start", mode=mode, conversation=conversation)
        # The real gateway publishes run facts out of band; mirror that so the
        # events stream exercises its real path.
        self.state.publish(
            {"type": "refresh", "runId": self.state.run_id, "runStatus": "working", "bucket": "working"}
        )

        self._start_sse()

        if mode == "drop_before_first_frame":
            self.state.record("chat", "dropped", after_frames=0)
            return self._reset("drop_before_first_frame")

        self._frame({"type": "meta", "conversationId": conversation, "runId": self.state.run_id})
        self.state.record("chat", "frame", type="meta")

        if mode == "blackhole":
            time.sleep(float(chat.get("seconds", 45)))
            return self._reset("blackhole")
        if mode == "stall":
            deadline = time.monotonic() + float(chat.get("seconds", 30))
            while time.monotonic() < deadline:
                time.sleep(5)
                self._comment()
            mode = "healthy"

        if mode == "fail":
            self._frame({"type": "error", "error": chat.get("message", "chatsim induced failure")})
            self.state.record("chat", "frame", type="error")
            self._end_stream()
            with self.state.lock:
                self.state.run_status = "failed"
            self.state.publish(
                {"type": "refresh", "runId": self.state.run_id, "runStatus": "failed", "bucket": "done"}
            )
            return

        limit = len(REPLY_CHUNKS)
        drop = mode in {"drop_after", "reset_after"}
        if drop:
            limit = int(chat.get("frames", 3))

        for index, chunk in enumerate(REPLY_CHUNKS[:limit]):
            time.sleep(delay)
            self._frame({"type": "token", "token": chunk})
            self.state.record("chat", "frame", type="token", index=index)
            if drop and index + 1 >= limit:
                self.state.record("chat", "dropped", after_frames=index + 1)
                if mode == "reset_after":
                    return self._reset(f"reset_after {index + 1}")
                return self._finish(f"drop_after {index + 1}")

        self._frame({"type": "done"})
        self.state.record("chat", "frame", type="done")
        self._end_stream()
        with self.state.lock:
            self.state.run_status = "completed"
        self.state.publish(
            {"type": "refresh", "runId": self.state.run_id, "runStatus": "completed", "bucket": "done"}
        )
        self.state.publish({"type": "refresh"})  # fieldless: run finished

    # -- the events stream ------------------------------------------------

    def _events(self, conversation: str) -> None:
        events = (self.state.scenario.get("events") or {})
        mode = events.get("mode", "healthy")
        self.state.record("events", "connect", conversation=conversation, mode=mode)
        self._start_sse()

        sink = EventSink()
        self.state.subscribe(sink)
        # The gateway opens every connection with the conversation's *current*
        # run facts; with no run yet that is the fieldless frame the app drops.
        # `events.facts` pins them so a test does not have to race a live turn.
        connect_frame = events.get("facts")
        if connect_frame is not None:
            connect_frame = {"type": "refresh", **connect_frame}
        else:
            connect_frame = self.state.connect_frame()
        try:
            self._frame(connect_frame)
            self.state.record(
                "events", "frame", type="refresh", bare="runStatus" not in connect_frame
            )
            sent = 1  # the connect frame counts toward `frames`
            limit = int(events.get("frames", 0))
            if mode == "blackhole":
                time.sleep(float(events.get("seconds", 45)))
                self.state.record("events", "dropped", reason="blackhole")
                return self._reset("events blackhole")

            # `silent` sends no comment heartbeat, so nothing on the wire tells
            # the client the connection is alive: only its idle timeout can.
            heartbeat = mode != "silent"
            noted_idle = False
            while True:
                if mode == "drop_after" and sent >= limit:
                    self.state.record("events", "dropped", after_frames=sent)
                    return self._finish("events drop_after")
                frame = sink.next_frame(5)
                if frame is None:
                    if heartbeat:
                        self._comment()  # the gateway's 25 s ping
                    elif not noted_idle:
                        noted_idle = True
                        self.state.record("events", "idle")
                    continue
                self._frame(frame)
                sent += 1
                self.state.record("events", "frame", type=frame.get("type"))
        except (BrokenPipeError, ConnectionResetError):
            self.state.record("events", "client_gone")
        finally:
            self.state.unsubscribe(sink)
            sink.close()


class Server(ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True


def load_scenario(name_or_path: str) -> dict:
    if name_or_path in SCENARIOS:
        return json.loads(json.dumps(SCENARIOS[name_or_path]))
    with open(name_or_path, encoding="utf-8") as handle:
        return json.load(handle)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--port", type=int, default=8788)
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument(
        "--scenario",
        default="healthy",
        help="a built-in name (healthy, drop-after-3, sleep-45, …) or a JSON file",
    )
    parser.add_argument("--list", action="store_true", help="print the built-in scenarios")
    args = parser.parse_args()

    if args.list:
        print("\n".join(sorted(SCENARIOS)))
        return 0

    global SOURCE_HASH
    with open(__file__, "rb") as handle:
        SOURCE_HASH = hashlib.sha256(handle.read()).hexdigest()[:16]

    server = Server((args.host, args.port), Handler)
    server.state = State(load_scenario(args.scenario))  # type: ignore[attr-defined]
    sys.stderr.write(
        "[chatsim] listening on http://%s:%d (scenario: %s, source: %s)\n"
        % (args.host, args.port, args.scenario, SOURCE_HASH)
    )
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
