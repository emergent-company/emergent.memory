"""
Skills sub-client.

Endpoints covered
-----------------
GET    /api/projects/:projectId/skills
POST   /api/projects/:projectId/skills
PATCH  /api/projects/:projectId/skills/:id
DELETE /api/projects/:projectId/skills/:id
GET    /api/projects/:projectId/skills/:id/files
GET    /api/projects/:projectId/skills/:id/files/:path
PUT    /api/projects/:projectId/skills/:id/files

A skill is a directory: ``SKILL.md`` (the body, returned as ``content``) plus
optional ``scripts/``, ``references/`` and ``assets/`` files. The four bundle
helpers below address that file set; a body-only skill simply lists none.
"""

from __future__ import annotations

import base64
from typing import Any, Dict, List, Optional, Sequence, TypedDict
from urllib.parse import quote

from ._base import BaseClient


class SkillFile(TypedDict):
    """
    One stored bundle file, as returned by :meth:`SkillsClient.list_files`.

    Metadata only — never the bytes. ``mode`` is ``420`` (0644) or ``493``
    (0755), and ``sha256`` is the checksum of the stored content.
    """

    path: str
    size: int
    mode: int
    sha256: str


class PutSkillFile(TypedDict, total=False):
    """
    One file in a whole-bundle replacement.

    ``content_base64`` is the file's bytes encoded as base64, because a bundle
    may hold bytes that are not valid UTF-8. Build one with
    :meth:`SkillsClient.bundle_file` rather than encoding by hand.
    """

    path: str
    content_base64: str
    mode: int


class SkillsClient(BaseClient):
    """Client for the Skills API."""

    def _project_path(self, project_id: Optional[str] = None) -> str:
        pid = project_id or self._project_id
        if not pid:
            raise ValueError("project_id is required")
        return f"/api/projects/{quote(pid, safe='')}"

    def _skill_path(self, skill_id: str, project_id: Optional[str] = None) -> str:
        return f"{self._project_path(project_id)}/skills/{quote(skill_id, safe='')}"

    def list(self, project_id: Optional[str] = None) -> List[Dict[str, Any]]:
        """GET /api/projects/:id/skills"""
        data = self._get(f"{self._project_path(project_id)}/skills")
        if isinstance(data, list):
            return data
        return data.get("skills", data.get("items", data))

    def create(self, payload: Dict[str, Any], project_id: Optional[str] = None) -> Dict[str, Any]:
        """POST /api/projects/:id/skills"""
        return self._post(f"{self._project_path(project_id)}/skills", json=payload)

    def update(
        self,
        skill_id: str,
        payload: Dict[str, Any],
        project_id: Optional[str] = None,
    ) -> Dict[str, Any]:
        """PATCH /api/projects/:id/skills/:skillId"""
        return self._patch(
            f"{self._skill_path(skill_id, project_id)}",
            json=payload,
        )

    def delete(self, skill_id: str, project_id: Optional[str] = None) -> None:
        """DELETE /api/projects/:id/skills/:skillId"""
        self._delete(f"{self._skill_path(skill_id, project_id)}")

    # ------------------------------------------------------------------
    # Bundle files
    # ------------------------------------------------------------------

    @staticmethod
    def bundle_file(
        path: str,
        content: bytes,
        mode: int = 0o644,
    ) -> PutSkillFile:
        """
        Build one :class:`PutSkillFile` from raw bytes.

        ``path`` is skill-relative (``scripts/run.sh``); ``mode`` defaults to
        0644 — pass ``0o755`` for a file the body executes.
        """
        return {
            "path": path,
            "content_base64": base64.b64encode(content).decode("ascii"),
            "mode": mode,
        }

    def list_files(
        self,
        skill_id: str,
        project_id: Optional[str] = None,
    ) -> List[SkillFile]:
        """GET /api/projects/:id/skills/:skillId/files"""
        data = self._get(f"{self._skill_path(skill_id, project_id)}/files")
        if isinstance(data, list):
            return data
        return data.get("files", data.get("items", data))

    def get_file(
        self,
        skill_id: str,
        path: str,
        project_id: Optional[str] = None,
    ) -> bytes:
        """
        GET /api/projects/:id/skills/:skillId/files/:path

        Returns the raw stored bytes. Each path segment is percent-encoded and
        the separators stay literal, so the server's ``*path`` route parameter
        receives the path it stored.
        """
        escaped = "/".join(quote(segment, safe="") for segment in path.split("/"))
        resp = self._http.get(
            f"{self._base}{self._skill_path(skill_id, project_id)}/files/{escaped}",
            headers=self._auth_headers(),
        )
        self._raise_for_status(resp)
        return resp.content

    def replace_files(
        self,
        skill_id: str,
        files: Sequence[PutSkillFile],
        project_id: Optional[str] = None,
    ) -> Dict[str, Any]:
        """
        PUT /api/projects/:id/skills/:skillId/files

        ``files`` is the complete new file set: a stored file absent from it is
        deleted. Returns the updated skill, including its new ``files_hash``.
        """
        return self._put(
            f"{self._skill_path(skill_id, project_id)}/files",
            json={"files": list(files)},
        )
