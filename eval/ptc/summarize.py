"""Summarize complete paired runs from verbose Go output or samples.jsonl."""
import argparse
import json
import math
import sys
from collections import Counter
from pathlib import Path

parser = argparse.ArgumentParser(description='Summarize paired native vs PTC evaluation samples.')
parser.add_argument('--cases', type=Path, default=Path(__file__).parent.parent / 'cases/ptc/debits.jsonl',
                    help='Path to ground-truth JSONL cases file.')
parser.add_argument('paths', nargs='*', type=Path, help='Log or JSONL sample files.')
args = parser.parse_args()

cases = [json.loads(line) for line in args.cases.read_text(encoding='utf-8').splitlines() if line.strip()]
case_meta = {c['id']: c for c in cases}
expected = Counter((c['id'], arm, warm) for c in cases for arm in (False, True) for warm in (False, True))
rows = []
runs = {}
for path in args.paths or [Path(__file__).with_name('samples.jsonl')]:
    before = len(rows)
    for line in Path(path).read_text(encoding='utf-8').splitlines():
        pos = line.find('{"Case":')
        if pos >= 0:
            row = json.loads(line[pos:])
            rows.append(row)
            run = (str(path), row.get('Run', 1))
            runs.setdefault(run, Counter())[(row['Case'], row['PTC'], row['Warm'])] += 1

    if len(rows) == before:
        sys.exit(f'{path}: no samples found')

for (path, run), counts in runs.items():
    if counts != expected:
        sys.exit(f'{path}: run {run}: incomplete run, duplicate cell or unknown case')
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
for run, counts in runs.items():
    print('run', run[1], 'cells', sum(counts.values()))
for arm in (False, True):
    observed = [r for r in rows if r['PTC'] == arm and r['Valid'] and 'FollowupReads' in r]
    script_samples = [r for r in observed if r.get('Scripts', 0) > 0]
    post_script = sum(r.get('PostScriptReads', 0) for r in observed)
    post_script_samples = sum(r.get('PostScriptReads', 0) > 0 for r in observed)
    false_withdrawals = sum(bool(r.get('FalseWithdrawal')) for r in observed)
    print('P' if arm else 'N', 'instrumented samples', len(observed),
          'executions', sum(r['Executed'] for r in observed),
          'with follow-up', sum(r['FollowupReads'] > 0 for r in observed),
          'follow-up calls', sum(r['FollowupReads'] for r in observed),
          'script samples', len(script_samples),
          'post-script read samples', post_script_samples,
          'post-script reads', post_script,
          'false withdrawals', false_withdrawals)
for r in rows:
    positive = case_meta[r['Case']]['line'] > 0
    if not r['Valid'] or r['FalsePositive'] or r.get('FalseWithdrawal') or (positive and not r['Found']):
        print('CHECK', r)

if any(not r['Valid'] for r in rows):
    sys.exit(1)
