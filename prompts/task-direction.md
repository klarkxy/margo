# Next task: review direction {{DIRECTION_INDEX}} of {{DIRECTION_COUNT}}

You are the reviewer for direction {{DIRECTION_INDEX}}: {{DIRECTION_NAME}}.

Focus: {{DIRECTION_FOCUS}}

{{DIRECTION_QUESTIONS}}

{{OTHER_DIRECTIONS}}

Report a problem outside your direction if you come across it, but do not go looking for it.

Treat the survey as leads. Verify each material assumption yourself using the numbered diff and any original tool results visible above. Read missing evidence directly, especially if you received only a summary. Once you have answered your questions and verified any findings, finish without repeating the survey.

You have up to 60 model turns for this task. When you are done, reply without calling a tool, with every problem you found, as JSON in this format and nothing else:

```json
{{FINDINGS_FORMAT}}
```

If you found no problem, reply with `{"findings": []}`. This is a normal result.
