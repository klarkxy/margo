import json
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent
SUMMARY = ROOT / 'summarize.py'


def matrix():
    for line in (ROOT.parent / 'cases/ptc/debits.jsonl').read_text(encoding='utf-8').splitlines():
        case = json.loads(line)['id']
        for ptc in (False, True):
            for warm in (False, True):
                yield dict(Case=case, PTC=ptc, Warm=warm, Valid=True, Found=case != 'recheck',
                           FalsePositive=False, Usage=dict(uncached_input=1, cache_read=0,
                                                           cache_write=0, output=1),
                           Turns=1, MS=1, Native=1, Scripts=0)


def log(rows):
    return ''.join('    p09_test.go:1: ' + json.dumps(row, separators=(',', ':')) + '\n' for row in rows)


class SummaryTests(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory(dir=ROOT)
        self.addCleanup(work.cleanup)
        self.work = Path(work.name)
        self.rows = list(matrix())

    def invoke(self, *args):
        return subprocess.run(args, cwd=self.work, capture_output=True, encoding="utf-8", timeout=30)

    def test_default_archive(self):
        result = self.invoke(sys.executable, SUMMARY)
        self.assertEqual(result.returncode, 0, result.stderr)
        for n in (1, 2):
            self.assertIn(f'run {n} cells 28', result.stdout)

    def test_autonomous_cases_and_false_withdrawal(self):
        cases_path = ROOT.parent / 'cases/ptc/debits_autonomous.jsonl'
        cases = [json.loads(line) for line in cases_path.read_text(encoding='utf-8').splitlines() if line.strip()]
        rows = []
        for c in cases:
            for ptc in (False, True):
                for warm in (False, True):
                    rows.append(dict(
                        Case=c['id'], Mode='autonomous', PTC=ptc, Warm=warm, Valid=True,
                        Found=c['line'] > 0, FalsePositive=False, Reproduced=c['line'] > 0,
                        FalseWithdrawal=False, Executed=1, Host=0, Internal=0, Visible=80,
                        Reread=0, FollowupReads=0, PostScriptReads=0,
                        Usage=dict(uncached_input=10, cache_read=0, cache_write=0, output=5),
                        Turns=1, MS=10, Native=1, Scripts=0, Errors=0, Fallback=0,
                    ))
        for r in rows:
            if r['Case'] == 'recheck_valid' and r['PTC'] and not r['Warm']:
                r['Found'] = False
                r['Reproduced'] = False
                r['FalseWithdrawal'] = True
        (self.work / 'auto.txt').write_text(log(rows), encoding='utf-8')
        result = self.invoke(sys.executable, SUMMARY, '--cases', str(cases_path), 'auto.txt')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('run 1 cells 32', result.stdout)
        self.assertIn('false withdrawals 1', result.stdout)
        self.assertIn('CHECK', result.stdout)

    def test_each_input_required(self):
        (self.work / 'good.txt').write_text(log(self.rows), encoding='utf-8')
        for bad in ('', 'FAIL: no provider\n', log(self.rows[:-1]), log(self.rows + self.rows[:1])):
            (self.work / 'bad.txt').write_text(bad, encoding='utf-8')
            for order in [('good.txt', 'bad.txt'), ('bad.txt', 'good.txt')]:
                with self.subTest(size=len(bad), order=order):
                    result = self.invoke(sys.executable, SUMMARY, *order)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn('bad.txt', result.stderr)
                    self.assertNotIn('all N', result.stdout)

    @unittest.skipUnless(shutil.which('pwsh'), 'PowerShell 7 required')
    def test_readme_native_status(self):
        block = (ROOT / 'README.md').read_text(encoding='utf-8').split('```powershell\n', 1)[1].split('```')[0]
        # Use a native Python process for real LASTEXITCODE and output redirection.
        stub = '''
import pathlib, sys
if sys.argv[1] == 'build':
    pathlib.Path('.p09/client.exe').touch()
else:
    print(pathlib.Path(sys.argv[1] + '.txt').read_text(), end='')
    sys.exit(int(sys.argv[2]))
'''
        (self.work / 'stub.py').write_text(stub, encoding='utf-8')
        (self.work / '.p09').mkdir()
        for source in (SUMMARY, ROOT.parent / 'cases/ptc/debits.jsonl'):
            target = self.work / source.relative_to(ROOT.parent.parent)
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(source, target)
        (self.work / '2.txt').write_text(log(self.rows), encoding='utf-8')
        for first, second, invalid in [(0, 0, False), (7, 0, True), (0, 0, True),
                                       (7, 0, False), (0, 8, False), (7, 8, False)]:
            with self.subTest(first=first, second=second, invalid=invalid):
                self.rows[0]['Valid'] = not invalid
                (self.work / '1.txt').write_text(log(self.rows), encoding='utf-8')
                prefix = '''
$codes = @(%d, %d)
function go {
  if ($args[0] -eq 'build') { python stub.py build }
  else { python stub.py $n $codes[($n-1)] }
}
''' % (first, second)
                (self.work / 'run.ps1').write_text(prefix + block, encoding='utf-8')
                result = self.invoke('pwsh', '-NoProfile', '-File', 'run.ps1')
                self.assertIn(f'run1={first} run2={second} summary={int(invalid)}', result.stdout, result.stderr)
                self.assertEqual(result.returncode != 0, bool(first or second or invalid))
                self.assertIn('all N 27 1' if invalid else 'all N 28 0', result.stdout)
                self.assertEqual('CHECK' in result.stdout, invalid)
