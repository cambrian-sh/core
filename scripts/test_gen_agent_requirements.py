"""Tests for gen_agent_requirements.py --check (ENG-2616).

--check must judge the committed files against base.lock alone, so a machine
whose installed Python differs from the lock gets the same answer as any other.
Run: scripts/pytest_capped (the memory-capped runner, AGENTS.md section 4.7).
"""
from __future__ import annotations

import json
import sys
from importlib import metadata as md
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import gen_agent_requirements as g  # noqa: E402

BASE = """# header
cambrian-agent-sdk==0.1.8 \\
    --hash=sha256:""" + "a" * 64 + """
numpy==2.3.0 \\
    --hash=sha256:""" + "b" * 64 + """
spacy==3.8.14 \\
    --hash=sha256:""" + "c" * 64 + """
"""
LOCK = g.HEADER + "cambrian-agent-sdk==0.1.8\nnumpy==2.3.0\nspacy==3.8.14\n"
REQ = g.HEADER + "# kg — direct dependencies\ncambrian-agent-sdk>=0.1,<0.2\nspacy==3.8.14\n"
AGENT_PY = "import json\nimport spacy\nfrom helper import x\nfrom cambrian_agent_sdk import Agent\n"


def _tree(tmp_path: Path, *, req: str = REQ, lock: str = LOCK, base: str = BASE, agent_py: str = AGENT_PY) -> None:
    agents = tmp_path / "agents"
    kg = agents / "system" / "kg"
    kg.mkdir(parents=True)
    (kg / "agent.py").write_text(agent_py, encoding="utf-8")
    (kg / "helper.py").write_text("x = 1\n", encoding="utf-8")
    (kg / "requirements.txt").write_text(req, encoding="utf-8")
    (agents / "requirements.lock").write_text(lock, encoding="utf-8")
    (agents / "base.lock").write_text(base, encoding="utf-8")
    record, _ = g.read_licences(base, fetch=_index(PERMISSIVE))
    (agents / "base.licences.json").write_text(g.licences_text(record), encoding="utf-8")


@pytest.fixture
def repo(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    monkeypatch.setattr(g, "CORE", tmp_path)
    monkeypatch.setattr(g, "AGENTS", tmp_path / "agents")
    monkeypatch.setattr(g, "BASE_LOCK", tmp_path / "agents" / "base.lock")
    monkeypatch.setattr(g, "BASE_LICENCES", tmp_path / "agents" / "base.licences.json")
    # The SDK wheel check downloads from the index; it is not what these tests cover.
    monkeypatch.setattr(g, "check_sdk_modules", lambda _text: [])
    # The fixture base.lock carries no method or analysis packages.
    monkeypatch.setattr(g, "METHOD_PACKAGES", ())
    monkeypatch.setattr(g, "ANALYSIS_PACKAGES", ())
    monkeypatch.setattr(g, "PUBLISH_PACKAGES", ())
    return tmp_path


def _installed_python_differs(monkeypatch: pytest.MonkeyPatch) -> None:
    """A machine whose Python is behind the lock and lacks packages (the ENG-2608 case)."""
    def version(dist: str) -> str:
        if dist in ("spacy", "cambrian-agent-sdk"):
            return {"spacy": "3.7.0", "cambrian-agent-sdk": "0.1.3"}[dist]
        raise md.PackageNotFoundError(dist)

    monkeypatch.setattr(g.md, "version", version)
    monkeypatch.setattr(g.md, "packages_distributions", lambda: {"spacy": ["spacy"]})
    monkeypatch.setattr(g.md, "requires", lambda _d: [])


def test_check_passes_on_a_machine_whose_install_differs_from_the_lock(
        repo: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]) -> None:
    _tree(repo)
    _installed_python_differs(monkeypatch)
    assert g.main(["--check"]) == 0
    assert "requirements up to date" in capsys.readouterr().out
    # --check wrote nothing.
    assert (repo / "agents" / "requirements.lock").read_text(encoding="utf-8") == LOCK


def test_check_gives_the_same_answer_with_and_without_the_packages_installed(
        repo: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    _tree(repo, req=REQ.replace("spacy==3.8.14", "spacy==3.7.0"))
    first = g.check_requirements(BASE, LOCK, g._committed_agents())
    _installed_python_differs(monkeypatch)
    assert g.check_requirements(BASE, LOCK, g._committed_agents()) == first
    assert g.main(["--check"]) == 1


def test_a_pin_that_differs_from_base_lock_is_stale(repo: Path) -> None:
    _tree(repo, lock=LOCK.replace("numpy==2.3.0", "numpy==2.2.0"))
    bad = g.check_requirements(BASE, (repo / "agents" / "requirements.lock").read_text(encoding="utf-8"),
                               g._committed_agents())
    assert bad == ["agents/requirements.lock: numpy==2.2.0 (base.lock: 2.3.0)"]


def test_an_agent_pin_missing_from_the_union_lock_is_stale(repo: Path) -> None:
    lock = LOCK.replace("spacy==3.8.14\n", "")
    _tree(repo, lock=lock)
    bad = g.check_requirements(BASE, lock, g._committed_agents())
    assert bad == ["agents/system/kg/requirements.txt: spacy is not in agents/requirements.lock"]


def test_an_import_added_without_regenerating_is_stale(repo: Path) -> None:
    _tree(repo, agent_py=AGENT_PY + "import numpy\n")
    bad = g.check_requirements(BASE, LOCK, g._committed_agents())
    assert bad == ["agents/system/kg/requirements.txt: kg imports numpy but does not list numpy"]


def test_the_agent_sdk_line_must_be_the_loose_range(repo: Path) -> None:
    _tree(repo, req=REQ.replace("cambrian-agent-sdk>=0.1,<0.2", "cambrian-agent-sdk==0.1.8"))
    bad = g.check_requirements(BASE, LOCK, g._committed_agents())
    assert len(bad) == 1 and "the SDK line must be exactly" in bad[0]


def test_the_committed_files_pass() -> None:
    base = (Path(__file__).resolve().parents[1] / "agents" / "base.lock").read_text(encoding="utf-8")
    lock = (Path(__file__).resolve().parents[1] / "agents" / "requirements.lock").read_text(encoding="utf-8")
    assert g.check_requirements(base, lock, g._committed_agents()) == []
    assert g.check_base_lock(lock, base) == []


# ---------------------------------------------------------------- licences (ENG-2879, ADR-0175 D12)

def _index(infos: dict[str, dict]):
    """A fake index: name/version -> PyPI JSON info block."""
    def fetch(url: str) -> bytes:
        name, ver = url.rstrip("/").split("/")[-3:-1]
        if f"{name}/{ver}" not in infos:
            raise OSError("404 " + url)
        return json.dumps({"info": infos[f"{name}/{ver}"]}).encode()
    return fetch


PERMISSIVE = {
    "cambrian-agent-sdk/0.1.8": {"license_expression": "Apache-2.0"},
    "numpy/2.3.0": {"license": "", "classifiers": ["License :: OSI Approved :: BSD License"]},
    "spacy/3.8.14": {"license": "MIT"},
}


@pytest.mark.parametrize("text,copyleft", [
    ("GPL-3.0-or-later", True), ("AGPL-3.0-only", True), ("OSI Approved :: GNU General Public License v3 (GPLv3)", True),
    ("OSI Approved :: GNU Affero General Public License v3", True), ("LGPL-2.1-or-later", False),
    ("OSI Approved :: GNU Lesser General Public License v3 (LGPLv3)", False), ("MIT", False), ("BSD-3-Clause", False),
])
def test_copyleft_is_named_and_lgpl_is_not(text: str, copyleft: bool) -> None:
    assert g.is_copyleft(text) is copyleft


def test_a_dual_licence_with_a_permissive_alternative_is_allowed() -> None:
    assert g.expression_allowed("MIT OR GPL-2.0-or-later")
    assert not g.expression_allowed("GPL-2.0-only OR AGPL-3.0-only")
    assert not g.expression_allowed("MIT AND GPL-3.0-only")


def test_a_lock_holding_a_gpl_package_is_refused() -> None:
    infos = dict(PERMISSIVE, **{"spacy/3.8.14": {"license_expression": "GPL-3.0-only"}})
    record, bad = g.read_licences(BASE, fetch=_index(infos))
    assert len(bad) == 1 and "spacy==3.8.14" in bad[0] and "AGPL or GPL" in bad[0]


def test_a_lock_holding_an_agpl_classifier_is_refused() -> None:
    infos = dict(PERMISSIVE, **{"numpy/2.3.0": {"classifiers": [
        "License :: OSI Approved :: GNU Affero General Public License v3"]}})
    _, bad = g.read_licences(BASE, fetch=_index(infos))
    assert len(bad) == 1 and "numpy==2.3.0" in bad[0]


def test_a_licence_the_index_does_not_state_is_refused_without_an_override(monkeypatch: pytest.MonkeyPatch) -> None:
    infos = dict(PERMISSIVE, **{"spacy/3.8.14": {"license": "UNKNOWN", "classifiers": ["License :: OSI Approved"]}})
    _, bad = g.read_licences(BASE, fetch=_index(infos))
    assert len(bad) == 1 and "LICENCE_OVERRIDES" in bad[0]
    monkeypatch.setattr(g, "LICENCE_OVERRIDES", {"spacy": ("3.8.14", "MIT", "checked by hand")})
    record, bad = g.read_licences(BASE, fetch=_index(infos))
    assert bad == [] and record["spacy"]["source"] == "override: checked by hand"
    # The override binds the version: another version needs another check.
    monkeypatch.setattr(g, "LICENCE_OVERRIDES", {"spacy": ("3.8.13", "MIT", "checked by hand")})
    assert len(g.read_licences(BASE, fetch=_index(infos))[1]) == 1


def test_an_index_failure_refuses_the_lock() -> None:
    infos = dict(PERMISSIVE)
    del infos["spacy/3.8.14"]
    _, bad = g.read_licences(BASE, fetch=_index(infos))
    assert len(bad) == 1 and "cannot read its licence" in bad[0]


def test_check_refuses_offline_a_missing_or_copyleft_record() -> None:
    record, bad = g.read_licences(BASE, fetch=_index(PERMISSIVE))
    assert bad == []
    assert g.check_licences(BASE, g.licences_text(record)) == []
    stale = dict(record)
    del stale["numpy"]
    assert any("numpy==2.3.0: no recorded licence" in b for b in g.check_licences(BASE, g.licences_text(stale)))
    gpl = dict(record, spacy={"version": "3.8.14", "licence": "GPL-3.0-only", "source": "license_expression"})
    assert any("spacy==3.8.14" in b and "AGPL or GPL" in b for b in g.check_licences(BASE, g.licences_text(gpl)))
    bumped = dict(record, spacy={"version": "3.8.13", "licence": "MIT", "source": "license"})
    assert any("spacy==3.8.14: no recorded licence" in b for b in g.check_licences(BASE, g.licences_text(bumped)))


def test_base_lock_refuses_to_write_a_lock_with_a_gpl_package(repo: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    """Through the real --base-lock path: the resolved lock holds a GPL package, so neither file is written."""
    _tree(repo)
    (repo / "agents" / "base.licences.json").unlink()
    monkeypatch.setattr(g, "compile_base_lock", lambda _lock: BASE)
    infos = dict(PERMISSIVE, **{"spacy/3.8.14": {"license_expression": "AGPL-3.0-or-later"}})
    monkeypatch.setattr(g, "_fetch", _index(infos))
    (repo / "agents" / "base.lock").write_text("old\n", encoding="utf-8")
    assert g.main(["--base-lock"]) == 1
    assert (repo / "agents" / "base.lock").read_text(encoding="utf-8") == "old\n"
    assert not (repo / "agents" / "base.licences.json").exists()
    monkeypatch.setattr(g, "_fetch", _index(PERMISSIVE))
    assert g.main(["--base-lock"]) == 0
    assert g.check_licences(BASE, (repo / "agents" / "base.licences.json").read_text(encoding="utf-8")) == []


def test_the_committed_lock_has_recorded_permissive_licences() -> None:
    core = Path(__file__).resolve().parents[1]
    base = (core / "agents" / "base.lock").read_text(encoding="utf-8")
    lic = (core / "agents" / "base.licences.json").read_text(encoding="utf-8")
    assert g.check_licences(base, lic) == []
