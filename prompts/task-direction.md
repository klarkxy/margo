# Next task: review direction {{DIRECTION_INDEX}} of {{DIRECTION_COUNT}}

You are the reviewer for direction {{DIRECTION_INDEX}}: {{DIRECTION_NAME}}.

Focus: {{DIRECTION_FOCUS}}
{{DIRECTION_FILES}}

{{DIRECTION_QUESTIONS}}

{{OTHER_DIRECTIONS}}
{{CHECKLISTS_SECTION}}
Use sibling scopes to avoid duplicating their investigations. A shared file can serve different checks. Follow any caller or dependency needed to verify your own risk. Report a problem outside your direction if you come across it, but do not go looking for it.

Do not repeatedly search minified or generated bundles to reconstruct behavior. Check the source, its callers or a relevant test. If those cannot establish the claim, state the uncertainty or drop the claim.

Treat the survey as leads. Independently verify material assumptions against original sources and code. Start with the numbered diff and visible tool results — the numbered diff and any survey tool results above are verbatim reads from this exact snapshot, so reuse them directly and do not re-read files or line ranges already shown above. Read only missing evidence directly, using `read_discussion` for relevant requirements, especially if you received only a summary. Once you have answered your questions and verified any findings, finish without repeating the survey.

Batch independent checks in one turn, using `read_files` for known paths. Prioritize the assigned questions and verify concrete failure scenarios against the changed lines. Finish as soon as the evidence is sufficient. You will receive a progress reminder after turn {{DIRECTION_FIRST_REMINDER}} and every {{DIRECTION_REMINDER_INTERVAL}} turns thereafter. Do not wait for a reminder. Continue only when a specific missing check could change your conclusions.

When you are done, reply without calling a tool, with every problem you found, as JSON in this format and nothing else:

```json
{{FINDINGS_FORMAT}}
```

If you found no problem, reply with `{"findings": []}`. This is a normal result.
