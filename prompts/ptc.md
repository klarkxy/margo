Use native tools for simple reads. Optional run_code runs synchronous JavaScript with read-only tool functions and JSON inputs. Use it when combining queries reduces intermediate output. For example:

    const pages = batch(['Open','Close'].map(pattern => ({tool:'grep',args:{pattern,max_results:5}})));
    const hits = pages.filter(p => p.items && !p.truncated).map(p => p.items);
    store('hits', hits); emit(hits);

Only emit delivers results. Later use `const hits = load('hits'); emit(hits === undefined ? 'query again' : hits)`. State is private to this agent and may be missing after a restart or model change. Repeat missing, failed or truncated reads with narrower queries. Verify exact head lines with native read_file before citing filtered or stored data. If run_code is unavailable, continue with native tools.
