# Your task: survey the change

Build a concise map that lets the planner assign independent reviews. {{SURVEY_SCOPE}} Start with the numbered diff. Treat a file shown there as already inspected. Finish as soon as the shared entry points, changed behavior, and unresolved checks are clear. On small, self-contained changes, aim for one or two rounds of tools.

{{CHANGE_HINTS}}

Use these questions to locate shared facts. A new tool call should settle a requirement, a shared contract, or the boundary between reviews. If only one direction needs a detail, hand it off as an open question with its location. Skip irrelevant questions.

- What the change sets out to do, using the available pull request description, linked issues, commit messages, comments, or documentation. Use `git_log` with a specific changed file only when history can resolve a question.
- When the snapshot leaves requirements unclear, use `read_discussion` to check linked requirement bodies and comments. Cite the source URL and date for each acceptance criterion and tradeoff. Separate agreed decisions from obsolete proposals. Record unresolved contradictions and failed or partial reads as open questions.
- For each changed area, identify shared entry points and the flow between components. Read the code; do not infer it from names.
- What the base version did where the change rewrites existing logic. Use the removed and context lines in the diff first. Read missing base context with `read_base_file`, or set `base=true` on individual file objects in `read_files`.
- How the change fits the existing architecture: which module or boundary currently owns this responsibility, whether an existing helper or mechanism already handles similar cases, and what new state, layers, or cross-module coupling the change introduces.
- Which tests, documentation, and repository rules establish contracts that affect the plan.
- Identify changed dependency contracts and host interfaces at their call sites. Read a targeted declaration only when its contract changes the review plan. Leave dependency internals and edge-case verification to the assigned reviewers.
{{CHECKLISTS_SECTION}}
Do not judge. You do not decide whether anything is a defect, whether code is correct, or whether a behavior is intended. Report what the author intends only by citing where it is stated. When something looks questionable, or you could not settle a fact, write it down as an open question, not as a conclusion. The reviewers decide; you give them facts and questions.

Give every changed file a first look. Group related files by data flow. Trace shared call paths once. Before each tool round, identify the missing facts that would change the review plan. Batch independent searches in the same turn and combine known paths in `read_files`, including base reads. Use full enclosing functions (~60-150 lines) or `outline=true` on unfamiliar files over 300 lines. Reuse earlier results. Avoid serial single-file reads, broad dependency listings and repeated searches for adjacent details. For repetitive tables or lists, map the schema, boundary entries and consumers using a representative example. Hand off exact ranges and invariants for deeper checks.

Record each shared fact once, with a path and line range. Group files by contract. The planner can see your tool results. Omit code copies, per-file inventories, search narration and repeated facts. Keep sources, requirement conflicts and unresolved questions even when this exceeds the summary target. If another read would only help one reviewer verify a possible defect, write an open question and finish. Do not wait for a reminder. After turn {{SURVEY_FIRST_REMINDER}}, close any essential shared gap in one batch. After turn {{SURVEY_SECOND_REMINDER}}, return the summary without more tools. The ceiling is {{SURVEY_MAX_TURNS}} model turns.

When you are done, reply without calling a tool. Write the reply in English, as plain text with these three sections:

1. Purpose: what the change sets out to do, with the sources that state it.
2. Facts: one short bullet per shared contract or data flow, citing the decisive code, tests or rules.
3. Open questions: what a reviewer should check, each with the locations involved, phrased as questions.
