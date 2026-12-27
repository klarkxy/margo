# Next task: plan the review

Plan independent review directions from the survey before writing the architectural assessment.

Change scale: {{CHANGE_SCALE}} ({{CHANGE_TIER}}).

{{CHANGE_HINTS}}

Split the review into as many focused, independent directions as the change warrants so each reviewer stays bounded in scope and fast to verify. A small, isolated change may need only one direction. When a change spans multiple subsystems, entry points, file groups, or risk axes, create separate directions for each independent responsibility or failure mode instead of bundling them together. For large and xlarge changes, split even a single large module by independent failure modes such as parsing boundaries, state transitions, and contracts with callers. An xlarge plan must have at least two distinct directions. Avoid broad catch-all reviews.

Name a falsifiable risk and the condition that would expose it. Give each reviewer at most 3 focused questions on that risk. Combine checks along the same failure path, separate unrelated risks, and avoid duplicate work. Leave line-level judgments to the reviewers. Use a tool only for a missing fact necessary to divide the work or confirm an architectural boundary. Reviewers cannot see your tool results. You have up to 3 model turns for this task.

For a file-specific direction, add an optional `files` array with exact paths from the diff. List the files assigned to that reviewer, keeping file ownership disjoint across directions wherever possible so sibling reviewers do not redundantly read the same non-surveyed files. Mention supporting files in the questions. Omit `files` for cross-cutting work.

Keep internal review coordination strictly inside `directions`. `assessment.summary` and `assessment.direction` are published verbatim to the pull request author and maintainers as final review commentary—write them as standalone, user-facing prose and never refer to downstream reviewers, subsequent review stages, follow-up checks, or internal handoffs.

{{ASSESSMENT_INSTRUCTIONS}}

Reply without calling a tool, with JSON in this format and nothing else:

```json
{
  "directions": [
    { "name": "short name", "focus": "what this reviewer looks at, and why", "questions": ["a question this reviewer must answer"] }
  ],
  "assessment": {
    "verdict": "approved | needs-decision | changes-requested",
    "summary": "...",
    "direction": "..."
  }
}
```

Write `focus` and `questions` in English (keep `name`, `assessment.summary`, and `assessment.direction` in {{LANGUAGE}}).
