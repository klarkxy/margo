# Next task: plan the review

Based on your survey, decide how many review directions this change needs. The count is your call: one direction is enough when the change is small or carries a single risk, and more directions are worth it only when the change really holds several independent risks.

A direction is a falsifiable risk hypothesis: what could break here, under what input or condition. Name the risk and the condition that would expose it. A direction is not a list of files and not a checklist of areas to sweep. Two directions must not check the same thing. Do not pad the list to look thorough.

Change scale: {{CHANGE_SCALE}}.

Size the plan against that scale. Do not review. A direction says where to look and what to check, not what the answer is; do not decide whether anything is a defect. Do not investigate further either: the reviewers will not see anything you read in this task. Use a tool only if you need a single fact to divide the work. You have up to 5 model turns for this task.

Reply without calling a tool, with JSON in this format and nothing else:

```json
{
  "directions": [
    { "name": "short name", "focus": "what this reviewer looks at, and why", "questions": ["a question this reviewer must answer"] }
  ]
}
```

Write `name`, `focus`, and `questions` in {{LANGUAGE}}.
