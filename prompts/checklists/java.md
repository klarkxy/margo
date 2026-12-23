# Java review checklist

Focus on concurrency bugs, resource leaks, contract violations, and security flaws:

- **Concurrency and visibility**: Check for unsynchronized shared mutable fields, double-checked locking without `volatile`, non-atomic check-then-act sequences on `ConcurrentHashMap`, lock-ordering deadlocks, shared non-thread-safe instances (`SimpleDateFormat`, `Calendar`), and `ThreadLocal` values not removed in pooled threads.
- **Resources and interruption**: Verify streams, JDBC connections, statements, result sets, and locks are closed via try-with-resources or `finally`; flag catching `InterruptedException` without restoring `Thread.currentThread().interrupt()`; watch for DB transactions held open across remote network calls.
- **Nulls, equality, and collections**: Flag `==` used instead of `.equals()` on `String` or boxed numbers, broken `equals`/`hashCode` contracts when keys are stored in maps/sets, unboxing `null` (`Integer`/`Boolean`) causing `NullPointerException`, mutating collections during iteration, mutating unmodifiable collections (`List.of`, `Collections.unmodifiable*`), and structural `add`/`remove` calls on fixed-size `Arrays.asList` views.
- **Numeric and encoding traps**: Watch for `int` overflow in size/time/index arithmetic, `String.getBytes()` / `InputStreamReader` relying on platform default charset instead of explicit `StandardCharsets.UTF_8`, and `BigDecimal(double)` constructor precision bugs.
- **Security boundaries**: Flag SQL injection via string concatenation or raw interpolation (`${}` in MyBatis), XXE in XML parsers without disabling DOCTYPE/external entities, unsafe deserialization (`ObjectInputStream`), path traversal (`Path.resolve` without `normalize().startsWith(root)`), Zip Slip on archive extraction, and SSRF.
