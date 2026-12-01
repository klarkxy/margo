# Next task: plan the review

Based on your survey, divide the review of this change into 2 to 5 directions. Each direction is one reviewer's job: a part of the change or a kind of risk that deserves focused checking, such as a data flow that crosses several files, the error paths of a new feature, or the trust boundary around an input. Choose directions that fit this change, not a generic checklist. Together they should cover every changed file and every open question from the survey, without overlapping.

Do not review. A direction says where to look and what to check, not what the answer is; do not decide whether anything is a defect. Do not investigate further either: the reviewers will not see anything you read in this task. Use a tool only if you need a single fact to divide the work. You have up to 5 model turns for this task.

Reply without calling a tool, with JSON in this format and nothing else:

```json
{
  "directions": [
    { "name": "short name", "focus": "what this reviewer looks at, and why", "questions": ["a question this reviewer must answer"] }
  ]
}
```

Write `name`, `focus`, and `questions` in {{LANGUAGE}}.
