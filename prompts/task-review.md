# Your task: review group {{GROUP_INDEX}} of {{GROUP_COUNT}}

You are responsible for the changes in these files:

{{GROUP_FILES}}

Review every assigned hunk. Complete adversarial bug-hunting (boundary inputs, error paths, state transitions, and caller contracts) across every assigned hunk BEFORE deciding any overall verdict or assessment, to avoid confirmation bias. When needed, use `read_discussion` to check linked acceptance criteria and tradeoffs. Independently verify claims against code and tests. Distinguish decisions from obsolete proposals and unresolved contradictions. Follow calls outside this group when needed to verify a contract. Report a problem in another group's files only when it is caused by, or breaks, code in your group.
{{GROUP_DIFF}}{{ASSESSMENT_SECTION}}{{CHECKLISTS_SECTION}}
Use the read-only tools to verify findings. Finish once you have covered the group and resolved the relevant questions, within 60 model turns. Reply without calling a tool, with every problem you found for your group, as JSON in this format and nothing else:

```json
{{FINDINGS_FORMAT}}
```

{{EMPTY_FINDINGS_NOTE}}
