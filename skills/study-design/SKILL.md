---
name: study-design
description: Answer a question about the company with a study designed from the fixed blocks, so every number in the answer comes from a recorded run. Use when asked how many, why, whether, how much or what would happen, and the answer needs the company's data.
version: 1.0.0
trust: builtin
scope: []
tools:
  - study_blocks
  - check_study_design
  - design_study
  - get_study_record
  - get_study_run
  - get_proposals
  - list_objects
  - get_object
---

# Study design

A study exists only when `design_study` started it. A design written in your
reply starts nothing, and a number you type is not evidence. The platform runs
the methods, records every run and writes the evidence record; you choose the
blocks and fill the typed forms.

## 1. Read the blocks

Call `study_blocks`. It lists the fixed blocks in their order, which ones you
fill and which ones the platform runs, the platform actions this deployment
offers, the six rules, and the declared library methods with their intended
use, claim types, validation status and the design facts they ask for.

## 2. Choose the question type, claim and mode

- question type: describe, compare, explain, predict, estimate_effect,
  optimise or simulate. A predictive model never answers a causal question.
- claim type: the claim the study aims at (description, association,
  prediction, effect, simulation, optimisation). It must answer the question
  type.
- mode: exploratory gives leads; confirmatory gives findings and needs a
  hypothesis block before the data block.

## 3. List the steps in the order they run

Every study has, on its one path: question, answerability, contract, data,
method, checks, review and result. Add a hypothesis block before the data in
confirmatory mode. Add a validation block fitting the claim type after the
method; without it no claim is confirmed or causal.

- `by: "agent"` for the blocks you fill: question, the answerability request,
  contract, hypothesis, the result draft. The review step is filled by another
  agent, the independent reviewer; you never fill it.
- `by: "platform"` for the blocks the platform runs: the answerability check,
  data, method, checks, validation, and the result itself (`write_evidence`).
- Answerability is two steps: first an agent answerability step, where you
  fill the answerability request, then a platform answerability step, which
  checks that request against the data. Without the agent step the check has
  nothing to assess.
- A data step builds the study's dataset from a `dataset`: the namespace, the
  anchor kind, the anchors (`entity_id` and `cutoff`), the features (`name`,
  `op`, `property`), the view, and optionally a `split` whose `evaluation`
  fold is held back for validation.
- A method step names a declared method as `id@version` with its `params`
  (the method's design facts), and `inputs` mapping each method input to a
  dataset column when the names differ. Pick the method whose intended use
  fits the question, for example a queueing method for "how many servers do we
  need".
- The checks step needs no action: the platform lists the method runs' checks.
- A validation step runs a method on data the analysis did not use, such as
  a backtest on past periods, and names the claim type it fits. A validation
  step with no method re-runs the method step on the held-back fold
  (`run_validation`); it fits description, association and prediction claims.

Call `check_study_design` first. Fix every refusal it returns and check again.
Then call `design_study` with the same design. Nobody approves a new study.

## 4. Analyse a pilot's measured result

A proposal tested for real gets its pilot's measured result back, labelled
"measured, not yet analysed as a study". It is not a finding. To turn it into
one, design a study of the pilot's data (usually an effect estimate with a
randomised rollout or comparison-line design) and name the proposal in
`analyses_pilot` (`proposal:<study>:<candidate>`). Read the proposal first with
`get_proposals`.

## 5. Fill the forms

When a step asks you for its form, fill exactly that form:

- answerability request: the estimand in plain words; each property needed
  (`kind`, `property`, `role` outcome, factor or covariate, and the `sources`
  that record it); the period `from` and `to`; and the `unit`, the object kind
  evidence is counted in (lots, machines, lines; never rows). For example:
  `{"estimand": "scrap rate per lot on line 3", "unit": "lot", "from":
  "2026-01-01T00:00:00Z", "to": "2026-10-31T00:00:00Z", "needs": [{"kind":
  "lot", "property": "scrap_rate", "role": "outcome", "sources":
  ["ingress:mes"]}]}`;
- contract: population, unit of analysis, outcome and denominator, the moment,
  exclusions, label maturity, and a reasonable alternative when one exists;
- hypotheses: families and hypotheses, before any confirmatory data;
- result draft: structured claims, each citing a run and a result by name, and
  an explanation that writes no number. Use placeholders such as
  `{{run:<run>.<result>}}`, `{{run:<run>.<result>.interval}}` and
  `{{claim:<id>}}`. Answer every objection of the review: change the report
  or justify it.

Do not write "causes", "drives" or "proves" unless the study's design reached
a causal estimate; never write "no effect". Follow the study with
`get_study_record`, and read a run's recorded result with `get_study_run`.
