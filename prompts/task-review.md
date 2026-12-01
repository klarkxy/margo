# Your task: review group {{GROUP_INDEX}} of {{GROUP_COUNT}}

You are responsible for the changes in these files:

{{GROUP_FILES}}

The full change is shown above for context. Report a problem located in another group's files only when it is caused by, or breaks, code in your group; the other groups have their own reviewers.
{{GROUP_DIFF}}
You have up to 60 model turns for this task. Investigate with the read-only tools. When you are done, reply without calling a tool, with every problem you found for your group, as JSON in this format and nothing else:

```json
{{FINDINGS_FORMAT}}
```

If you found no problem, reply with `{"findings": []}`. This is a normal result.
