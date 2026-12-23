# C and C++ review checklist

Focus on memory safety, undefined behavior, resource lifecycles, concurrency, and security:

- **Memory and lifetime safety**: Check for buffer over-reads/over-writes, missing NUL terminators after `strncpy` truncation, `snprintf` calls with `size == 0`, negative error returns, or return values `>= size` used directly as written length or buffer advance, use-after-free, double-free, uninitialized reads, and dangling pointers, references, `std::string_view`, or iterators invalidated by container reallocation.
- **Undefined behavior and integer arithmetic**: Flag signed integer overflow, unsigned wraparound in allocation or bounds math (`count * sizeof(T)`), signed/unsigned comparison mismatches, invalid bit shifts, null-pointer dereferences, and strict-aliasing violations.
- **Resource and exception safety**: Verify heap allocations, file descriptors, locks, and OS handles are released on every early-return and C++ exception path; check polymorphic base classes for virtual destructors; verify owning types follow Rule of Three/Five/Zero (no accidental shallow copy of raw pointers).
- **Concurrency and signals**: Check for data races on shared objects, lock-ordering deadlocks, condition-variable waits without a predicate loop (spurious wakeups), incorrect atomic memory orders, and non-async-signal-safe calls inside signal handlers.
- **Error checking and security**: Flag unchecked return values from allocation, I/O, bounds, or crypto functions; format-string vulnerabilities (`printf(user_str)`); command injection via `system`/`popen`; and path traversal or TOCTOU races on filesystem checks.
