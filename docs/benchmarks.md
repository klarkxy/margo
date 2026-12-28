# Code review benchmark

**Last updated** 2026-12-28 · **Models** `gemini-4-neon-high` (Antigravity) · `deepseek-v4.1-flash` (Codex, Pi, Doro)

We scored reviews of 20 historical pull requests against a frozen set of known defects and an expanded set that includes defects confirmed during adjudication. This snapshot compares Antigravity (`agy` 1.6.4 on Gemini Neon High) against the frozen Codex, Pi and Doro baselines (`deepseek-v4.1-flash`). Previous Margo results have been removed pending fixes to its current review pipeline.

## Results

The initial blind comparison assigned labels A–D to Codex, Pi, Doro and an earlier Margo build in random order for each PR on `deepseek-v4.1-flash`. These tables retain the Codex, Pi and Doro results and omit all previous Margo results. **The Antigravity rows come from a separate 20-PR run on `gemini-4-neon-high`.** Judges could identify Antigravity during adjudication.

For Codex, Pi and Doro, an external benchmark driver enforced per-PR limits of **30 minutes**, **150 model requests**, **6,000,000 input tokens** and **100,000 output tokens**. It tracked elapsed time, counted requests including internal retries, and accumulated reported input (including cache reads) and output tokens. It stopped a review and recorded a truncation on timeout, on a request beyond the limit or when reported usage reached a token limit. A response could take usage past a token threshold before the driver received the count.

Antigravity ran under a **30-minute** per-PR timeout (`--print-timeout 1800s`) using its own service backend rather than the local metering driver. Every one of its 20 runs finished within all four fixed-budget ceilings on its own (maximums across the 20 PRs: **37** model requests, **5,639,729** total input tokens, **54,852** output tokens and **756.3 s** wall-clock time).

Antigravity completed all 20 reviews and led both recall and F1 on the frozen set (16 of 29 defects) and the expanded set (69 of 86 defects). Codex had the highest precision overall (14 hits and 2 wrong reports on the expanded set), and among the `deepseek-v4.1-flash` harnesses Pi found the most defects (25 of 86). All four harnesses finished 9 PRs in common. The tables include all 20 PRs.

### Frozen reference set

Before the reviews began, the reference set contained **29 defects with a total severity weight of 100**. Fourteen PRs had at least one known defect and six had none.

| Harness | Model | Hits | Wrong | Precision | Recall | F1 | Weighted recall |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Antigravity | `gemini-4-neon-high` | 16 | 13 | 55.17% | 55.17% | 55.17% | 62/100 (62.00%) |
| Codex | `deepseek-v4.1-flash` | 5 | 2 | 71.43% | 17.24% | 27.78% | 22/100 (22.00%) |
| Pi | `deepseek-v4.1-flash` | 10 | 17 | 37.04% | 34.48% | 35.71% | 38/100 (38.00%) |
| Doro | `deepseek-v4.1-flash` | 10 | 16 | 38.46% | 34.48% | 36.36% | 36/100 (36.00%) |

### Expanded reference set

Adjudication added 24 distinct defects from the initial blind review, 7 from earlier omitted Margo runs, and 26 newly confirmed defects from the Antigravity run. All four harnesses use the same final denominator of **86 defects with a total weight of 198**.

| Harness | Model | Hits | Wrong | Precision | Recall | F1 | Weighted recall |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Antigravity | `gemini-4-neon-high` | 69 | 13 | 84.15% | 80.23% | 82.14% | 152/198 (76.77%) |
| Codex | `deepseek-v4.1-flash` | 14 | 2 | 87.50% | 16.28% | 27.45% | 40/198 (20.20%) |
| Pi | `deepseek-v4.1-flash` | 25 | 17 | 59.52% | 29.07% | 39.06% | 69/198 (34.85%) |
| Doro | `deepseek-v4.1-flash` | 23 | 16 | 58.97% | 26.74% | 36.80% | 61/198 (30.81%) |

On the pre-Antigravity 60-defect expanded denominator (total weight 157, excluding the 26 Antigravity-only additions), Antigravity matched **43 of 60** defects (`76.79%` precision, `71.67%` recall, `74.14%` F1, `111/157` [`70.70%`] weighted recall), compared with Codex (`14/60`, F1 `36.84%`), Pi (`25/60`, F1 `49.02%`) and Doro (`23/60`, F1 `46.46%`).

### Completion, time and cost

Both score tables use the same runs. Timing statistics cover all 20 per-PR wall-clock durations, including truncations and failures. For each harness, the scorer sorts the durations in ascending order and linearly interpolates P90 at zero-based index `0.90 × (20 − 1) = 17.1`. This gives 90% of the 18th duration plus 10% of the 19th, rounded to 0.1 seconds.

| Harness | Model | Completed | Truncated | Failed | Median | P90 | Cost |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Antigravity | `gemini-4-neon-high` | 20/20 (100%) | 0 | 0 | 459.4 s | 667.0 s | Plan quota |
| Codex | `deepseek-v4.1-flash` | 12/20 (60%) | 8 | 0 | 1112.3 s | 1492.4 s | $1.0682 |
| Pi | `deepseek-v4.1-flash` | 19/20 (95%) | 1 | 0 | 255.4 s | 535.0 s | $0.4056 |
| Doro | `deepseek-v4.1-flash` | 16/20 (80%) | 0 | 4 | 218.1 s | 393.1 s | $0.3599 |

For Codex, Pi and Doro, costs are estimates for the 20 scored reviews using the rates recorded by the benchmark meter: USD 0.15 per million uncached input tokens, USD 0.003 per million cached input reads and USD 0.60 per million output tokens, with no separate charge for cache writes or reasoning. The meter rounded each run's cost to six decimal places in USD, and the scorer summed those costs and rounded the total to four places.

Antigravity ran under its own account quota rather than per-token USD billing. Across the 20 reviews, its `stream-json` usage telemetry recorded **418** model requests, **693** tool calls, **35,293,113** total input tokens (**2,621,571** uncached input + **32,671,542** cached reads, `92.57%` cache read rate), and **634,360** output tokens (including **523,211** thinking tokens).

Totals exclude adjudication and superseded attempts. The experiment allowed one retry each for Doro on samples 14 and 20 after stream interruptions. Both retries count among the four failures.

## How the reviews were scored

- **Review inputs.** Each run used an isolated copy of the frozen base and head without later commits. Codex used its native review command. Pi and Doro received the same short instruction to review the change from base to head. Antigravity (`agy` 1.6.4) ran headlessly (`--no-server --model gemini-4-neon-high --mode auto --disable-slash-commands --print-timeout 1800s --output-format stream-json`) with session-scoped settings denying web URLs, MCP tools, file writes and network CLI tools, and a short prompt to review `base..head` using only the local repository without web access or file edits. All 20 Antigravity runs recorded zero forbidden tool calls and zero modified workspace files.
- **Initial blind review.** Four judge agents split the 20 PRs, checked anonymized findings against code, tests and available fixes, and locked their decisions before the labels were revealed. The 24 additions from that round remain in the expanded reference set.
- **Antigravity adjudication.** Four judge agents split the 20 PRs with access to the frozen defects and the 31 prior confirmed additions (24 from the blind review and 7 from earlier omitted Margo runs), verified every claim against both `base` and `head` in the isolated snapshots, and locked the resulting verdicts before scoring.
- **Counting.** Scores pool findings across PRs. Each distinct reference defect earns at most one hit per harness. Wrong reports include false claims, pre-existing issues and intended behavior. Duplicates, suggestions and uncertain findings are excluded. Newly confirmed defects count only in the expanded scores and incur no penalty in the frozen scores.
- **Metrics.** Precision is `hits / (hits + wrong reports)`. Recall is `hits / reference defects`. F1 is their harmonic mean. Weighted recall divides the weight of matched defects by total reference weight, using P0 = 8, P1 = 4, P2 = 2 and P3 = 1. The final column shows the weights used.

## Limits of this comparison

The sample covers 20 selected PRs from 15 repositories. **Antigravity ran on a different, stronger model (`gemini-4-neon-high`) than Codex, Pi and Doro (`deepseek-v4.1-flash`)**, so the comparison reflects end-to-end harness-plus-model performance rather than isolating harness design on a single model. Native prompts, tools, reasoning settings, step limits and retry behavior also differ. Completion affects recall because an unfinished run with no findings earns no hits. The expanded set depends on what the participating harnesses surfaced and is updated as later runs confirm additional defects; Codex, Pi and Doro's locked blind verdicts were not re-adjudicated against the 26 Antigravity additions, so the pre-Antigravity 60-defect baseline is reported alongside the unified 86-defect set. The scores describe the tested builds and sample only.

## Appendix — Frozen pull requests

This independent experiment froze its own commit ranges. Each `base..head` link contains the full commit IDs used for review. The benchmark pinned the base to the Git merge base of the original base and head. Samples 01 and 02 share their heads with the corresponding `eval/cases` fixtures but use different bases.

- **01** — The [DS-Bot #2705 fixture](../eval/cases/ds-bot-pr2705-efced870.json) uses base `dd984a6d`. Its merge base with head `efced870` is `bdfe7bb0`.
- **02** — The [DS-Bot #2724 fixture](../eval/cases/ds-bot-pr2724-b4fc2ba8.json) uses base `d230c303`. Its merge base with head `b4fc2ba8` is `5805fb9c`.

| Sample | Repository | PR | Frozen `base..head` |
| ---: | --- | ---: | --- |
| 01 | Fei-Craft/DS-Bot | [#2705](https://github.com/Fei-Craft/DS-Bot/pull/2705) | [`bdfe7bb0..efced870`](https://github.com/Fei-Craft/DS-Bot/compare/bdfe7bb0a5dffaf9383134d24b5fa84fdc7c05ef..efced87084900f8b1115f7d36d0cfd0dea044ca3) |
| 02 | Fei-Craft/DS-Bot | [#2724](https://github.com/Fei-Craft/DS-Bot/pull/2724) | [`5805fb9c..b4fc2ba8`](https://github.com/Fei-Craft/DS-Bot/compare/5805fb9c76bfd94d2c12da013a7e7eba26efbee2..b4fc2ba8b046ce15b7f7052248b771a0f78a32c6) |
| 03 | klarkxy/dsh-editor | [#19](https://github.com/klarkxy/dsh-editor/pull/19) | [`6ffad32b..50f9ce12`](https://github.com/klarkxy/dsh-editor/compare/6ffad32bdbd0b3844da7caad39e8090ce333f08f..50f9ce12fadc55a5970c5002389d1d0e42061189) |
| 04 | klarkxy/ds-dot | [#137](https://github.com/klarkxy/ds-dot/pull/137) | [`d494fd39..79336042`](https://github.com/klarkxy/ds-dot/compare/d494fd39d6c23c8cb5b0c99ebc6d279b2652b823..793360421b9665dafcf62b37203ff7ba9eb15ed8) |
| 05 | colinhacks/zod | [#6811](https://github.com/colinhacks/zod/pull/6811) | [`a488d758..e0cab675`](https://github.com/colinhacks/zod/compare/a488d758b2b668710023b0a76d5efe52a0209c82..e0cab6757f15f85bfc3a330b799fd362b7ed101e) |
| 06 | honojs/hono | [#4504](https://github.com/honojs/hono/pull/4504) | [`df7ac8d9..adf9e3e6`](https://github.com/honojs/hono/compare/df7ac8d9327cac363b14bfffe1c3f3b039a10897..adf9e3e62311a81ca453eb523b25791c709cc741) |
| 07 | prometheus/prometheus | [#20321](https://github.com/prometheus/prometheus/pull/20321) | [`620819d1..dad3865e`](https://github.com/prometheus/prometheus/compare/620819d1cb9b6fa08ae409acd8e2a3a084243bbc..dad3865ec2b74ed8825bf60ab745e516f5b86cf0) |
| 08 | prometheus/prometheus | [#20467](https://github.com/prometheus/prometheus/pull/20467) | [`05bbd304..1a68f232`](https://github.com/prometheus/prometheus/compare/05bbd304a8417dda7f075c9122cc4cce2a68d0b6..1a68f232f19e75319cb33a8ddf20cdf7f9ab078a) |
| 09 | cli/cli | [#2449](https://github.com/cli/cli/pull/2449) | [`f4152454..ada59236`](https://github.com/cli/cli/compare/f4152454f2e2038e87b2516bcd419660945c501f..ada59236c6b18feba6f3bffb0d18edfa6beeeb01) |
| 10 | caddyserver/caddy | [#7787](https://github.com/caddyserver/caddy/pull/7787) | [`0e8eb41b..acd8ebe8`](https://github.com/caddyserver/caddy/compare/0e8eb41b87ab60803d48cb2a183face3f4e4248e..acd8ebe85945f3e1ceae4befbd5a2b9d02ee5399) |
| 11 | caddyserver/caddy | [#8084](https://github.com/caddyserver/caddy/pull/8084) | [`ddd7475e..4fbf589d`](https://github.com/caddyserver/caddy/compare/ddd7475ed379d66e0dc4cc4592f381792aafc28f..4fbf589dc1dd9a19662b37bc0506fc316b837bfc) |
| 12 | pydantic/pydantic | [#1679](https://github.com/pydantic/pydantic/pull/1679) | [`5bfee873..104d6004`](https://github.com/pydantic/pydantic/compare/5bfee873c8ab26b453cde59eaee4eca5b5a9eb7b..104d600442e68180f578820a124c4608d06731e4) |
| 13 | pytest-dev/pytest | [#11220](https://github.com/pytest-dev/pytest/pull/11220) | [`b2186e24..c7f4f914`](https://github.com/pytest-dev/pytest/compare/b2186e245556d64b0dee522b919b0ef025c15161..c7f4f9148a52955e8afafa6dd3cd37c8216a4f35) |
| 14 | pallets/flask | [#2256](https://github.com/pallets/flask/pull/2256) | [`46f83665..697f7b93`](https://github.com/pallets/flask/compare/46f83665ef74880bbc4a1c1f17ccededa7aaa939..697f7b9365304c45216e6c8dd307d931ea1506d0) |
| 15 | pydantic/pydantic | [#13895](https://github.com/pydantic/pydantic/pull/13895) | [`ee4c062b..cf9cc0a5`](https://github.com/pydantic/pydantic/compare/ee4c062be800adb418b7f34ce3e06bc9aad93d74..cf9cc0a54b8378f2bab72477ec06c200360fafa4) |
| 16 | tokio-rs/tokio | [#4747](https://github.com/tokio-rs/tokio/pull/4747) | [`89ccf2ad..98b28862`](https://github.com/tokio-rs/tokio/compare/89ccf2ad2b2a7bff51fe2746e1c18d33c129448a..98b28862c78d4bbcd996a0ad423310a7709b9973) |
| 17 | sharkdp/bat | [#3414](https://github.com/sharkdp/bat/pull/3414) | [`1838e25d..98b75db1`](https://github.com/sharkdp/bat/compare/1838e25d2f857f88f1487dc9c7029bf55a41e424..98b75db115303ddcbe39c443479abe7c4ba1b3b3) |
| 18 | sharkdp/bat | [#3747](https://github.com/sharkdp/bat/pull/3747) | [`2fb24157..a5deaf63`](https://github.com/sharkdp/bat/compare/2fb24157319b7c8477c2abec829264713c1ad3a6..a5deaf63ff806101b0adea6fa5076ae067419e99) |
| 19 | netty/netty | [#18322](https://github.com/netty/netty/pull/18322) | [`be3e8d42..27dd1f47`](https://github.com/netty/netty/compare/be3e8d42e821318795c8dbf7aab0acdbbd5cfb18..27dd1f472420a45af331359ec04f0bee2248de63) |
| 20 | square/okhttp | [#9786](https://github.com/square/okhttp/pull/9786) | [`2dbe2d80..b172de64`](https://github.com/square/okhttp/compare/2dbe2d807ffb6ae727fa7adbc6b074f64473859f..b172de64652ff2f836d70685205be1c3d90b3916) |
