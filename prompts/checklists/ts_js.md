# TypeScript and JavaScript review checklist

Focus on verifiable runtime bugs, async races, state corruption, and security flaws:

- **Async control flow and races**: Check for unawaited promises that drop errors or run out of order, stale closures and race conditions in concurrent state updates, and effects/requests missing `AbortController` or cancellation guards so out-of-order responses overwrite newer state.
- **Partial failures and cleanup**: Verify `Promise.all` / multi-step async workflows handle partial failure without leaving corrupted state, and confirm event listeners, timers, streams, and subscriptions are cleaned up on teardown or error.
- **Runtime type soundness**: Flag unsafe `as` casts, non-null assertions (`!`), and `any` escapes that mask `null`/`undefined` or mismatched runtime shapes on API, JSON, or storage boundaries without validation.
- **Coercion and collection traps**: Watch for falsy defaults (`||`) clobbering `0`, `""`, or `false` where `??` is required; `Array.prototype.sort()` without a numeric comparator; mutating shared/frozen state or props in place; and `parseInt` / `Date` parsing edge cases.
- **Prototype and injection security**: Check for prototype pollution via unguarded dynamic property writes (`obj[key] = val` allowing `__proto__`, `constructor`, or `prototype`), XSS via `innerHTML`/`dangerouslySetInnerHTML`/`javascript:` URLs, open redirects, SQL/command injection, and `eval`/`new Function` on untrusted data.
- **Denial of service**: Watch for catastrophic backtracking regexes (ReDoS) applied to untrusted strings and unbounded in-memory buffering of request bodies or streams.
