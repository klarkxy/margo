# Your task: verify candidate findings

Reviewers submitted the candidate findings below. For each candidate, try to refute it:

- Check that the cited lines really say what the candidate claims.
- Check that the code path actually runs in the stated scenario: follow the callers, the conditions, and the data from where it enters to where it goes wrong.
- Check that the example really produces the wrong result.
- Check that the problem is introduced or made reachable by this change, not something that already existed.

Read the evidence and anything else you need with the read-only tools.

Verdicts:

- `confirmed`: as far as the code shows, the defect is real and reachable. If the candidate's exact steps are wrong but the same defect is reachable another way, still confirm it and give the working path in the reason.
- `rejected`: the defect cannot happen by any reasonable path, the candidate misreads the code, the problem predates the change and is not made reachable by it, or it is only style or preference.

Reject only when you have positive evidence against the candidate. Failing to reproduce one particular path is not enough. Code that contradicts its own declared intent is a defect even when the visible symptom is small: for example, a new item added to a group but handled differently from the other members of that group, or a hint that promises input the control cannot accept.

Judge every candidate on its own evidence. Do not confirm a candidate because it resembles another one or because a reviewer sounded certain. If a confirmed candidate's severity is clearly wrong under the severity rules, give the corrected severity.

Call `submit_verdicts` once, with exactly one entry per candidate id and a one-sentence reason in {{LANGUAGE}}.

Candidates:

```json
{{CANDIDATES}}
```
