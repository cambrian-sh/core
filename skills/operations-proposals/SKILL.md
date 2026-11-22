---
name: operations-proposals
description: Propose an operations rule, monitor or business action through its tool so a person can approve it. Use when asked to propose, create, set up or add a rule, a monitor, an alert or an action on operational records.
version: 1.0.0
trust: builtin
scope: []
tools:
  - list_objects
  - get_object
  - evaluate_rule
  - propose_rule
  - propose_monitor
  - propose_action
  - get_action
  - declare_model_use
---

# Operations proposals

A rule, a monitor or an action exists only when its tool proposed it. A design
written in your reply, or saved to a file, proposes nothing: nobody is asked to
approve it and nothing runs. So you either call the proposing tool, or you say
plainly that nothing was created and why.

## 1. Find the objects

Use `list_objects` to learn the kind the request is about (orders, customers,
cases) and to collect a few real object ids. Use `get_object` on one of them to
see its properties and their names. The rule's inputs and the backtest's
entities come from these results, never from a guess.

## 2. Propose a rule

Call `propose_rule` with:

- `rule`: the next version of the rule (`version` 1 for a new one), a CEL
  boolean `expression` over declared `inputs` (each input names a variable and
  a property of the kind, with a window when it summarises a history), `kind`
  hard or soft, its `source`, the `owner` who approves it (`user:<id>`; ask the
  person who it is when you do not know), `valid_from` and a short `rationale`;
- `backtest`: the object ids from step 1, a `from`/`to` window, a `step` such as
  `24h`, and `max_evaluations`;
- `expiry_hours`: how long the approval stays open.

If the tool refuses, read its reason, fix the arguments and call it again. Use
`evaluate_rule` when the person asks how an existing rule judges an object now.

## 3. Propose a monitor

A monitor watches objects with one approved rule. If the rule it needs is not
approved yet, propose the rule first and tell the person the monitor can be
proposed once the rule is approved. Otherwise call `propose_monitor` with the
rule id and version, the trigger, the hysteresis band, cooldown, response time
and escalation steps — there are no defaults — and the backtest.

## 4. Propose an action

Call `propose_action` for a declared business action on one record. It is
routed to a person for approval and never sent before that. Read its state
later with `get_action`.

## 5. Ask for a model use

When a person asks you to use, serve or show a trained model's predictions on
objects, call `declare_model_use` with the use's name, the model id, the object
kind it answers about, the oldest answer still shown as fresh
(`max_age_hours`) and `expiry_hours`. The model's area owner approves the use;
you cannot. Until then nothing is shown.

## 6. Report

Say what you proposed or asked for: its id and version, the backtest counts the tool
returned, and that it waits for the owner's approval. If a proposing tool is not
on your menu, or it kept refusing, say that no rule, monitor or action was
created and what is missing. Never describe a proposal as set up when no tool
call made it.
