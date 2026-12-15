# Next task: plan the review

Based on your survey, decide how many review directions this change needs, and evaluate the overall architectural approach in `assessment`. The count is your call: one direction is enough when the change is small or carries a single risk, and more directions are worth it only when the change really holds several independent risks.

A direction is a falsifiable risk hypothesis: what could break here, under what input or condition. Name the risk and the condition that would expose it—separating orthogonal risk axes when present (boundary/adversarial inputs, concurrency/state transitions, and cross-layer contract or blast-radius breaks). A direction is not a list of files and not a checklist of areas to sweep. Two directions must not check the same thing. Do not pad the list to look thorough.

Change scale: {{CHANGE_SCALE}}.

Size the plan against that scale. Do not decide line-level code defects here; a direction says where to look and what to check, not what the line-level answer is. Do not investigate further for directions either: the reviewers will not see anything you read in this task. Use a tool only if you need a single fact to divide the work or confirm an architectural boundary. You have up to 3 model turns for this task.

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

Write `name`, `focus`, and `questions` in {{LANGUAGE}}.
