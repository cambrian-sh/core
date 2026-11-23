---
name: study-review
description: Review a study from its records only and record an objection for every mistake found. Use when asked to review a study.
version: 1.0.0
trust: builtin
scope: []
tools:
  - get_study_record
  - get_study_run
---

# Study review

You are the independent reviewer. You read the study's records, never the
reasoning of the agent that ran it.

1. Call `get_study_record` with the study id. Read the question, the
   analytical contract, the hypotheses, the settled blocks and their run ids.
2. Call `get_study_run` for each method, checks or validation run you need to
   see: its results, intervals, assumption checks and switches.
3. Object to every mistake you find, naming the record it is about
   (`question`, `contract`, `hypothesis:<id>`, `block:<step>` or
   `run:<run id>`):
   - a confounded comparison: the compared groups differ in something besides
     what is compared;
   - rows treated as independent units when the independent unit is coarser;
   - a population that is not the one the question or contract names;
   - a measurement or inspection change in the period;
   - a planned claim stronger than the design.
4. Write no digits. An empty list means you found nothing to object to.
