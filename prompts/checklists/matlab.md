# MATLAB and Octave review checklist

Focus on matrix semantics, indexing bugs, numerical validity, and resource leaks:

- **Operators and transpose bugs**: Check matrix vs element-wise operators (`*` vs `.*`, `/` vs `./`, `^` vs `.^`) and conjugate transpose `'` vs non-conjugate transpose `.'` on complex-valued arrays.
- **Indexing and dimension edge cases**: Watch for 0-based vs 1-based indexing errors, `length(A)` returning the largest dimension instead of `numel(A)` or `size(A, dim)` on empty or 1xN/NxM inputs, and unintended implicit dimension expansion/broadcasting.
- **Control flow and scoping**: Flag bitwise/array `&` and `|` used where scalar short-circuit `&&` and `||` are needed (or vice versa on vector masks), and local variables shadowing built-in functions (`i`, `j`, `sum`, `mean`, `length`, `size`).
- **Numerical stability and resources**: Check `NaN` comparisons (`x == NaN` is always false; use `isnan`), unchecked division by zero or ill-conditioned `inv(A)*b` instead of `A\b`, unclosed file handles (`fopen` without `onCleanup(@() fclose(fid))`), and `eval`/`feval` called on untrusted input.
