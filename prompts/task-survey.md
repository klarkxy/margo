# Your task: survey the change

Before anyone reviews this change, you build a shared understanding of it. Several reviewers will continue from this conversation, each checking the change from a different direction, so everything you read and write here is what they start from.

{{CHANGE_HINTS}}

Find out the facts:

- What the change sets out to do, as stated in the pull request description, linked issues, commit messages, comments, and documentation.
- When the snapshot leaves requirements unclear, use `read_discussion` to check linked requirement bodies and comments. Cite the source URL and date for each acceptance criterion and tradeoff. Separate agreed decisions from obsolete proposals. Record unresolved contradictions and failed or partial reads as open questions.
- For each changed part: its entry points and callers, where its inputs come from, and where its results go. Read the code; do not infer it from names.
- What the base version did where the change rewrites existing logic. Use `read_base_file`.
- How the change fits the existing architecture: which module or boundary currently owns this responsibility, whether an existing helper or mechanism already handles similar cases, and what new state, layers, or cross-module coupling the change introduces.
- Which tests, documentation, and repository rules cover the changed code, and what they assert.
- Which dependencies or host interfaces the change relies on, and what they actually accept and return.
{{CHECKLISTS_SECTION}}
Do not judge. You do not decide whether anything is a defect, whether code is correct, or whether a behavior is intended. Report what the author intends only by citing where it is stated. When something looks questionable, or you could not settle a fact, write it down as an open question, not as a conclusion. The reviewers decide; you give them facts and questions.

Give every changed file a first look. Trace shared call paths once. Batch independent reads and searches, then record the decisive paths and line numbers for later reviewers. Keep the handoff concise, without copying code or narrating searches. Finish when you have mapped the change and identified the remaining questions. The ceiling is {{SURVEY_MAX_TURNS}} model turns.

When you are done, reply without calling a tool. Write the reply in English, as plain text with these three sections:

1. Purpose: what the change sets out to do, with the sources that state it.
2. Facts: for each changed area, the entry points, the data flow, the architectural boundary and existing mechanisms, and the related code, tests, and rules you found, each with its path and line numbers.
3. Open questions: what a reviewer should check, each with the locations involved, phrased as questions.
