# Rust review checklist

Focus on soundness, panic paths, async/concurrency hazards, and security boundaries:

- **Unsafe and FFI soundness**: Verify every `unsafe` block upholds aliasing (`&mut` exclusivity), alignment, lifetime, initialization, and valid-value invariants (UTF-8, enum discriminants); check `Send`/`Sync` impls for thread-safety assumptions; verify FFI handles NUL termination, ownership, and prevents unwinding across `extern` boundaries.
- **Panic paths on runtime input**: Flag `.unwrap()`, `.expect()`, direct indexing (`slice[i]`), UTF-8 byte-index slicing (`&s[..n]`) that can split a multi-byte character, and unchecked division/modulo by zero or `T::MIN / -1` when driven by external or edge-case inputs.
- **Numeric casts and arithmetic**: Watch for `as` conversions silently truncating values or flipping signs (`usize`/`u64`/`i64`/`i32`), integer overflow/underflow silently wrapping in default release builds (or panicking when `overflow-checks` is enabled), saturating vs wrapping intent mismatches, and unchecked allocation sizes derived from untrusted input.
- **Async and locking**: Flag `std::sync::MutexGuard` or `RefCell` borrows held across `.await` points, blocking I/O on async runtime worker threads, lock-ordering deadlocks, and non-cancellation-safe futures in `select!` loops that drop partially read data or leave state inconsistent.
- **Drop and resource behavior**: Watch for ignored `Result` values (especially on flush/close/send), `mem::forget` or reference cycles (`Rc`/`Arc`) leaking resources, and fallible cleanup buried silently in `Drop`.
- **Security boundaries**: Check `Path::join` with untrusted input (an absolute RHS replaces the base path completely), symlink traversal outside confined roots, command argument injection, and non-constant-time secret comparisons.
