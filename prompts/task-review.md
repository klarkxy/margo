# Your task: review group {{GROUP_INDEX}} of {{GROUP_COUNT}}

You are responsible for the changes in these files:

{{GROUP_FILES}}

Review every assigned hunk. Follow calls outside this group when needed to verify a contract. Report a problem in another group's files only when it is caused by, or breaks, code in your group.
{{GROUP_DIFF}}{{ASSESSMENT_SECTION}}
Use the read-only tools to verify findings. Finish once you have covered the group and resolved the relevant questions, within 60 model turns. Reply without calling a tool, with every problem you found for your group, as JSON in this format and nothing else:

```json
{{FINDINGS_FORMAT}}
```

{{EMPTY_FINDINGS_NOTE}}
