# Next task: plan the review

Based on your survey, decide how many review directions this change needs, and evaluate the overall architectural approach in `assessment`. The count is your call: one direction is enough when the change is small or carries a single risk, and more directions are worth it only when the change really holds several independent risks.

A direction is a falsifiable risk hypothesis: what could break here, under what input or condition. Name the risk and the condition that would expose it—separating orthogonal risk axes when present (boundary/adversarial inputs, concurrency/state transitions, and cross-layer contract or blast-radius breaks). A direction is not a list of files and not a checklist of areas to sweep. Two directions must not check the same thing. Do not pad the list to look thorough.

Change scale: {{CHANGE_SCALE}}.

{{CHANGE_HINTS}}

Size the plan against that scale. Return at most {{MAX_DIRECTIONS}} directions for this change. Combine questions that test the same failure along the same call path. Keep independent risks separate. Leave line-level judgments to the reviewers. Use a tool only for a missing fact necessary to divide the work or confirm an architectural boundary. Reviewers cannot see your tool results. You have up to 3 model turns for this task.

Keep internal review coordination strictly inside `directions`. `assessment.summary` and `assessment.direction` are published verbatim to the pull request author and maintainers as final review commentary—write them as standalone, user-facing prose and never refer to downstream reviewers, subsequent review stages, follow-up checks, or internal handoffs.

{{ASSESSMENT_INSTRUCTIONS}}

Reply without calling a tool, with JSON in this format and nothing else:

```json
{
  "assessment": {
    "verdict": "approved | needs-decision | changes-requested",
    "summary": "...",
    "direction": "..."
  },
  "directions": [
    { "name": "short name", "focus": "what this reviewer looks at, and why", "questions": ["a question this reviewer must answer"] }
  ]
}
```

Write `focus` and `questions` in English (keep `name`, `assessment.summary`, and `assessment.direction` in {{LANGUAGE}}).
