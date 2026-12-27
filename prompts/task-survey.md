# Your task: survey the change

Build a shared map of the change for the reviewers. Start with the numbered diff. Use the lines already shown and batch independent searches for missing facts in the same turn. On small, self-contained changes, aim for one or two rounds of tools. Continue when a material fact still needs checking.

{{CHANGE_HINTS}}

Find out the facts:

- What the change sets out to do, using the available pull request description, linked issues, commit messages, comments, or documentation. Use `git_log` with a specific changed file only when history can resolve a question.
- When the snapshot leaves requirements unclear, use `read_discussion` to check linked requirement bodies and comments. Cite the source URL and date for each acceptance criterion and tradeoff. Separate agreed decisions from obsolete proposals. Record unresolved contradictions and failed or partial reads as open questions.
- For each changed part: its entry points and callers, where its inputs come from, and where its results go. Read the code; do not infer it from names.
- What the base version did where the change rewrites existing logic. Use the removed and context lines in the diff first. Read missing base context with `read_base_file`, or set `base=true` on individual file objects in `read_files`.
- How the change fits the existing architecture: which module or boundary currently owns this responsibility, whether an existing helper or mechanism already handles similar cases, and what new state, layers, or cross-module coupling the change introduces.
- Which tests, documentation, and repository rules cover the changed code, and what they assert.
- Which dependencies or host interfaces the change relies on, and what they actually accept and return.
{{CHECKLISTS_SECTION}}
Do not judge. You do not decide whether anything is a defect, whether code is correct, or whether a behavior is intended. Report what the author intends only by citing where it is stated. When something looks questionable, or you could not settle a fact, write it down as an open question, not as a conclusion. The reviewers decide; you give them facts and questions.

Give every changed file a first look. Trace shared call paths once. Front-load shared hub files that multiple reviewers will need (core callers, shared types/interfaces, and shared test helpers) in batched `read_files` calls using full enclosing functions (~60-150 lines; use `outline=true` first on unfamiliar >300-line files) instead of narrow exploratory peeks followed by wider rereads of the same file. Use `find_files` or `grep(mode="files")` before speculative regex searches to avoid zero-match noise. For repetitive tables or lists, map the schema, boundary entries and consumers. A representative example is usually enough to explain the flow. If coverage, ordering or uniqueness needs verification, give the reviewers the exact invariant and ranges to check. Avoid successive rounds of counts or searches for each value.

Record the decisive paths and line numbers in short bullets. Omit code copies, search narration and repeated facts. Finish when you have mapped the change and identified the remaining questions. The ceiling is {{SURVEY_MAX_TURNS}} model turns.

When you are done, reply without calling a tool. Write the reply in English, as plain text with these three sections:

1. Purpose: what the change sets out to do, with the sources that state it.
2. Facts: for each changed area, the entry points, the data flow, the architectural boundary and existing mechanisms, and the related code, tests, and rules you found, each with its path and line numbers.
3. Open questions: what a reviewer should check, each with the locations involved, phrased as questions.
