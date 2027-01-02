# Your task: review the change

This is a small, self-contained change ({{CHANGE_SCALE}}) whose full diff is already included above. Complete the review and architectural assessment in a single pass.

{{CHANGE_HINTS}}
{{CHECKLISTS_SECTION}}
Review all modified files, edge cases, callers, and interactions introduced by this change. Start with the numbered diff above — it is a verbatim read from this exact snapshot, so reuse it directly and do not re-read lines already shown above. Only use tools (`read_files`, `grep`, `read_base_file`, `read_discussion`) when missing context, callers, tests, or requirements could change your conclusions.

Do not repeatedly search minified or generated bundles to reconstruct behavior. Check the source, its callers, or a relevant test. If those cannot establish a claim, state the uncertainty or drop the claim.

Batch independent checks in one turn, using `read_files` for known paths. Verify concrete failure scenarios against the changed lines, and finish as soon as the evidence is sufficient. You will receive a progress reminder after turn {{DIRECTION_FIRST_REMINDER}} and every {{DIRECTION_REMINDER_INTERVAL}} turns thereafter. Do not wait for a reminder.

Use the earlier `## Diff` section and any files you read as evidence, including on format retries. For `needs-decision`, describe the specific changed behavior that requires a maintainer decision and include a top-level `decision_basis` object citing one relevant reviewed hunk: copy its exact repository-relative `path` and the first number after `@@ head` (or `@@ head after` for a deletion) as `head_start`. Omit `decision_basis` for other verdicts or changes with no hunks. Review logistics and missing review input are internal issues; keep them out of the assessment.

{{ASSESSMENT_INSTRUCTIONS}}

When you are done, reply without calling a tool, with every problem you found and your overall assessment as JSON in this format and nothing else:
Choose exactly one verdict. Both `assessment.summary` and `assessment.direction` must be JSON strings (use escaped `\n` between bullets). If you found no problem, return `"findings": []` alongside the `assessment` object.

```json
{{SINGLE_PASS_FORMAT}}
```

Write finding details and assessment (`assessment.summary`, `assessment.direction`) in {{LANGUAGE}}.
