# Next task: plan the review

Plan independent review directions from the survey before writing the architectural assessment. Assign each failure path to one reviewer. For shared code, name the boundary in each focus and distinguish the triggers or outcomes. Use a short name that tells the other reviewers what this direction owns. Refer to the survey's locations for shared facts. Leave only missing checks in the questions.

Change scale: {{CHANGE_SCALE}} ({{CHANGE_TIER}}).

{{CHANGE_HINTS}}

Split the review into as many focused, independent directions as the change warrants so each reviewer stays bounded in scope and fast to verify. A small, isolated change may need only one direction. When a change spans multiple subsystems, entry points, file groups, or risk axes, create separate directions for each independent responsibility or failure mode instead of bundling them together. For large and xlarge changes, split even a single large module by independent failure modes such as parsing boundaries, state transitions, and contracts with callers. An xlarge plan must have at least two distinct directions. Avoid broad catch-all reviews.

Name a falsifiable risk and the condition that would expose it. Give each reviewer at most 3 focused questions on that risk. Combine checks along the same failure path, separate unrelated risks, and avoid duplicate work. Leave line-level judgments to the reviewers. Use a tool only for a missing fact necessary to divide the work or confirm an architectural boundary. Reviewers cannot see your tool results. You have up to 3 model turns for this task.

For a file-specific direction, add an optional `files` array with exact paths from the diff. List the files assigned to that reviewer, keeping file ownership disjoint across directions wherever possible so sibling reviewers do not redundantly read the same non-surveyed files. Mention supporting files in the questions. Omit `files` for cross-cutting work.

Keep internal review coordination strictly inside `directions`. `assessment.summary` and `assessment.direction` are published verbatim to the pull request author and maintainers as final review commentary—write them as standalone, user-facing prose and never refer to downstream reviewers, subsequent review stages, follow-up checks, or internal handoffs.

Use the earlier `## Diff` section and survey as evidence, including on format retries. For `needs-decision`, describe the specific changed behavior that requires a maintainer decision. Include a top-level `decision_basis` object citing one relevant reviewed hunk. Copy its exact repository-relative `path` and the first number after `@@ head` (or `@@ head after` for a deletion) as `head_start`. Omit this internal citation for other verdicts or changes with no hunks. Review logistics and missing review input are internal issues. Keep them out of the assessment.

{{ASSESSMENT_INSTRUCTIONS}}

Reply without calling a tool, with JSON in this format and nothing else:
Choose exactly one verdict. Both summary and direction must be JSON strings. Keep the introduction on one line. Use escaped \n for additional direction context. Omit optional files when unscoped. The example illustrates the shape only. Choose the actual risks, direction count and verdict from the evidence.

```json
{
  "directions": [
    { "name": "input validation", "focus": "Malformed input may reach storage before validation.", "questions": ["Can an invalid request write a record?"] },
    { "name": "cleanup", "focus": "Cancellation after allocation may leak the resource.", "questions": ["Who releases the handle when the request is canceled?"] }
  ],
  "decision_basis": { "path": "request.go", "head_start": 24 },
  "assessment": {
    "verdict": "needs-decision",
    "summary": "Validates requests before dispatch so malformed input never reaches workers.",
    "direction": "Which layer should own cleanup?"
  }
}
```

Write `focus` and `questions` in English (keep `name`, `assessment.summary`, and `assessment.direction` in {{LANGUAGE}}).
