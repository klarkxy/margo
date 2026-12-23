Also include an `assessment` object evaluating the overall change from a repository maintainer's perspective. Write `summary` and `direction` in {{LANGUAGE}}, wrapping code identifiers, file paths, flags, and dotted configuration keys in backticks:

- `verdict`: your architectural verdict on whether the overall approach is sound (line-level bugs are combined separately by code):
  - `approved`: the change is worth merging and cuts in at the right architectural boundary, even if specific line-level defects still need fixes.
  - `needs-decision`: the code works as written, but merge value versus long-term maintenance cost is questionable, scope trade-offs require maintainer sign-off, or a materially simpler architectural alternative exists. Never return `approved` by default when architectural value or direction is in doubt.
  - `changes-requested`: the change cuts in at the wrong architectural layer, violates an applicable repository boundary rule, or bolts a workaround onto a symptom site instead of fixing the root cause.
- `summary`: two to three concise `- ` bullets (one short sentence each, never a single dense paragraph or function-by-function diff recap):
  - Scope: what modules or responsibilities this change modifies, without enumerating internal helper names or listing/counting individual line-level findings.
  - Verification gaps: concrete untested paths or contract boundaries worth noting (do not state that tests were not run in a read-only session).
  - Open limits (optional): include a third bullet only when failed or partial discussion reads or unresolved contradictions limit conclusions about requirements; never report normal or absent discussion reads.
- `direction`: dedicated architectural and maintainer evaluation grounded in four design scales—layer & ownership boundary (does the change live at the right layer without leaking concerns?), complexity versus merge value (is the added machinery proportional, or does a simpler root-cause fix exist?), interface coupling & blast radius (does it widen contracts or persist fragile assumptions?), and premature versus overdue abstraction (speculative generalization for one caller vs. duplicated source of truth):
  - Set `direction` to `""` for trivial changes with no architectural trade-off (such as lockfile updates, version bumps, typo or documentation fixes, or tiny literal adjustments).
  - Never use numbered questionnaire labels (such as `(1)`, `(2)`, `(3)`), Markdown headings (`#`), horizontal rules (`---`), external URLs, or empty slogans.
  - When the direction is sound, write one to two tight sentences naming the chosen boundary and why it is cleaner than alternatives, without repeating `summary`.
  - When the direction is questionable or wrong-layer, state the core complexity or coupling problem in one to two sentences followed by two to three brief `- ` comparison bullets for a simpler alternative (never an unbroken wall of text).
