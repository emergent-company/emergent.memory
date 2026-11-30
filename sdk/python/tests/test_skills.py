"""Skills sub-client: bundle file listing, download and replacement."""

from __future__ import annotations

import base64

import httpx
import pytest

from emergent import APIError
from emergent.skills import SkillsClient


def test_list_files_unwraps_files_key(make_client) -> None:
    files = [{"path": "scripts/run.sh", "size": 18, "mode": 493, "sha256": "abc"}]
    client, recorder = make_client([httpx.Response(200, json={"files": files})], project_id="p1")
    assert client.skills.list_files("skill-1") == files
    assert str(recorder.last.url) == ("https://api.test/api/projects/p1/skills/skill-1/files")


def test_list_files_accepts_a_bare_array(make_client) -> None:
    files = [{"path": "references/api.md", "size": 9, "mode": 420, "sha256": "def"}]
    client, _ = make_client([httpx.Response(200, json=files)], project_id="p1")
    assert client.skills.list_files("skill-1") == files


def test_get_file_returns_raw_bytes(make_client) -> None:
    client, recorder = make_client(
        [httpx.Response(200, content=b"#!/bin/sh\necho deploy\n")], project_id="p1"
    )
    assert client.skills.get_file("skill-1", "scripts/run.sh") == b"#!/bin/sh\necho deploy\n"
    assert str(recorder.last.url) == (
        "https://api.test/api/projects/p1/skills/skill-1/files/scripts/run.sh"
    )


def test_get_file_escapes_segments_and_keeps_separators(make_client) -> None:
    client, recorder = make_client([httpx.Response(200, content=b"x")], project_id="p1")
    client.skills.get_file("skill-1", "assets/my report.html")
    assert str(recorder.last.url) == (
        "https://api.test/api/projects/p1/skills/skill-1/files/assets/my%20report.html"
    )


def test_replace_files_puts_the_complete_set(make_client) -> None:
    updated = {"id": "skill-1", "metadata": {"files_hash": "h1"}}
    client, recorder = make_client([httpx.Response(200, json=updated)], project_id="p1")
    entries = [
        {
            "path": "scripts/run.sh",
            "content_base64": base64.b64encode(b"#!/bin/sh\n").decode("ascii"),
            "mode": 493,
        }
    ]

    assert client.skills.replace_files("skill-1", entries) == updated
    assert recorder.last.method == "PUT"
    assert str(recorder.last.url) == ("https://api.test/api/projects/p1/skills/skill-1/files")
    assert recorder.body() == {"files": entries}


def test_bundle_file_base64_encodes_bytes_and_sets_0644(make_client) -> None:
    entry = SkillsClient.bundle_file("assets/report.html", b"<p>report</p>")
    assert entry["path"] == "assets/report.html"
    assert entry["content_base64"] == base64.b64encode(b"<p>report</p>").decode("ascii")
    assert entry["mode"] == 0o644


def test_bundle_file_passes_an_explicit_mode() -> None:
    assert SkillsClient.bundle_file("scripts/run.sh", b"#!/bin/sh\n", 0o755)["mode"] == 493


def test_errors_propagate_as_api_error(make_client) -> None:
    client, _ = make_client(
        [httpx.Response(404, json={"error": {"message": "no such file", "code": "NOT_FOUND"}})],
        project_id="p1",
    )
    with pytest.raises(APIError) as excinfo:
        client.skills.get_file("skill-1", "missing.md")
    assert excinfo.value.is_not_found
