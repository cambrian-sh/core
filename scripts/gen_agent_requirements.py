#!/usr/bin/env python3
"""PLAT-01 — auto-generate per-agent requirements.txt + the union lockfile.

Deterministic, so the committed files can be drift-checked in CI (regenerate →
`git diff --exit-code`). No pip-tools needed: dependencies and their pins are
read from the *installed* agent Python via ``importlib.metadata``.

For each agent (``agents/system/<name>/`` package, and each top-level
``agents/*_agent.py``):

  1. AST-parse every non-test ``.py`` and collect top-level imported modules.
  2. Drop stdlib and modules that resolve to a local/sibling file (an agent's own
     helper modules are not PyPI deps).
  3. Map the remaining import names to installed distributions and pin them.

Outputs:
  * ``agents/system/<name>/requirements.txt`` — that agent's direct deps, pinned.
  * ``agents/requirements.lock`` — the transitive closure of ALL agents' deps,
    each pinned ``==`` to the installed version (the reproducible union lock).
  * ``agents/base.lock`` (``--base-lock``) — the kernel-managed sandbox Python
    env's base lock (ADR-0157 D7.4): requirements.lock's pins resolved by uv for
    CPython 3.12 on every platform (``--universal``: Linux-only CUDA wheels carry
    markers), with the SHA-256 of every wheel (``--generate-hashes``) and the
    SDK's own dependencies, wheels only. The kernel embeds it and installs it in
    hash-checking mode with ``--no-deps``; regenerate it whenever
    requirements.lock changes (needs network and uv).

The SDK resolves from PyPI (``cambrian-agent-sdk``, published — PLAT-06). Per-agent
``requirements.txt`` carry the loose ``SDK_REQ`` range (``>=0.1,<0.2``); the union
``requirements.lock`` exact-pins it (``==<installed version>``) like every other dep for a
reproducible install, falling back to the range only when the SDK isn't installed.

Both --base-lock and --check verify that the SDK wheel base.lock pins ships
``cambrian_agent_sdk/channel.py`` (``SDK_REQUIRED_MODULES``): sandboxed agents reach
the kernel only through it (ADR-0157 S2/S5), and the published 0.1.5 lacked it
(T-20261118-release-base-lock-pins-the-published-agent-sdk). The check downloads
that pinned wheel from the index (network), verifies a locked hash, and reads its
file list; --base-lock refuses to write a lock that fails it.

--check reads only committed files: the agents' sources and the three lock files.
It never asks the local Python what is installed, so it gives the same answer on
every machine (``check_requirements``). Regeneration (no flag) still pins from the
installed agent Python; run it from an env that matches base.lock.

Licences (ADR-0175 D12, ENG-2879): --base-lock reads every pin's licence from the
index and refuses a lock holding an AGPL or GPL package; the licences are recorded
in ``agents/base.licences.json``, which --check reads offline. --licences re-reads
them for the committed lock without resolving it again.

Usage:
  python scripts/gen_agent_requirements.py [--check]   # --check = fail on drift
  python scripts/gen_agent_requirements.py --base-lock # regenerate agents/base.lock
  python scripts/gen_agent_requirements.py --licences  # re-record base.lock's licences
"""
from __future__ import annotations

import argparse
import ast
import hashlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import urllib.request
import zipfile
from importlib import metadata as md
from pathlib import Path

CORE = Path(__file__).resolve().parents[1]
AGENTS = CORE / "agents"
SDK_IMPORT = "cambrian_agent_sdk"
SDK_REQ = "cambrian-agent-sdk>=0.1,<0.2"

# Modules that are import-visible but are the local source tree, never PyPI deps.
LOCAL_ROOTS = {"cambrian_agent_sdk"}  # handled specially (SDK), excluded from pins

_STDLIB = set(sys.stdlib_module_names) | {"__future__"}


def _agent_units() -> list[tuple[str, Path, list[Path]]]:
    """(name, out_dir, [py files]) for each agent — system packages + top-level."""
    units: list[tuple[str, Path, list[Path]]] = []
    sysdir = AGENTS / "system"
    if sysdir.is_dir():
        for d in sorted(p for p in sysdir.iterdir() if p.is_dir()):
            pys = [f for f in d.rglob("*.py") if not _is_test(f)]
            if any(f.name == "agent.py" for f in pys):
                units.append((d.name, d, pys))
    for f in sorted(AGENTS.glob("*_agent.py")):
        if not _is_test(f):
            units.append((f.stem, AGENTS, [f]))
    return units


def _is_test(f: Path) -> bool:
    return f.name.startswith("test_") or f.name.endswith("_test.py") or f.name == "conftest.py"


def _top_imports(py_files: list[Path]) -> set[str]:
    names: set[str] = set()
    for f in py_files:
        try:
            tree = ast.parse(f.read_text(encoding="utf-8"), filename=str(f))
        except (SyntaxError, UnicodeDecodeError):
            continue
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                for a in node.names:
                    names.add(a.name.split(".", 1)[0])
            elif isinstance(node, ast.ImportFrom):
                if node.level == 0 and node.module:  # absolute import only
                    names.add(node.module.split(".", 1)[0])
    return names


def _local_module_roots(unit_dirs: list[Path]) -> set[str]:
    """Top-level module names that are local files/packages under the agents tree
    (an agent's sibling helpers), which must never be treated as PyPI deps."""
    roots: set[str] = set()
    for d in unit_dirs:
        for f in d.glob("*.py"):
            roots.add(f.stem)
        for sub in d.iterdir():
            if sub.is_dir() and (sub / "__init__.py").exists():
                roots.add(sub.name)
    return roots


def _import_to_dists() -> dict[str, list[str]]:
    return md.packages_distributions()


def _pin(dist: str) -> str | None:
    try:
        return f"{dist}=={md.version(dist)}"
    except md.PackageNotFoundError:
        return None


def _direct_reqs(imports: set[str], local_roots: set[str], i2d: dict[str, list[str]]) -> tuple[list[str], set[str]]:
    """Return (sorted requirement lines, set of distribution names) for one agent."""
    reqs: set[str] = set()
    dists: set[str] = set()
    for name in sorted(imports):
        if name in _STDLIB or name in local_roots:
            continue
        if name == SDK_IMPORT:
            reqs.add(SDK_REQ)
            continue
        for dist in i2d.get(name, []):
            if dist.replace("-", "_") in LOCAL_ROOTS:
                continue
            pin = _pin(dist)
            if pin:
                reqs.add(pin)
                dists.add(dist)
    return sorted(reqs, key=str.lower), dists


def _closure(seed: set[str]) -> set[str]:
    """Transitive dependency closure over installed metadata (dist names)."""
    seen: set[str] = set()
    stack = list(seed)
    while stack:
        d = stack.pop()
        key = md.metadata(d)["Name"] if _exists(d) else d
        if key in seen:
            continue
        seen.add(key)
        for r in md.requires(d) or []:
            dep = _req_name(r)
            if dep and _exists(dep):
                stack.append(dep)
    return seen


def _exists(dist: str) -> bool:
    try:
        md.version(dist)
        return True
    except md.PackageNotFoundError:
        return False


def _req_name(req: str) -> str | None:
    """Extract the distribution name from a requirement string, skipping
    optional (extra-gated) deps so the lock stays to what agents actually pull."""
    if "extra ==" in req:  # optional dependency behind an extra — skip
        return None
    name = ""
    for ch in req.strip():
        if ch.isalnum() or ch in "-_.":
            name += ch
        else:
            break
    return name or None


HEADER = "# AUTO-GENERATED by scripts/gen_agent_requirements.py — do not edit by hand.\n"


def generate() -> dict[Path, str]:
    units = _agent_units()
    i2d = _import_to_dists()
    all_dists: set[str] = set()
    files: dict[Path, str] = {}

    for name, out_dir, pys in units:
        local_roots = _local_module_roots([out_dir]) | {name}
        imports = _top_imports(pys)
        reqs, dists = _direct_reqs(imports, local_roots, i2d)
        all_dists |= dists
        # Only system-agent packages get their own requirements.txt (spec).
        if out_dir.parent.name == "system":
            body = HEADER + f"# {name} — direct dependencies\n"
            body += "".join(r + "\n" for r in reqs) or SDK_REQ + "\n"
            files[out_dir / "requirements.txt"] = body

    locked = sorted(_closure(all_dists), key=str.lower)
    lock_lines = []
    for dist in locked:
        if dist.replace("-", "_") in LOCAL_ROOTS:
            continue
        pin = _pin(dist)
        if pin:
            lock_lines.append(pin)
    lock = HEADER + "# Union lockfile: transitive closure of every agent's deps.\n"
    # The lock exact-pins the SDK to the installed (published) version like every other dep,
    # for a reproducible install (PLAT-06). The per-agent requirements.txt keep the loose
    # `SDK_REQ` range. Falls back to the range when the SDK isn't installed (e.g. pre-publish).
    lock += (_pin("cambrian-agent-sdk") or SDK_REQ) + "\n"
    lock += "".join(l + "\n" for l in sorted(lock_lines, key=str.lower))
    files[AGENTS / "requirements.lock"] = lock
    return files


BASE_LOCK = AGENTS / "base.lock"
BASE_LOCK_PYTHON = "3.12"  # ADR-0157 D7.2 pin table (owner A1-Q1)
BASE_LOCK_HEADER = (
    "# AUTO-GENERATED by scripts/gen_agent_requirements.py --base-lock — do not edit by hand.\n"
    "# ADR-0157 D7.4: the sandbox Python env's base lock (SDK + shipped agents' union deps),\n"
    "# plus the ADR-0164 D4 method packages (statsmodels, lifelines, duckdb, ortools, highspy,\n"
    "# simpy, xgboost, pyDOE3, shapely, pyproj, geopandas, pyogrio, pymc), the analysis\n"
    "# packages (openpyxl), the publishing packages (typst, python-docx, citeproc-py) and\n"
    "# their dependencies, resolved\n"
    "# for CPython " + BASE_LOCK_PYTHON + ", universal, wheels only,\n"
    "# hash-pinned; installs on Windows x86_64, Linux x86_64/aarch64 glibc and macOS arm64 14+\n"
    "# (gen_agent_requirements.py --dry-run-platforms; no Intel Macs, ENG-2579).\n"
)

# ADR-0164 D4 (owner decisions 2026-11-20 and 2026-11-21, ENG-2359): the method
# packages ship in the base package set as a release lock, so every sandboxed
# run sees one pinned environment. They are not imported by any agent, so the
# import scan above never finds them; they are added to the base lock's input
# here, exact-pinned. Changing this list changes the environment generation and
# re-runs the methods' validation suite (ADR-0164 D7, I5). Licences checked:
# statsmodels BSD-3-Clause, lifelines MIT (dependencies: see the ENG-2359 log).
# duckdb MIT, no dependencies (owner decision 2026-11-22, ENG-2378): the query
# engine the modelling methods read staged Parquet dataset parts with
# (ADR-0165 D2). 1.5.6: the newest release at least two weeks old outside the
# fresh 2.0 line.
# OR-Tools (CP-SAT; Apache-2.0) and HiGHS (highspy; MIT) for the ADR-0170 D3
# solver methods (owner decision 2026-11-22, ENG-2540). New dependencies:
# absl-py (Apache-2.0) and immutabledict (MIT); protobuf, numpy and pandas
# keep their pins. ortools 9.15.6755 (2026-01-14) and highspy 1.15.1
# (2026-07-02): the newest releases at least two weeks old.
# SimPy (MIT, no dependencies) for the ADR-0170 D8 discrete-event simulation
# methods (owner decision 2026-11-22, ENG-2546). 4.1.2 (2026-05-24): the
# newest release.
# XGBoost (Apache-2.0) for the gradient-boosted tree family, replacing
# scikit-learn's HistGradientBoosting (owner decision 2026-11-24, ENG-2843;
# ADR-0165 revision 6): 3.4.1 (2026-08-15), the newest release at least two
# weeks old. On Linux the xgboost wheel hard-requires nvidia-nccl-cu13 (197 MB,
# multi-GPU only; its metadata says NVIDIA-proprietary while its License.txt is
# BSD-3), so Linux takes xgboost-cpu, the same module without NCCL and without
# GPU support (owner decision 2026-11-24, option b); Windows and macOS take
# xgboost (CUDA on Windows when a GPU is present). No new dependencies: numpy
# and scipy keep their pins.
# pyDOE3 (BSD-3-Clause; needs numpy and scipy, already pinned) generates every
# design matrix of the design-of-experiments methods (ADR-0177 D6, owner
# decisions 2026-11-24 and 2026-11-25, ENG-2871): 1.6.2 (2026-01-12), the
# newest release. Its original repository was archived in May 2026; the pinned
# version keeps working and the reference-design checks catch any change on
# upgrade.
# Geometry (ADR-0175 D7; owner decision 2026-11-25, option a, ENG-2785): core
# stores shapes as a geometry value and only checks format, reference system
# and size; validity, projection and measurement run in the sandbox. Shapely
# (BSD-3-Clause; bundles GEOS, LGPL) for shapes, pyproj (MIT; bundles PROJ,
# MIT) for reference systems, GeoPandas (BSD-3-Clause) for tables of shapes,
# with pyogrio (MIT; bundles GDAL, MIT) as its file reader. shapely 2.2.0
# (2026-10-07), pyproj 3.8.0 (2026-09-05), geopandas 1.2.0 (2026-09-28) and
# pyogrio 0.13.0 (2026-06-26): the newest releases at least two weeks old.
# PyMC (Apache-2.0) for Bayesian calibration of declared models (ADR-0175;
# owner decision 2026-11-26, ENG-2768). 6.3.2 with 13 new dependencies, none
# GPL or AGPL: arviz, arviz-base, arviz-plots, arviz-stats, xarray and
# xarray-einstats (Apache-2.0), pytensor (BSD-3-Clause), numba (BSD-2-Clause),
# llvmlite (BSD-2-Clause AND Apache-2.0 WITH LLVM-exception; about 60 MB),
# cachetools (MIT), cloudpickle (BSD-3-Clause) and lazy-loader (BSD-3-Clause).
# cloudpickle is pinned to 3.1.2: 3.1.3 is less than two weeks old.
# The discovery pass's scans (ADR-0189 D2, D8; owner decision X3, 2026-11-28;
# ENG-3179, ENG-3178, ENG-3180), pinned together so the locks change once:
# ruptures (BSD-2-Clause; numpy and scipy, already pinned) for the change-point
# scan, 1.1.10 (2025-09-10), the newest release; pysubgroup (Apache-2.0) for
# the subgroup scan, 0.8.0 (2024-01-18), the newest release that accepts the
# pinned numpy 2 and scikit-learn 1.9 (0.9.0 needs numpy below 2, 2.0.0
# scikit-learn below 1.8); causal-learn (MIT) for the lead-graph discovery,
# 0.1.4.8 (2026-07-11), with graphviz 0.21, pydot 4.0.1 and momentchi2 0.1.8
# (all MIT) as new dependencies.
METHOD_PACKAGES = (
    "statsmodels==0.15.0",
    "lifelines==0.30.3",
    "duckdb==1.5.6",
    "ortools==9.15.6755",
    "highspy==1.15.1",
    "simpy==4.1.2",
    "xgboost==3.4.1 ; sys_platform != 'linux'",
    "xgboost-cpu==3.4.1 ; sys_platform == 'linux'",
    "pyDOE3==1.6.2",
    "shapely==2.2.0",
    "pyproj==3.8.0",
    "geopandas==1.2.0",
    "pyogrio==0.13.0",
    "pymc==6.3.2",
    "cloudpickle==3.1.2",
    "ruptures==1.1.10",
    "pysubgroup==0.8.0",
    "causal-learn==0.1.4.8",
)

# Analysis packages exploratory code (run_python) needs beyond the agents' own
# imports (owner decision 2026-11-21, ENG-2600): openpyxl, so pandas can read
# Excel inputs (the retired Docker code sandbox image had it). Only openpyxl and
# its dependency et-xmlfile; licences MIT and MIT. Same rules as METHOD_PACKAGES.
ANALYSIS_PACKAGES = (
    "openpyxl==3.1.5",
)

# Publishing packages (ADR-0178 D7, D8; owner decisions 2026-11-24 and
# 2026-11-25, ENG-2815): the article renderer turns a frozen report version
# into the same PDF, DOCX and LaTeX bytes every time, in the sandbox. Typst
# (Apache-2.0; the Python binding bundles the compiler and its embedded OFL
# fonts) for PDF, python-docx (MIT; needs lxml and typing-extensions, already
# pinned) for DOCX, citeproc-py (BSD-2-Clause-Views; needs lxml) for CSL
# citations. matplotlib for figures is already pinned. Pandoc (GPL) is
# rejected. typst 0.15.2 (2026-11-05), python-docx 1.2.0 (2025-06-16) and
# citeproc-py 0.12.1 (2026-10-30): the newest releases at least two weeks old.
# Same rules as METHOD_PACKAGES; the licence check covers them.
PUBLISH_PACKAGES = (
    "typst==0.15.2",
    "python-docx==1.2.0",
    "citeproc-py==0.12.1",
)


def _pins(lock_text: str) -> dict[str, str]:
    """normalized name -> version for every `name==version` line (markers ignored)."""
    out: dict[str, str] = {}
    for line in lock_text.splitlines():
        line = line.strip()
        if not line or line.startswith("#") or line.startswith("--"):
            continue
        spec = line.split(";", 1)[0].split(" --", 1)[0].strip().rstrip("\\").strip()
        if "==" not in spec:
            continue
        name, ver = spec.split("==", 1)
        out[re.sub(r"[-_.]+", "-", name.strip().lower())] = ver.strip()
    return out


def compile_base_lock(lock_text: str) -> str:
    """Resolve requirements.lock's pins into the hashed universal base lock (uv)."""
    uv = os.environ.get("UV") or shutil.which("uv")
    if not uv:
        raise SystemExit("--base-lock needs uv (set UV=<path> or put uv on PATH)")
    with tempfile.TemporaryDirectory() as td:
        src = Path(td) / "base.in"
        out = Path(td) / "base.lock"
        src.write_text("".join(l + "\n" for l in _pins_lines(lock_text) + list(METHOD_PACKAGES) + list(ANALYSIS_PACKAGES)
                                + list(PUBLISH_PACKAGES)),
                       encoding="utf-8")
        subprocess.run(
            [uv, "pip", "compile", str(src), "--universal", "--generate-hashes",
             "--python-version", BASE_LOCK_PYTHON, "--only-binary", ":all:",
             "--no-header", "--no-annotate", "--no-config", "-o", str(out)],
            check=True,
        )
        body = out.read_text(encoding="utf-8").replace("\r\n", "\n")
    return BASE_LOCK_HEADER + body


def _pins_lines(lock_text: str) -> list[str]:
    return [l.strip() for l in lock_text.splitlines() if l.strip() and not l.strip().startswith("#")]


def check_base_lock(lock_text: str, base_text: str) -> list[str]:
    """Pins of requirements.lock that base.lock does not carry at the same version."""
    base = _pins(base_text)
    bad = []
    want = _pins(lock_text)
    want.update(_pins("\n".join(METHOD_PACKAGES + ANALYSIS_PACKAGES + PUBLISH_PACKAGES)))
    for name, ver in want.items():
        if base.get(name) != ver:
            bad.append(f"{name}=={ver} (base.lock: {base.get(name, 'missing')})")
    if "--hash=sha256:" not in base_text:
        bad.append("base.lock carries no hashes")
    return bad


def _norm(name: str) -> str:
    return re.sub(r"[-_.]+", "-", name.strip().lower())


def check_requirements(base_text: str, lock_text: str,
                       agents: dict[str, tuple[str, set[str], set[str]]]) -> list[str]:
    """Drift between the committed requirement files and base.lock, from files alone.

    ``agents`` maps a system agent's name to (its requirements.txt text, its
    top-level imports, its local module roots). Nothing here reads the installed
    Python, so every machine gets the same answer. The old check regenerated from
    the local install and called correct files stale on a machine whose Python
    was behind the lock (ENG-2608, ENG-2616). Problems reported:

    * a ``==`` pin in requirements.lock or a requirements.txt that base.lock does
      not carry at that version;
    * a requirements.txt pin missing from requirements.lock, or an SDK line other
      than the loose ``SDK_REQ`` range;
    * an agent import whose name is a base.lock distribution but is not among the
      agent's direct requirements (an import added without regenerating). Import
      names that differ from their distribution name (``docling`` from
      ``docling-slim``) need installed metadata to map, so this rule cannot see
      them; regeneration still catches those.
    """
    base = _pins(base_text)
    locked = _pins(lock_text)
    bad: list[str] = []

    def pinned(where: str, text: str) -> dict[str, str]:
        pins = _pins(text)
        for name, ver in sorted(pins.items()):
            if base.get(name) != ver:
                bad.append(f"{where}: {name}=={ver} (base.lock: {base.get(name, 'missing')})")
        return pins

    pinned("agents/requirements.lock", lock_text)
    sdk = _norm(SDK_IMPORT)
    for name in sorted(agents):
        req_text, imports, local_roots = agents[name]
        where = f"agents/system/{name}/requirements.txt"
        pins = pinned(where, req_text)
        for n in sorted(pins):
            if n not in locked:
                bad.append(f"{where}: {n} is not in agents/requirements.lock")
        sdk_lines = [l for l in _pins_lines(req_text) if _norm(re.split(r"[<>=!~;\s]", l, maxsplit=1)[0]) == sdk]
        if sdk_lines != [SDK_REQ]:
            bad.append(f"{where}: the SDK line must be exactly {SDK_REQ!r} (found {sdk_lines})")
        for mod in sorted(imports):
            if mod in _STDLIB or mod in local_roots or mod == SDK_IMPORT:
                continue
            n = _norm(mod)
            if n in base and n not in pins:
                bad.append(f"{where}: {name} imports {mod} but does not list {n}")
    return bad


def _committed_agents() -> dict[str, tuple[str, set[str], set[str]]]:
    """Each system agent's committed requirements.txt, imports and local roots."""
    out: dict[str, tuple[str, set[str], set[str]]] = {}
    for name, out_dir, pys in _agent_units():
        if out_dir.parent.name != "system":
            continue
        req = out_dir / "requirements.txt"
        out[name] = (req.read_text(encoding="utf-8") if req.exists() else "",
                     _top_imports(pys), _local_module_roots([out_dir]) | {name})
    return out


# The platforms the base lock must install on, wheels only: the pin table's
# targets (internal/pyenv/pins.json) as uv --python-platform triples, with the
# macOS floor the lock needs. Intel Macs are not a target (owner decision
# 2026-11-21, ENG-2579): the torch pin publishes no macOS x86_64 wheel; macOS
# arm64 needs macOS 14 or later for the same pin.
DRY_RUN_PLATFORMS = {
    "windows-x86_64": ("x86_64-pc-windows-msvc", {}),
    "linux-x86_64-gnu": ("x86_64-manylinux_2_28", {}),
    "linux-aarch64-gnu": ("aarch64-manylinux_2_28", {}),
    "macos-aarch64": ("aarch64-apple-darwin", {"MACOSX_DEPLOYMENT_TARGET": "14.0"}),
}


def dry_run_platforms(lock_path: Path = None, run=subprocess.run) -> list[str]:
    """Resolve the base lock for each target platform, wheels only, without
    installing (the release-lock resolution dry run, ADR-0157 D7.4 / ADR-0164
    D4). Returns one problem line per platform that does not resolve."""
    uv = os.environ.get("UV") or shutil.which("uv")
    if not uv:
        raise SystemExit("--dry-run-platforms needs uv (set UV=<path> or put uv on PATH)")
    lock_path = lock_path or BASE_LOCK
    bad = []
    with tempfile.TemporaryDirectory() as td:
        for plat, (triple, extra_env) in DRY_RUN_PLATFORMS.items():
            env = dict(os.environ, **extra_env)
            res = run([uv, "pip", "compile", str(lock_path), "--python-platform", triple,
                       "--python-version", BASE_LOCK_PYTHON, "--only-binary", ":all:", "--no-deps",
                       "--no-header", "--no-annotate", "--no-config", "-o", str(Path(td) / (plat + ".txt"))],
                      env=env, capture_output=True, text=True)
            if res.returncode != 0:
                tail = (res.stderr or res.stdout or "").strip().splitlines()[-3:]
                bad.append(f"{plat} ({triple}): " + " | ".join(tail))
            else:
                print(f"ok    {plat} ({triple})")
    return bad


SDK_DIST = "cambrian-agent-sdk"
# Modules the locked SDK wheel must ship: the kernel-socket channel every
# sandboxed agent dials (ADR-0157 S2/S5).
SDK_REQUIRED_MODULES = ("cambrian_agent_sdk/channel.py",)
PYPI_JSON = os.environ.get("CAMBRIAN_PYPI_JSON", "https://pypi.org/pypi")


def _locked_entry(base_text: str, dist: str) -> tuple[str, list[str]] | None:
    """(version, [sha256...]) of dist's pin in a hashed lock, or None."""
    want = re.sub(r"[-_.]+", "-", dist.lower())
    text = base_text.replace("\r\n", "\n").replace("\\\n", " ")
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        spec = line.split(" --", 1)[0].split(";", 1)[0].strip()
        if "==" not in spec:
            continue
        name, ver = spec.split("==", 1)
        if re.sub(r"[-_.]+", "-", name.strip().lower()) == want:
            return ver.strip(), re.findall(r"--hash=sha256:([0-9a-f]{64})", line)
    return None


def _fetch(url: str) -> bytes:
    req = urllib.request.Request(url, headers={"User-Agent": "cambrian-gen-agent-requirements"})
    # Fixed https PyPI JSON and wheel URLs (CAMBR-TK308).
    # nosemgrep: python.lang.security.audit.dynamic-urllib-use-detected.dynamic-urllib-use-detected
    with urllib.request.urlopen(req, timeout=60) as r:  # noqa: S310 - fixed https index URL
        return r.read()


def check_sdk_modules(base_text: str, fetch=_fetch) -> list[str]:
    """Problems with the SDK wheel base.lock pins: no pin, no hashed wheel on the
    index, a hash mismatch, or a required module the wheel does not ship."""
    entry = _locked_entry(base_text, SDK_DIST)
    if entry is None:
        return [f"base.lock pins no {SDK_DIST}"]
    ver, hashes = entry
    try:
        meta = json.loads(fetch(f"{PYPI_JSON}/{SDK_DIST}/{ver}/json"))
    except Exception as e:  # noqa: BLE001 - any fetch failure fails the check, with the reason
        return [f"cannot read {SDK_DIST}=={ver} from the index to verify its modules: {e}"]
    wheels = [u for u in meta.get("urls", [])
              if u.get("packagetype") == "bdist_wheel" and u.get("digests", {}).get("sha256") in hashes]
    if not wheels:
        return [f"{SDK_DIST}=={ver}: no wheel on the index matches a base.lock hash"]
    w = wheels[0]
    try:
        blob = fetch(w["url"])
    except Exception as e:  # noqa: BLE001
        return [f"cannot download {w.get('filename')} to verify its modules: {e}"]
    if hashlib.sha256(blob).hexdigest() != w["digests"]["sha256"]:
        return [f"{w.get('filename')}: downloaded bytes do not match the locked sha256"]
    names = set(zipfile.ZipFile(io.BytesIO(blob)).namelist())
    return [f"{SDK_DIST}=={ver} ({w.get('filename')}) does not ship {m}: sandboxed agents "
            f"cannot reach the kernel; publish an SDK that does and regenerate base.lock"
            for m in SDK_REQUIRED_MODULES if m not in names]


# ---------------------------------------------------------------- licences
#
# ADR-0175 D12, ADR-0178 D8 (owner decision 2026-11-25, ENG-2879, the lock part
# of ENG-2789): the sandbox base lock ships to customers, so no AGPL or GPL
# package may enter it. --base-lock and --licences read every pinned package's
# licence from the index and refuse a lock that holds a copyleft one; the
# licences are recorded beside the lock (agents/base.licences.json), so --check
# judges the committed lock offline. LGPL is not refused: it is a weak copyleft
# that allows use from a program under another licence. A package whose index
# metadata states no licence this code can classify needs a hand-checked entry
# in LICENCE_OVERRIDES; without one the lock is refused (fail closed).

BASE_LICENCES = AGENTS / "base.licences.json"

# Hand-checked licences: normalized name -> (version, licence, where it was
# checked). Only for pins whose index metadata names no licence this code can
# classify. The version binds the check: a new version needs a new check.
# Checked 2026-11-25 (ENG-2879): autograd-gamma's wheel says "License: UNKNOWN";
# its repository's LICENSE is MIT. The NVIDIA wheels' own METADATA carries
# License-Expression LicenseRef-NVIDIA-Proprietary, which the index JSON does
# not show; cuda-toolkit is NVIDIA's metapackage with no licence file. They are
# proprietary, not copyleft; whether their terms suit a customer release is a
# separate question (T-20261125-nvidia-cuda-wheels-in-the-sandbox-lock-carry-a).
_NVIDIA = "LicenseRef-NVIDIA-Proprietary"
_NVIDIA_WHERE = "the wheel's METADATA License-Expression, read 2026-11-25"
LICENCE_OVERRIDES: dict[str, tuple[str, str, str]] = {
    "autograd-gamma": ("0.4.2", "MIT", "github.com/CamDavidsonPilon/autograd-gamma LICENSE, read 2026-11-25"),
    # Re-checked for 13.0.3.0 (torch 2.13.0, CAMBR-TK308): still the metapackage
    # with only METADATA, WHEEL and RECORD and no licence field.
    "cuda-toolkit": ("13.0.3.0", _NVIDIA, "NVIDIA metapackage, no licence file; NVIDIA CUDA EULA, read 2026-12-16"),
    "nvidia-cuda-runtime": ("13.0.96", _NVIDIA, _NVIDIA_WHERE),
    "nvidia-cudnn-cu13": ("9.20.0.48", _NVIDIA, _NVIDIA_WHERE),
    "nvidia-nccl-cu13": ("2.29.7", _NVIDIA, _NVIDIA_WHERE),
    "nvidia-nvshmem-cu13": ("3.4.5", _NVIDIA, _NVIDIA_WHERE),
    # The typst binding's index metadata states no licence; its repository's
    # LICENSE is Apache-2.0 (checked 2026-11-25, ENG-2815).
    "typst": ("0.15.2", "Apache-2.0", "github.com/messense/typst-py LICENSE, read 2026-11-25"),
}

_WEAK_COPYLEFT = re.compile(r"\bLGPL|Lesser General Public|Library General Public", re.I)
_COPYLEFT = re.compile(r"AGPL|Affero|\bGPL|General Public Licen[cs]e", re.I)
_LICENCE_CLASSIFIER = "License :: "
_VAGUE_CLASSIFIERS = {"License :: OSI Approved", "License :: Other/Proprietary License",
                      "License :: Freely Distributable", "License :: Public Domain"}


def is_copyleft(text: str) -> bool:
    """True when text names an AGPL or GPL licence (LGPL does not count)."""
    return bool(_COPYLEFT.search(_WEAK_COPYLEFT.sub(" ", text)))


def expression_allowed(expr: str) -> bool:
    """An SPDX expression is allowed when one of its OR alternatives is not
    AGPL or GPL (a dual licence lets us take the permissive one)."""
    alts = re.split(r"\s+OR\s+", expr.replace("(", " ").replace(")", " ").strip(), flags=re.I)
    return any(a.strip() and not is_copyleft(a) for a in alts)


def classify_licence(info: dict) -> tuple[str, str] | None:
    """(licence, source) from a PyPI JSON `info` block, or None when nothing in
    it can be classified. Order: the SPDX License-Expression, then the licence
    classifiers, then a short License field (a long one is usually the whole
    licence text, which may name bundled GPL runtime parts, so it is not read)."""
    expr = (info.get("license_expression") or "").strip()
    if expr:
        return expr, "license_expression"
    cls = sorted(c.strip() for c in info.get("classifiers") or [] if c.startswith(_LICENCE_CLASSIFIER))
    specific = [c for c in cls if c not in _VAGUE_CLASSIFIERS]
    if specific:
        return " AND ".join(c[len(_LICENCE_CLASSIFIER):] for c in specific), "classifier"
    short = (info.get("license") or "").strip()
    if short and len(short) <= 100 and "\n" not in short and short.upper() not in {"UNKNOWN", "OTHER", "DUAL"}:
        return short, "license"
    return None


def licence_allowed(licence: str, source: str) -> bool:
    """Whether a recorded licence may enter the lock."""
    if source == "license_expression":
        return expression_allowed(licence)
    return not is_copyleft(licence)


def read_licences(base_text: str, fetch=None) -> tuple[dict[str, dict], list[str]]:
    """Read every pin's licence from the index (fetch, default _fetch). Returns
    the licence record and the problems: a copyleft licence, an unclassifiable
    one without an override, or an index read that failed."""
    fetch = fetch or _fetch
    record: dict[str, dict] = {}
    bad: list[str] = []
    for name, ver in sorted(_pins(base_text).items()):
        ov = LICENCE_OVERRIDES.get(name)
        if ov is not None and ov[0] == ver:
            lic, src = ov[1], "override: " + ov[2]
        else:
            try:
                info = json.loads(fetch(f"{PYPI_JSON}/{name}/{ver}/json")).get("info", {})
            except Exception as e:  # noqa: BLE001 - any failure refuses, with the reason
                bad.append(f"{name}=={ver}: cannot read its licence from the index: {e}")
                continue
            got = classify_licence(info)
            if got is None:
                bad.append(f"{name}=={ver}: the index states no licence this generator can classify; "
                           f"check it by hand and add it to LICENCE_OVERRIDES")
                continue
            lic, src = got
        record[name] = {"version": ver, "licence": lic, "source": src}
        if not licence_allowed(lic, src):
            bad.append(f"{name}=={ver}: licence {lic!r} is AGPL or GPL; it cannot enter the sandbox lock "
                       f"(ADR-0175 D12)")
    return record, bad


def licences_text(record: dict[str, dict]) -> str:
    return json.dumps(record, indent=2, sort_keys=True, ensure_ascii=False) + "\n"


def check_licences(base_text: str, licences_json: str) -> list[str]:
    """Offline check of the committed lock against its recorded licences: every
    pin has a record at its version, and no recorded licence is AGPL or GPL."""
    try:
        record = json.loads(licences_json) if licences_json.strip() else {}
    except ValueError as e:
        return [f"agents/base.licences.json is not JSON: {e}"]
    bad = []
    for name, ver in sorted(_pins(base_text).items()):
        r = record.get(name)
        if r is None or r.get("version") != ver:
            bad.append(f"{name}=={ver}: no recorded licence (run scripts/gen_agent_requirements.py --licences)")
            continue
        if not licence_allowed(r.get("licence", ""), r.get("source", "")):
            bad.append(f"{name}=={ver}: licence {r.get('licence')!r} is AGPL or GPL (ADR-0175 D12)")
    return bad


def _write_licences(base_text: str) -> int:
    """Read the lock's licences; write the record, or refuse with the problems."""
    record, bad = read_licences(base_text)
    if bad:
        print("REFUSING the sandbox lock: licence check failed:", file=sys.stderr)
        for b in bad:
            print("  " + b, file=sys.stderr)
        return 1
    BASE_LICENCES.write_text(licences_text(record), encoding="utf-8", newline="\n")
    print("wrote " + BASE_LICENCES.relative_to(CORE).as_posix())
    return 0


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--check", action="store_true", help="fail if committed files are stale")
    ap.add_argument("--base-lock", action="store_true",
                    help="regenerate agents/base.lock from agents/requirements.lock (uv, network)")
    ap.add_argument("--dry-run-platforms", action="store_true",
                    help="resolve agents/base.lock for every target platform, wheels only (uv, network)")
    ap.add_argument("--licences", action="store_true",
                    help="re-read the licences of agents/base.lock's pins and record them (network)")
    args = ap.parse_args(argv)

    if args.dry_run_platforms:
        bad = dry_run_platforms()
        for b in bad:
            print("DOES NOT RESOLVE: " + b, file=sys.stderr)
        return 1 if bad else 0

    if args.licences:
        return _write_licences(BASE_LOCK.read_text(encoding="utf-8"))

    if args.base_lock:
        lock_text = (AGENTS / "requirements.lock").read_text(encoding="utf-8")
        base_text = compile_base_lock(lock_text)
        bad_sdk = check_sdk_modules(base_text)
        record, bad_lic = read_licences(base_text)
        if bad_sdk or bad_lic:
            print("REFUSING to write agents/base.lock:", file=sys.stderr)
            for b in bad_sdk + bad_lic:
                print("  " + b, file=sys.stderr)
            return 1
        BASE_LOCK.write_text(base_text, encoding="utf-8", newline="\n")
        BASE_LICENCES.write_text(licences_text(record), encoding="utf-8", newline="\n")
        print("wrote " + BASE_LOCK.relative_to(CORE).as_posix())
        print("wrote " + BASE_LICENCES.relative_to(CORE).as_posix())
        return 0

    if args.check:
        # Files only, never the installed Python: the same answer on every machine.
        base_text = BASE_LOCK.read_text(encoding="utf-8") if BASE_LOCK.exists() else ""
        lock_path = AGENTS / "requirements.lock"
        lock_text = lock_path.read_text(encoding="utf-8") if lock_path.exists() else ""
        stale_base = check_base_lock(lock_text, base_text)
        stale_base += check_sdk_modules(base_text)
        lic_text = BASE_LICENCES.read_text(encoding="utf-8") if BASE_LICENCES.exists() else ""
        stale_base += check_licences(base_text, lic_text)
        if stale_base:
            print("STALE agents/base.lock (run scripts/gen_agent_requirements.py --base-lock):", file=sys.stderr)
            for b in stale_base:
                print("  " + b, file=sys.stderr)
        drift = check_requirements(base_text, lock_text, _committed_agents())
        if drift:
            print("STALE requirements (run scripts/gen_agent_requirements.py from an env matching base.lock):",
                  file=sys.stderr)
            for d in drift:
                print("  " + d, file=sys.stderr)
        if drift or stale_base:
            return 1
        print("requirements up to date")
        return 0

    files = generate()
    drift = []
    for path, content in files.items():
        existing = path.read_text(encoding="utf-8") if path.exists() else None
        if existing != content:
            drift.append(path)
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content, encoding="utf-8", newline="\n")

    rel = lambda p: p.relative_to(CORE).as_posix()
    for p in sorted(files, key=lambda p: p.as_posix()):
        print(("wrote " if p in drift else "ok    ") + rel(p))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
