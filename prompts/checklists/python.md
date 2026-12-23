# Python review checklist

Focus on verifiable runtime bugs, concurrency hazards, resource leaks, and security flaws:

- **Mutable state and scoping**: Flag mutable default arguments (`def f(x=[])`), shallow copies aliasing nested containers, class attributes mutated as per-instance state, late-binding loop closures capturing the loop variable, and mutating a `list`/`dict`/`set` while iterating over it.
- **Resource and transaction lifecycles**: Ensure files, sockets, cursors, HTTP sessions, and locks use context managers (`with` / `async with`) or `try`/`finally`; verify database transactions roll back cleanly on failure rather than leaving partial writes.
- **Exception handling**: Flag bare `except:` or `except BaseException` blocks that swallow `asyncio.CancelledError` (which inherits from `BaseException` in Python 3.8+; `except Exception` catches it only on Python 3.7), broad `except Exception` blocks that mask real failures with silent fallbacks, or handlers that leave objects partially initialized.
- **Async and thread safety**: Watch for blocking I/O or heavy CPU work inside `async def` coroutines stalling the event loop, unawaited coroutines, background tasks whose exceptions are never observed, and unsynchronized shared state across threads or workers.
- **Data and numeric pitfalls**: Check for truthiness traps (`if not x:` treating `0`, `0.0`, or `""` as `None`), floating-point precision errors in financial or exact comparisons, naive vs timezone-aware `datetime` mixing, and `os.path.join(base, user)` discarding `base` when `user` is absolute.
- **Security boundaries**: Flag `subprocess` with `shell=True` or unvalidated arguments, `eval`/`exec`/`pickle.loads`/`yaml.load` (non-`safe_load`) on untrusted input, SQL or template injection (f-strings/formatting in queries or unescaped templates), SSRF, and `random` used instead of `secrets` for tokens or nonces.
