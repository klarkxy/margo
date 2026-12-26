# Code review benchmark

**Last updated** 2026-12-26 · **Margo commit** [`395a6768`](https://github.com/klarkxy/margo/commit/395a6768bcac1dc102b4adfa0261a86ec2a83ae1) · **Requested model** `deepseek-v4.1-flash`

We scored reviews of 20 historical pull requests against a frozen set of known defects and an expanded set that includes defects confirmed during adjudication. The fixed-budget comparison covers Margo, Codex, Pi and Doro. A separate analysis replaces five Margo reviews with higher-budget retries.

## Fixed budget

The initial blind comparison assigned labels A–D to Codex, Pi, Doro and an earlier Margo build in random order for each PR. These tables retain the Codex, Pi and Doro results and omit the earlier Margo results. **The Margo rows in both score tables and the timing table come from a separate 20-PR run at `395a6768`.** Judges could identify Margo in that run and in the five retries below.

Each review had limits of **30 minutes**, **150 model requests**, **6,000,000 input tokens** and **100,000 output tokens**.

An external benchmark driver enforced both the fixed and higher budgets per PR. It tracked elapsed time, counted requests including internal retries, and accumulated reported input (including cache reads) and output tokens. It stopped the review and recorded a truncation on timeout, on a request beyond the limit or when reported usage reached a token limit. A response could take usage past a token threshold before the driver received the count.

Margo completed 15 reviews and found 5 of the 29 frozen defects. On the expanded set, Pi found the most defects (25 of 60) and Codex had the highest precision (14 hits and 2 wrong reports). All four harnesses finished just 8 PRs in common. The tables include all 20 PRs.

### Frozen reference set

Before the reviews began, the reference set contained **29 defects with a total severity weight of 100**. Fourteen PRs had at least one known defect and six had none.

| Harness | Hits | Wrong | Precision | Recall | F1 | Weighted recall |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Margo | 5 | 14 | 26.32% | 17.24% | 20.83% | 22/100 (22.00%) |
| Codex | 5 | 2 | 71.43% | 17.24% | 27.78% | 22/100 (22.00%) |
| Pi | 10 | 17 | 37.04% | 34.48% | 35.71% | 38/100 (38.00%) |
| Doro | 10 | 16 | 38.46% | 34.48% | 36.36% | 36/100 (36.00%) |

### Expanded reference set

Adjudication added 24 distinct defects from the initial blind review, one from the fixed-budget Margo run and six from the retries. All harnesses use the same final denominator of **60 defects with a total weight of 157**, including defects found only during retries.

| Harness | Hits | Wrong | Precision | Recall | F1 | Weighted recall |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Margo | 16 | 14 | 53.33% | 26.67% | 35.56% | 43/157 (27.39%) |
| Codex | 14 | 2 | 87.50% | 23.33% | 36.84% | 40/157 (25.48%) |
| Pi | 25 | 17 | 59.52% | 41.67% | 49.02% | 69/157 (43.95%) |
| Doro | 23 | 16 | 58.97% | 38.33% | 46.46% | 61/157 (38.85%) |

### Completion, time and cost

Both score tables use the same runs. Timing statistics cover all 20 per-PR wall-clock durations, including truncations and failures. For each harness and the mixed-budget result below, the scorer sorts the durations in ascending order and linearly interpolates P90 at zero-based index `0.90 × (20 − 1) = 17.1`. This gives 90% of the 18th duration plus 10% of the 19th, rounded to 0.1 seconds.

| Harness | Completed | Truncated | Failed | Median | P90 | Cost |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Margo | 15/20 (75%) | 5 | 0 | 364.0 s | 980.8 s | $1.4555 |
| Codex | 12/20 (60%) | 8 | 0 | 1112.3 s | 1492.4 s | $1.0682 |
| Pi | 19/20 (95%) | 1 | 0 | 255.4 s | 535.0 s | $0.4056 |
| Doro | 16/20 (80%) | 0 | 4 | 218.1 s | 393.1 s | $0.3599 |

Costs are estimates for the 20 scored reviews using the rates recorded by the benchmark meter. The rates per million tokens were USD 0.15 for uncached input, USD 0.003 for cached input reads and USD 0.60 for output, with no separate charge for cache writes or reasoning. The meter rounded each run's cost to six decimal places in USD. The scorer summed those costs and rounded the total to four places.

Totals exclude adjudication and superseded attempts. The experiment allowed one retry each for Doro on samples 14 and 20 after stream interruptions. Both retries count among the four failures.

## Margo with higher limits on five PRs

Margo hit the input limit on samples 01 and 03 and the output limit on 07, 09 and 12. Only these five reviews ran again, with thresholds of **1 billion input tokens**, **100 million output tokens**, **10,000 requests** and **60 minutes** per PR. Four finished. Sample 12 reached the time limit.

Replacing those five attempts and keeping the other 15 gives **19/20 completed (95%)**, one truncation and no failures. Median time was 410.4 s and P90 was 1172.0 s. The estimated cost of the resulting 20 reviews was USD 1.8553. The five retries alone cost USD 0.9029.

| Reference set | Hits | Wrong | Precision | Recall | F1 | Weighted recall |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Frozen | 8 | 30 | 21.05% | 27.59% | 23.88% | 32/100 (32.00%) |
| Expanded | 28 | 30 | 48.28% | 46.67% | 47.46% | 66/157 (42.04%) |

Under this mixed budget, Margo found 12 more defects in the expanded set and made 16 more wrong reports. Expanded recall rose from 26.67% to 46.67% while precision fell from 53.33% to 48.28%. Only Margo received the extra budget, and the time and request limits changed along with the token limits.

## How the reviews were scored

- **Review inputs.** Each run used an isolated copy of the frozen base and head without later commits. Margo and Codex used their review commands. Pi and Doro received the same short instruction to review the change from base to head.
- **Initial blind review.** Four judge agents split the 20 PRs, checked anonymized findings against code, tests and available fixes, and locked their decisions before the labels were revealed. The 24 additions from that round remain in the expanded reference set.
- **Margo follow-up.** The adjudication packets for all 20 fixed-budget reviews at `395a6768` and all five higher-budget retries named Margo and included the frozen defects and the 24 additions from the blind review. Both `bug` and `investigate` findings were eligible.
- **Counting.** Scores pool findings across PRs. Each distinct reference defect earns at most one hit per harness. Wrong reports include false claims, pre-existing issues and intended behavior. Duplicates, suggestions and uncertain findings are excluded. Newly confirmed defects count only in the expanded scores and incur no penalty in the frozen scores.
- **Metrics.** Precision is `hits / (hits + wrong reports)`. Recall is `hits / reference defects`. F1 is their harmonic mean. Weighted recall divides the weight of matched defects by total reference weight, using P0 = 8, P1 = 4, P2 = 2 and P3 = 1. The final column shows the weights used.

## Limits of this comparison

The sample covers 20 selected PRs from 15 repositories. All runs requested the same model. Native prompts, tools, reasoning settings, step limits and retry behavior differ. Completion affects recall because an unfinished run with no findings earns no hits. The expanded set depends on what the participating harnesses surfaced, so it can miss defects all of them overlooked. The scores describe the tested commit and sample only.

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
