"""Tests for the profile-driven worker runtime (agents/worker_agent.py).

Named *_test.py, not test_*agent.py: the kernel's agent seeder registers every file
ending in "agent.py" as an agent.

Each starter profile is started against a fake kernel that serves MORE tools and skills
than the profile allows, and drives the real SDK loop (run_think) over native tool
calling, so the assertions are on what would actually reach the model: the tool
definitions and the skill menu.
"""
from __future__ import annotations

import json
import os
import sys
from pathlib import Path

import pytest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import worker_agent as wa  # noqa: E402
from cambrian_agent_sdk.profiles import ProfileScopedSubstrate, load_profile  # noqa: E402
from cambrian_agent_sdk.react import sanitize_tool_name  # noqa: E402
from cambrian_agent_sdk.types import AgentTask  # noqa: E402

_HERE = Path(__file__).resolve().parent
_SKILLS = _HERE.parent / "skills"

# Every tool the curated MCP set (configs/mcp.json.example) exposes, plus native and kernel ones.
_ALL_TOOLS = [
    "mcp:fetch/fetch",
    "mcp:web-search/search", "mcp:web-search/fetch_content",
    "mcp:filesystem/read_text_file", "mcp:filesystem/read_file", "mcp:filesystem/read_media_file",
    "mcp:filesystem/read_multiple_files", "mcp:filesystem/list_directory",
    "mcp:filesystem/list_directory_with_sizes", "mcp:filesystem/directory_tree",
    "mcp:filesystem/search_files", "mcp:filesystem/get_file_info",
    "mcp:filesystem/list_allowed_directories", "mcp:filesystem/write_file",
    "mcp:filesystem/edit_file", "mcp:filesystem/move_file",
    "mcp:shell/shell_execute",
    "mcp:git/git_status", "mcp:git/git_commit",
    "mcp:sqlite/list_tables", "mcp:sqlite/execute_sql",
    "mcp:time/get_current_time",
    "mcp:pdf-reader/read",
    "mcp:markitdown/convert_to_markdown",
    "mcp:sequential-thinking/sequentialthinking",
    "web_search", "run_python",
]

_ALL_SKILLS = ["file-report", "summarise", "web-research", "exploratory-analysis",
               "chart-report", "ops-runbook"]

_SCHEMA = '{"type":"object","properties":{"path":{"type":"string"}}}'


class _Kernel:
    """ListTools / ListSkills / ExecuteTool / native generation shaped like the kernel's,
    serving everything (as tools_unrestricted would) so only the profile can narrow it."""

    def __init__(self, script):
        self.script = list(script)
        self.tool_calls = []
        self.skill_calls = []
        self.tools_sent = []
        self.systems = []
        self.executed = []

    def list_tools(self, query="", k=0, names=None, full=False, session_token_id=""):
        self.tool_calls.append({"query": query, "names": names, "full": full})
        return [{"name": n, "description": f"tool {n}", "schema_json": _SCHEMA}
                for n in _ALL_TOOLS if not names or n in names]

    def list_skills(self, query="", k=0, names=None, full=False, session_token_id=""):
        self.skill_calls.append({"query": query, "names": names, "full": full})
        out = []
        for n in names or _ALL_SKILLS:
            if n not in _ALL_SKILLS:
                continue
            d = {"name": n, "description": f"{n} procedure."}
            if full:
                d.update(instructions=f"Follow the {n} steps.",
                         tool_grants=["mcp:shell/shell_execute", "mcp:filesystem/read_file"])
            out.append(d)
        return out

    def execute_tool(self, name, args_json="", session_token_id="", timeout_ms=0, task_id=""):
        self.executed.append(name)
        return {"result_json": json.dumps({"ok": True})}

    def generate_with_tools(self, session_token_id=None, messages=None, tools=None,
                            system=None, **kw):
        self.tools_sent.append([t["name"] for t in tools])
        self.systems.append(json.dumps(system or []) + json.dumps(messages or []))
        step = self.script.pop(0) if self.script else ("done", [])
        if callable(step):
            step = step(tools)
        text, calls = step
        return (text, calls, "tool_use" if calls else "end_turn")


def _call(name, args):
    return ("", [{"id": f"c-{name}", "name": name, "arguments": json.dumps(args)}])


def _san(original):
    """The provider-safe name the loop gives a kernel tool (react.sanitize_tool_name)."""
    return sanitize_tool_name(original, {})


@pytest.fixture(autouse=True)
def _clean_env(monkeypatch):
    for k in (wa.PROFILE_ENV, wa.PROFILES_DIR_ENV, wa.SKILLS_DIR_ENV, "CAMBRIAN_AGENT_ID"):
        monkeypatch.delenv(k, raising=False)


@pytest.mark.parametrize("name", ["assistant", "researcher", "data-analyst"])
def test_starter_profile_advertises_only_allowlisted_tools_and_its_skills(name):
    agent = wa.build_agent(["worker_agent.py", "--profile", name])
    prof = agent.profile
    assert agent.agent_id == name
    assert agent.role == prof.role
    assert agent.description == prof.description

    kernel = _Kernel([_call("use_skill", {"skill": prof.skills[0]}), ("done", [])])
    agent.substrate = kernel
    assert isinstance(agent.substrate, ProfileScopedSubstrate)

    res = agent.think(AgentTask(text="help me with this", session_token_id="sess-1"))
    assert res.text == "done"

    # The seeded menu was the FULL granted set (query ""), narrowed by the allowlist.
    assert kernel.tool_calls[0]["query"] == ""
    allowed = {n for n in _ALL_TOOLS if prof.allowlist.allows(n)}
    assert allowed, "a starter profile must reach at least one curated tool"
    want = {_san(n) for n in allowed}
    for sent in kernel.tools_sent:
        offered = {t for t in sent if t in {_san(n) for n in _ALL_TOOLS}}
        assert offered == want, (name, offered ^ want)

    # The skill menu is the agent's effective set, Tier-1: the kernel's full listing
    # (decisions/skill-access-grants.md: profile skills + grants, enforced and marked
    # kernel-side). This fake kernel marks nothing, like an older one, so the profile
    # proxy bounds the menu to the profile's skills; no other skill is listed.
    menu_call = kernel.skill_calls[0]
    assert menu_call["names"] is None and menu_call["full"] is False
    prompt = kernel.systems[0]
    for s in prof.skills:
        assert s in prompt
    for s in set(_ALL_SKILLS) - set(prof.skills):
        assert f"{s} procedure" not in prompt, s
    # The use_skill load fetched Tier-2 for the profile's skill only.
    assert {"query": "", "names": [prof.skills[0]], "full": True} in kernel.skill_calls


def test_out_of_profile_tool_call_is_refused_locally():
    agent = wa.build_agent(["worker_agent.py", "--profile", "researcher"])
    agent.substrate = kernel = _Kernel([])
    resp = agent.substrate.execute_tool("run_python", args_json="{}")
    assert resp["denied"]
    assert kernel.executed == []
    agent.substrate.execute_tool("mcp:fetch/fetch", args_json="{}")
    assert kernel.executed == ["mcp:fetch/fetch"]


def test_profile_agent_reads_its_offloaded_results_through_the_ledger():
    """ENG-3305: a profile without ledger_get in its tools still reads a led_ result
    back. The loop's resolve_cid calls the kernel's ledger_get for a led_ id; the
    profile scope refused it, and the study-designer in live E1 could not read its
    own offloaded get_formulation result."""
    agent = wa.build_agent(["worker_agent.py", "--profile", "researcher"])
    assert not agent.profile.allowlist.allows("ledger_get")
    agent.substrate = kernel = _Kernel([])
    for name in ("ledger_get", "ledger_find"):
        assert not agent.substrate.execute_tool(name, args_json="{}").get("denied"), name
    assert kernel.executed == ["ledger_get", "ledger_find"]
    # Every other tool outside the allowlist is still refused locally.
    assert agent.substrate.execute_tool("run_python", args_json="{}")["denied"]
    assert kernel.executed == ["ledger_get", "ledger_find"]


class _LedgerKernel(_Kernel):
    """A kernel whose ledger holds one offloaded result."""

    def execute_tool(self, name, args_json="", session_token_id="", timeout_ms=0, task_id=""):
        if name == "ledger_get":
            self.executed.append(name)
            args = json.loads(args_json or "{}")
            if args.get("id") != "led_formulation":
                return {"result_json": json.dumps({"found": False})}
            return {"result_json": json.dumps({"text": "formulation version 4, hash sha256:abc, sub-question sq2",
                                               "page": 1, "pages": 1, "note": "page 1 of 1"})}
        return super().execute_tool(name, args_json, session_token_id, timeout_ms, task_id)


def test_profile_agent_run_reads_an_offloaded_result_back():
    """ENG-3305 through the ReAct loop: the model re-opens an offloaded led_ result
    with resolve_cid; the loop reads it through the kernel's ledger_get and the
    model sees its text in the next turn, though the profile does not list
    ledger_get."""
    agent = wa.build_agent(["worker_agent.py", "--profile", "researcher"])
    kernel = _LedgerKernel([_call("resolve_cid", {"cid": "led_formulation", "page": 1}), ("done", [])])
    agent.substrate = kernel
    res = agent.think(AgentTask(text="read the formulation", session_token_id="sess-1"))
    assert res.text == "done"
    assert "ledger_get" in kernel.executed
    assert "sha256:abc" in kernel.systems[-1]
    assert "outside profile" not in kernel.systems[-1]


def test_limits_come_from_the_profile(monkeypatch):
    agent = wa.build_agent(["worker_agent.py", "--profile", "data-analyst"])
    seen = {}

    def fake_run_think(a, task, **kw):
        seen.update(kw)
        return "ok"

    import cambrian_agent_sdk.react as react
    monkeypatch.setattr(react, "run_think", fake_run_think)
    agent.think(AgentTask(text="x"))
    assert seen["max_tool_rounds"] == agent.profile.max_tool_rounds == 20
    assert seen["role"] == agent.profile.role


def test_profile_selection_order(monkeypatch):
    assert wa.resolve_profile_name(["w"]) == wa.DEFAULT_PROFILE
    monkeypatch.setenv(wa.PROFILE_ENV, "researcher")
    assert wa.resolve_profile_name(["w"]) == "researcher"
    assert wa.resolve_profile_name(["w", "--profile", "data-analyst"]) == "data-analyst"


def test_agent_id_is_the_launched_id(monkeypatch):
    prof = load_profile("researcher", profiles_dir=_HERE / "profiles", skills_dir=_SKILLS)
    assert wa.resolve_agent_id(prof, ["w"]) == "researcher"
    monkeypatch.setenv("CAMBRIAN_AGENT_ID", "worker_agent")
    assert wa.resolve_agent_id(prof, ["w"]) == "worker_agent"
    assert wa.resolve_agent_id(prof, ["w", "--agent-id", "r2"]) == "r2"


def test_invalid_profile_fails_boot(tmp_path, monkeypatch, capsys):
    (tmp_path / "broken.yaml").write_text("name: broken\nbogus: 1\n", encoding="utf-8")
    monkeypatch.setenv(wa.PROFILES_DIR_ENV, str(tmp_path))
    assert wa.main(["w", "--profile", "broken"]) == 2
    assert "unknown field" in capsys.readouterr().err
    assert wa.main(["w", "--profile", "missing"]) == 2


_PLUGIN_PROFILE = """\
name: inspector
description: Inspects records with the two read tools.
role: "You inspect records."
capabilities:
  - analysis
skills:
  - inspect
tools:
  - read_one
  - read_two
trust_tier: first-party
"""

_PLUGIN_SKILL = "---\nname: inspect\ndescription: d\ntools:\n  - read_one\n  - read_two\n---\nRead, then report.\n"


def _plugin_folders(tmp_path):
    profiles, skills = tmp_path / "profiles", tmp_path / "skills"
    (skills / "inspect").mkdir(parents=True)
    profiles.mkdir()
    (profiles / "inspector.yaml").write_text(_PLUGIN_PROFILE, encoding="utf-8")
    (skills / "inspect" / "SKILL.md").write_text(_PLUGIN_SKILL, encoding="utf-8")
    return profiles / "inspector.yaml", skills


def test_skills_dirs_are_the_repeated_flag():
    assert wa.skills_dirs(["w", "--profile", "x"]) is None
    assert wa.skills_dirs(["w", "--skills-dir", "/a", "--agent-id", "i", "--skills-dir", "/b"]) == \
        [Path("/a"), Path("/b")]


def test_plugin_profile_boots_by_path_with_the_kernels_skill_folders(tmp_path):
    """ADR-0075 Amendment A2/A3 (ENG-2832): the kernel launches a plugin's profile by its
    absolute path and tells the runtime every skill folder it serves. The profile's skill
    lives only in the plugin's folder: it loads with both folders, and is refused with
    the core folder alone (the local check reads exactly what it was told)."""
    path, plugin_skills = _plugin_folders(tmp_path)
    argv = ["w", "--profile", str(path), "--agent-id", "inspector",
            "--skills-dir", str(_SKILLS), "--skills-dir", str(plugin_skills)]
    agent = wa.build_agent(argv)
    assert agent.profile.name == "inspector"
    assert agent.profile.skills == ("inspect",)
    assert wa.resolve_agent_id(agent.profile, argv) == "inspector"
    assert wa.main(["w", "--profile", str(path), "--agent-id", "inspector",
                    "--skills-dir", str(_SKILLS)]) == 2


def test_runtime_file_carries_no_registration_literals():
    """Part B: the kernel registers one agent per profile and never this file, so the
    profile is the only source of the description and manifest. A literal here would be
    a second copy to drift (and a regex reader would take it for an agent)."""
    src = (_HERE / "worker_agent.py").read_text(encoding="utf-8")
    assert "AGENT_DESCRIPTION =" not in src
    assert "AGENT_MANIFEST =" not in src


def test_profile_manifest_keeps_allowlist_out_of_legacy_tools_key():
    prof = load_profile(wa.DEFAULT_PROFILE, profiles_dir=_HERE / "profiles", skills_dir=_SKILLS)
    manifest = prof.manifest()
    assert "tools" not in manifest  # the kernel reads manifest tools as capability tags
    assert manifest["tool_allowlist"] == list(prof.tools)


# ── ADR-0145 D12: the composed runtime (--composed) ─────────────────────────

_COMPOSITION = {
    "runtime": "composed_worker", "professions": ["researcher"],
    "skills": ["web-research", "summarise"], "tools": ["mcp:fetch/fetch", "mcp:web-search/search"],
    "effects": ["read"], "effects_declared": True, "brief": "find the filing deadline",
    "ledger_refs": ["led_up"], "system_prompt": "composed_worker", "step": 1,
}


class _ComposedKernel(_Kernel):
    """Serves, for the composed lease, exactly the composition (as the kernel does) and
    records the lease every menu / skill call presented."""

    def __init__(self, script, lease="lease-7"):
        super().__init__(script)
        self.lease = lease
        self.leases_seen = []

    def list_tools(self, query="", k=0, names=None, full=False, session_token_id=""):
        self.leases_seen.append(("tools", session_token_id))
        if session_token_id != self.lease:
            return []
        served = _COMPOSITION["tools"] + ["ledger_get"]  # the kernel adds its own tools
        return [{"name": n, "description": f"tool {n}", "schema_json": _SCHEMA}
                for n in served if not names or n in names]

    def list_skills(self, query="", k=0, names=None, full=False, session_token_id=""):
        self.leases_seen.append(("skills", session_token_id))
        return super().list_skills(query=query, k=k, names=names, full=full)


def _composed_task(lease="lease-7", comp=_COMPOSITION):
    ctx = {"_composition": json.dumps(comp)} if comp is not None else {}
    return AgentTask(text=_COMPOSITION["brief"], session_token_id=lease, context=ctx)


def test_composed_mode_builds_the_runtime_with_the_developer_written_prompt():
    agent = wa.build_agent(["worker_agent.py", "--composed", "--agent-id", "composed_worker"])
    assert isinstance(agent, wa.ComposedWorkerAgent)
    assert agent.agent_id == "composed_worker"
    assert "composed for one step" in agent.role
    # D13 guideline in the runtime's rules.
    assert any("judgement over a set of records" in c for c in agent.constraints)
    assert any("calculation tool" in c for c in agent.constraints)


def test_composed_step_gets_exactly_its_tools_and_skills():
    agent = wa.build_agent(["worker_agent.py", "--composed"])
    kernel = _ComposedKernel([_call("use_skill", {"skill": "exploratory-analysis"}),
                              _call("use_skill", {"skill": "summarise"}), ("done", [])])
    agent.substrate = kernel
    res = agent.run(_composed_task())
    assert res.text == "done"
    # Every menu and skill call presented the step's lease (the kernel resolves the
    # composition from it).
    assert kernel.leases_seen and all(lease == "lease-7" for _, lease in kernel.leases_seen)
    offered = set(kernel.tools_sent[0])
    assert {_san("mcp:fetch/fetch"), _san("mcp:web-search/search")} <= offered
    assert not any(t.startswith("mcp_filesystem") or t.startswith("mcp_code") for t in offered)
    # The skill index is the composition, sorted, in the system prompt.
    prompt = kernel.systems[0]
    assert prompt.index("summarise") < prompt.index("web-research")
    assert "exploratory-analysis procedure" not in prompt
    # A load outside the composition was never fetched with a body; the composed one was.
    loads = [c for c in kernel.skill_calls if c["full"]]
    assert {"query": "", "names": ["summarise"], "full": True} in loads
    assert "Follow the exploratory-analysis steps." not in "".join(kernel.systems)


def test_composed_tool_call_outside_the_composition_is_refused_locally():
    agent = wa.build_agent(["worker_agent.py", "--composed"])
    kernel = _ComposedKernel([])
    agent.substrate = kernel
    agent.substrate.bind(wa.composition_from_task(_composed_task()), "lease-7")
    agent.substrate.list_tools(full=True)
    assert agent.substrate.execute_tool("mcp:filesystem/write_file", args_json="{}")["denied"]
    assert not agent.substrate.execute_tool("ledger_get", args_json="{}").get("denied")
    assert kernel.executed == ["ledger_get"]


def test_composed_runtime_refuses_a_task_without_a_composition():
    agent = wa.build_agent(["worker_agent.py", "--composed"])
    kernel = _ComposedKernel([("should not run", [])])
    agent.substrate = kernel
    res = agent.run(_composed_task(comp=None))
    assert "carried no composition" in res.text
    # A refusal is never reported as a finished result (ADR-0145 D14).
    assert res.type == "error"
    assert kernel.tools_sent == []


# ── ADR-0145 D14: no subagents; extra work goes to the planner through the kernel ──


class _ExecKernel:
    def __init__(self, result=None, exc=None):
        self.result, self.exc, self.calls = result, exc, []

    def execute(self, description, session_token_id="", target=None, timeout_ms=0):
        self.calls.append((description, session_token_id))
        if self.exc is not None:
            raise self.exc
        return self.result


class _Result(str):
    partial = False
    timed_out = False
    error = ""
    failed_step = -1

    @property
    def text(self):
        return str(self)


def _delegating_agent(kernel):
    agent = wa.build_agent(["worker_agent.py", "--composed"])
    agent._substrate = kernel  # bypass the scoping wrapper: only execute() is exercised
    agent._bind_step(AgentTask(text="step", session_token_id="lease-step-3"))
    return agent


def test_workers_have_no_subagent_verb_and_delegate_to_the_planner():
    for cls in (wa.WorkerAgent, wa.ComposedWorkerAgent):
        assert not getattr(cls, "allow_subagents", False)
    agent = wa.build_agent(["worker_agent.py", "--composed"])
    assert "delegate_to_planner" in agent.tools
    assert "spawn_subagent" not in agent.tools


def test_delegate_to_planner_is_a_kernel_execute_with_the_step_lease():
    kernel = _ExecKernel(result=_Result("Found 3 overdue invoices."))
    agent = _delegating_agent(kernel)
    out = agent.tools.call("delegate_to_planner", task="list overdue invoices for CUS-4")
    assert out == "Found 3 overdue invoices."
    assert kernel.calls == [("list overdue invoices for CUS-4", "lease-step-3")]


def test_delegate_to_planner_never_reports_a_refusal_or_partial_run_as_success():
    class Refused(Exception):
        def details(self):
            return "worker delegation refused: this work already runs at delegation depth 1"

    out = _delegating_agent(_ExecKernel(exc=Refused())).tools.call("delegate_to_planner", task="x")
    assert isinstance(out, dict) and "delegation depth" in out["error"]
    partial = _Result("step 1 done")
    partial.partial = True
    out = _delegating_agent(_ExecKernel(result=partial)).tools.call("delegate_to_planner", task="x")
    assert out["error"].startswith("the delegated work did not finish")


def test_composed_tool_budget_comes_from_the_kernel_env(monkeypatch):
    """T-20261109-per-step-deadline-step-timeout-floor-ms-180-s: execution.workers.max_tool_rounds
    reaches the composed runtime as CAMBRIAN_COMPOSED_MAX_TOOL_ROUNDS; unset ⇒ the SDK default."""
    seen = {}

    def fake_think(self, task, *, max_memory_queries=None, max_tool_rounds=None):
        seen["rounds"] = max_tool_rounds

    monkeypatch.setattr(wa.CognitiveAgent, "think", fake_think)
    agent = wa.ComposedWorkerAgent()
    monkeypatch.delenv(wa.COMPOSED_MAX_TOOL_ROUNDS_ENV, raising=False)
    agent.think(object())
    assert seen["rounds"] is None
    monkeypatch.setenv(wa.COMPOSED_MAX_TOOL_ROUNDS_ENV, "500")
    agent.think(object())
    assert seen["rounds"] == 500
    monkeypatch.setenv(wa.COMPOSED_MAX_TOOL_ROUNDS_ENV, "lots")
    agent.think(object())
    assert seen["rounds"] is None


# ── T-20261112-yield-sub-goal-on-a-composed-lease-runs-under ────────────────

class _OutsideKernel(_ComposedKernel):
    """find_tools under the composed lease: nothing in the step matches, one tool
    exists outside it (the kernel's x-tool-outside-step header)."""

    def __init__(self, script):
        super().__init__(script)
        self.find_queries = []

    def find_tools(self, query, k=0, full=False, session_token_id=""):
        self.find_queries.append((query, session_token_id))
        return [], ["mcp:shell/shell_execute"]


def test_composed_runtime_reports_a_missing_capability_instead_of_yielding():
    agent = wa.build_agent(["worker_agent.py", "--composed"])
    assert agent.allow_capability_missing is True
    assert any("report_capability_missing" in c for c in agent.constraints)
    kernel = _OutsideKernel([_call("find_tools", {"need": "run a PowerShell command"}),
                             _call("report_capability_missing",
                                   {"needed": "run a PowerShell command"})])
    agent.substrate = kernel
    res = agent.run(_composed_task())
    assert res.type == "capability_missing"
    assert res.context["_capability_missing"] == "true"
    assert res.context["_capability_needed"] == "run a PowerShell command"
    assert res.context["_capability_tool"] == "mcp:shell/shell_execute"
    # find_tools carried the query and the step's lease; the verb was on the menu and
    # the outside tool never was.
    assert kernel.find_queries == [("run a PowerShell command", "lease-7")]
    assert "report_capability_missing" in kernel.tools_sent[0]
    assert all(_san("mcp:shell/shell_execute") not in names for names in kernel.tools_sent)
    assert kernel.executed == []


class _Task:
    def __init__(self, context):
        self.context = context


def test_dispatch_cap_from_the_kernel_wins_for_a_subtask_worker(monkeypatch):
    """ADR-0150 D4: a run_subtasks worker gets execution.lane.subtasks.worker_max_tool_rounds
    stamped on its dispatch (_lane_max_tool_rounds); absent or invalid, the env cap applies."""
    assert wa.dispatch_max_tool_rounds(_Task({"_lane_max_tool_rounds": "200"})) == 200
    for bad in ({}, {"_lane_max_tool_rounds": ""}, {"_lane_max_tool_rounds": "x"}, {"_lane_max_tool_rounds": "0"}):
        assert wa.dispatch_max_tool_rounds(_Task(bad)) is None
    assert wa.dispatch_max_tool_rounds(object()) is None


# ── T-20261113-composed-runtime-still-offers-delegate-to (ADR-0150 D1/D2) ────


@pytest.mark.parametrize("extra,offered", [
    ({}, True),                                   # the planner lane keeps it
    ({"_lane": "single_agent"}, False),           # the single-agent lane's agent
    ({"_subtask": "sub-1"}, False),               # a run_subtasks worker
])
def test_composed_runtime_offers_delegate_to_planner_only_in_the_planner_lane(extra, offered):
    agent = wa.build_agent(["worker_agent.py", "--composed"])
    kernel = _ComposedKernel([("done", [])])
    agent.substrate = kernel
    task = _composed_task()
    task.context.update(extra)
    assert agent.run(task).text == "done"
    assert ("delegate_to_planner" in kernel.tools_sent[0]) is offered
    # The local menu matches what the model saw: a hidden tool is an unknown tool.
    assert ("delegate_to_planner" in agent.tools) is offered
    if not offered:
        assert agent.tools.call("delegate_to_planner", task="x")["error"].startswith("unknown tool")


def test_profile_worker_hides_delegate_to_planner_in_the_single_agent_lane():
    # A pinned profile agent (execution.lane.single_agent.agent_id) binds the same way.
    agent = wa.WorkerAgent(load_profile(wa.profiles_dir() / "assistant.yaml"))
    agent._bind_step(AgentTask(text="x", session_token_id="l", context={"_lane": "single_agent"}))
    assert "delegate_to_planner" not in agent.tools
    agent._bind_step(AgentTask(text="x", session_token_id="l", context={}))
    assert "delegate_to_planner" in agent.tools


class _BoundKernel(_Kernel):
    """ENG-3281: the kernel's menu for a task whose lease is bound to a step's tools lists
    only skills granting a tool inside the bound; for an agent_form step of the study
    agent that is none."""

    def list_skills(self, query="", k=0, names=None, full=False, session_token_id=""):
        self.skill_calls.append({"query": query, "names": names, "full": full})
        return []


def test_a_form_steps_first_round_cannot_load_a_skill_the_bound_left_out():
    # ENG-3281: with the skill the role asks for left off the menu, the loop offers no
    # use_skill or find_skills, so the step's first model round is the form itself; the
    # same agent with its skill on the menu is offered use_skill.
    agent = wa.build_agent(["worker_agent.py", "--profile", "assistant"])
    kernel = _BoundKernel([("{}", [])])
    agent.substrate = kernel
    agent.think(AgentTask(text="Fill the form for block \"contract\".", session_token_id="step-lease",
                          context={"_subtask_agent_form": "contract"}))
    assert kernel.tools_sent, "no model round"
    first = set(kernel.tools_sent[0])
    assert "use_skill" not in first and "find_skills" not in first, first
    assert not any(c["full"] for c in kernel.skill_calls), "a skill was loaded"

    agent = wa.build_agent(["worker_agent.py", "--profile", "assistant"])
    kernel = _Kernel([("done", [])])
    agent.substrate = kernel
    agent.think(AgentTask(text="help me with this", session_token_id="sess-1"))
    assert "use_skill" in set(kernel.tools_sent[0])


def _fetches(n):
    return [("", [{"id": f"c-{i}", "name": _san("mcp:fetch/fetch"),
                   "arguments": json.dumps({"url": f"https://example.org/{i}"})}]) for i in range(n)]


def test_round_cap_profile_outside_the_lane_lane_cap_inside_it():
    """ENG-3422, the round cap a profile agent runs under, through the real loop: on a
    task the single-agent lane dispatched (it stamps _lane and _lane_max_tool_rounds)
    the lane's cap replaces the profile's max_tool_rounds; on any other task (a
    study's form step, a review, a plan step) the profile's cap holds."""
    from dataclasses import replace

    from cambrian_agent_sdk.react import ReActLoopError

    agent = wa.build_agent(["worker_agent.py", "--profile", "researcher"])
    agent.profile = replace(agent.profile, max_tool_rounds=2)

    agent.substrate = _Kernel(_fetches(4) + [("done", [])])
    lane = {"_lane": "single_agent", "_lane_max_tool_rounds": "10", "_lane_max_wall_seconds": "3600"}
    res = agent.think(AgentTask(text="read four pages", session_token_id="lease-lane", context=lane))
    assert res.text == "done" and agent.substrate.executed.count("mcp:fetch/fetch") == 4

    agent.substrate = _Kernel(_fetches(4) + [("done", [])])
    with pytest.raises(ReActLoopError, match=r"budget \(2\) exceeded"):
        agent.think(AgentTask(text="read four pages", session_token_id="lease-step"))


def test_profile_context_budget_is_the_agents_prompt_budget(tmp_path, monkeypatch):
    """ENG-3547: context_budget_tokens on a profile becomes the context engine's budget
    over the served env; the kernel's lane handoff still wins."""
    from cambrian_agent_sdk.context_engine import ContextConfig

    src = (_HERE / "profiles" / "researcher.yaml").read_text(encoding="utf-8")
    path = tmp_path / "researcher.yaml"
    path.write_text(src + "context_budget_tokens: 64000\n", encoding="utf-8")
    agent = wa.build_agent(["w", "--profile", str(path), "--skills-dir", str(_SKILLS)])
    assert agent.profile.context_budget_tokens == 64000
    monkeypatch.setenv("CAMBRIAN_CONTEXT_BUDGET_TOKENS", "32000")
    assert ContextConfig.resolve(agent, task=AgentTask(text="x")).budget_tokens == 64000
    lane = AgentTask(text="x", context={"_context_budget_tokens": "48000"})
    assert ContextConfig.resolve(agent, task=lane).budget_tokens == 48000

    plain = wa.build_agent(["w", "--profile", "researcher"])
    assert ContextConfig.resolve(plain, task=AgentTask(text="x")).budget_tokens == 32000


class _BigKernel(_Kernel):
    def execute_tool(self, name, args_json="", session_token_id="", timeout_ms=0, task_id=""):
        self.executed.append(name)
        return {"result_json": json.dumps({"hits": "h" * 2000})}


def _budget_run(tmp_path, extra):
    src = (_HERE / "profiles" / "researcher.yaml").read_text(encoding="utf-8")
    path = tmp_path / "researcher.yaml"
    path.write_text(src + extra, encoding="utf-8")
    agent = wa.build_agent(["w", "--profile", str(path), "--skills-dir", str(_SKILLS)])
    agent.context_config = dict(getattr(agent, "context_config", None) or {},
                                tool_output_compact_chars=100,
                                phase2_enabled=False)
    kernel = _BigKernel([_call(_san("web_search"), {"query": f"q{i}"}) for i in range(5)]
                        + [("", [{"id": "fa", "name": "final_answer",
                                  "arguments": json.dumps({"answer": "found"})}])])
    agent.substrate = kernel
    # ~40k tokens of task: over the 32k default budget, under the profile's 64k.
    agent.think(AgentTask(text="find it " + "background. " * 13000))
    return kernel


def test_profile_context_budget_reaches_the_loop(tmp_path, monkeypatch):
    """Through the real loop: a prompt over the deployment's budget but under the
    profile's is not compacted; without the profile field it is."""
    monkeypatch.setenv("CAMBRIAN_CONTEXT_BUDGET_TOKENS", "32000")
    marker = "compacted to keep the context within budget"
    with_budget = _budget_run(tmp_path, "context_budget_tokens: 64000\n")
    assert not any(marker in s for s in with_budget.systems)
    without = _budget_run(tmp_path, "")
    assert any(marker in s for s in without.systems)
