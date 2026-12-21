"""Summarize complete paired runs from verbose Go output or samples.jsonl."""
import json
import math
import sys
from collections import Counter
from pathlib import Path

cases = json.loads((Path(__file__).parent.parent / 'cases/ptc/debits.json').read_text())
expected = Counter((c['id'], arm, warm) for c in cases for arm in (False, True) for warm in (False, True))
rows = []
for path in sys.argv[1:] or [Path(__file__).with_name('samples.jsonl')]:
    for line in Path(path).read_text(encoding='utf-8').splitlines():
        pos = line.find('{"Case":')
        if pos >= 0:
            rows.append(json.loads(line[pos:]))

counts = Counter((r['Case'], r['PTC'], r['Warm']) for r in rows)
if not rows or counts != Counter({k: len(rows) // len(expected) for k in expected}):
    sys.exit('Incomplete matrix or unknown case')
if any(r['Valid'] and r['Usage'] is None for r in rows):
    sys.exit('Offline replay has no model verdicts')

print('case arm valid failed turns uncached hit write out ms p95 logical executed host internal visible repeats followups scripts errors fallback found FP exact')
for case in [c['id'] for c in cases] + ['all']:
    for arm in (False, True):
        group = [r for r in rows if r['PTC'] == arm and case in (r['Case'], 'all')]
        valid = [r for r in group if r['Valid']]
        def total(field):
            if any(field not in r for r in valid):
                return '-'
            return sum(r[field] for r in valid)
        times = sorted(r['MS'] for r in valid)
        usage = [sum(r['Usage'][k] for r in valid) for k in ('uncached_input', 'cache_read', 'cache_write', 'output')]
        print(case, 'P' if arm else 'N', len(valid), len(group) - len(valid), total('Turns'), *usage,
              sum(times), times[math.ceil(.95 * len(times))-1] if times else '-', total('Native') + total('Scripts'),
              *(total(k) for k in 'Executed Host Internal Visible Reread FollowupReads Scripts Errors Fallback Found FalsePositive Reproduced'.split()))
for r in rows:
    if not r['Valid'] or r['FalsePositive'] or (r['Case'] != 'recheck' and not r['Found']):
        print('CHECK', r)
