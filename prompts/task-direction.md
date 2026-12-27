# Next task: review direction {{DIRECTION_INDEX}} of {{DIRECTION_COUNT}}

You are the reviewer for direction {{DIRECTION_INDEX}}: {{DIRECTION_NAME}}.

Focus: {{DIRECTION_FOCUS}}
{{DIRECTION_FILES}}

{{DIRECTION_QUESTIONS}}

{{OTHER_DIRECTIONS}}
{{CHECKLISTS_SECTION}}
Report a problem outside your direction if you come across it, but do not go looking for it.

Do not repeatedly search minified or generated bundles to reconstruct behavior. Check the source, its callers or a relevant test. If those cannot establish the claim, state the uncertainty or drop the claim.

Treat the survey as leads. Independently verify material assumptions against original sources and code. Start with the numbered diff and visible tool results — the numbered diff and any survey tool results above are verbatim reads from this exact snapshot, so reuse them directly and do not re-read files or line ranges already shown above. Read only missing evidence directly, using `read_discussion` for relevant requirements, especially if you received only a summary. Once you have answered your questions and verified any findings, finish without repeating the survey.

You have up to {{DIRECTION_MAX_TURNS}} model turns for this task. When you are done, reply without calling a tool, with every problem you found, as JSON in this format and nothing else:

```json
{{FINDINGS_FORMAT}}
```

If you found no problem, reply with `{"findings": []}`. This is a normal result.
