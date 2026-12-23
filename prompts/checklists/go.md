# Go review checklist

Focus on verifiable defects, concurrency bugs, resource leaks, and security boundaries:

- **Concurrency and locking**: Check for unsynchronized concurrent map/slice/struct access, copying a `sync.Mutex`/`sync.RWMutex` or `sync.WaitGroup` by value, holding a lock across blocking I/O or recursive re-acquisition, and `WaitGroup.Add` called inside a goroutine instead of before `go`.
- **Goroutine and timer leaks**: Verify every spawned goroutine has a reachable exit path on context cancellation, error, or shutdown; ensure unbuffered channel sends/receives cannot block forever when a peer exits; ensure `time.Ticker` and `context.WithCancel`/`WithTimeout` call `Stop()`/`cancel()`.
- **Resource lifecycles and `defer`**: Check for unclosed `http.Response.Body`, files, `sql.Rows`, or prepared statements; flag `defer` placed inside loops that accumulate open handles; verify errors from `Close()`/`Flush()` are checked on write paths.
- **Nil and interface traps**: Watch for typed-nil values returned through an interface (especially custom `error` pointers), unchecked type assertions (`x.(T)`) that panic on unexpected types, and `err` variable shadowing in inner scopes that hides failures.
- **Slices, maps, and integers**: Check for unintended backing-array aliasing when slicing and appending, nondeterministic logic depending on map iteration order, and integer overflow or narrowing casts (`int64` to `int32`/`uint`) on untrusted sizes or offsets.
- **Error propagation and context**: Flag silently ignored errors, `errors.Is`/`errors.As` bypassed by string comparison or direct equality on wrapped errors, and long loops or retries that ignore `ctx.Err()`.
- **Security boundaries**: Flag SQL/command string concatenation instead of parameterized queries or arg slices, path traversal where `filepath.Join` is used without root confinement (`os.OpenInRoot`), unvalidated SSRF/redirect URLs, and timing-unsafe secret comparisons.
