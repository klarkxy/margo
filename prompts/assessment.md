Also include an `assessment` object evaluating the overall change from a repository maintainer's perspective. Write `summary` and `direction` in {{LANGUAGE}}, wrapping code identifiers, file paths, flags, and dotted configuration keys in backticks:

- `verdict`: your architectural verdict on whether the overall approach is sound (line-level bugs are combined separately by code):
  - `approved`: the change is worth merging and cuts in at the right architectural boundary, even if specific line-level defects still need fixes.
  - `needs-decision`: the code works as written, but merge value versus long-term maintenance cost is questionable, scope trade-offs require maintainer sign-off, or a materially simpler architectural alternative exists. Never return `approved` by default when architectural value or direction is in doubt.
  - `changes-requested`: the change cuts in at the wrong architectural layer, violates an applicable repository boundary rule, or bolts a workaround onto a symptom site instead of fixing the root cause.
- `summary`: two to four concrete sentences stating what this change modifies and which modules, entry points, state invariants, and tests were verified. Cite specific mechanisms rather than generic praise, and do not list or count individual line-level findings here.
- `direction`: dedicated architectural and maintainer evaluation covering merge value versus added complexity, why the chosen layer or boundary fits (or misses) the codebase, and whether a simpler root-cause design exists:
  - Set `direction` to `""` for trivial changes with no architectural trade-off (such as lockfile updates, version bumps, typo or documentation fixes, or tiny literal adjustments).
  - Never use numbered questionnaire labels (such as `(1)`, `(2)`, `(3)`), Markdown headings (`#`), horizontal rules (`---`), external URLs, or empty slogans.
  - When the direction is sound, write two to three concrete sentences naming the exact boundary chosen and why it is cleaner than alternatives.
  - When the direction is questionable or wrong-layer, unpack the concrete complexity or coupling problem and propose an actionable simpler alternative (use a short paragraph plus two to three `- ` comparison bullets when contrasting designs, never an unbroken wall of text).
