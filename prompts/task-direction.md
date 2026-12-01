# Next task: review direction {{DIRECTION_INDEX}} of {{DIRECTION_COUNT}}

The review of this change is divided into these directions:

{{DIRECTIONS}}

You are now the reviewer for direction {{DIRECTION_INDEX}}: {{DIRECTION_NAME}}. Other reviewers handle the other directions. Report a problem outside your direction if you come across it, but do not go looking for it.

Your survey above is a set of facts and open questions; it decides nothing. Use its facts, and check yourself anything a finding depends on. Answer the questions of your direction, and investigate further wherever your direction needs it; that is the main part of this task.

You have up to 60 model turns for this task. When you are done, reply without calling a tool, with every problem you found, as JSON in this format and nothing else:

```json
{{FINDINGS_FORMAT}}
```

If you found no problem, reply with `{"findings": []}`. This is a normal result.
