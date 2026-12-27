#requires -Version 7.2
# Offline only. Project a complete four-arm study onto the fields needed by
# margo-eval compare. No model client, case setup, Git command or network I/O.
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string] $Root,
    [Parameter(Mandatory)][string] $Out,
    [string[]] $Cases = @(
        'ds-bot-pr2661-a79c87ee', 'ds-bot-pr2724-b4fc2ba8', 'ds-bot-pr2758-977c070c',
        'browser-use-browser-use-857', 'browser-use-browser-use-1482', 'gofr-dev-gofr-1355'
    )
)

$ErrorActionPreference = 'Stop'
$Root = (Get-Item -LiteralPath $Root).FullName
$model = 'magpie/remote-magpie/group/deepseek-v4.1-flash'
$arms = [ordered]@{
    base = @{}
    filter = @{conservative_filter = $true}
    reason = @{reasoning_first = $true}
    check = @{search_checkpoint_rounds = 5}
}

function Read-Measurement([string] $CaseName, [string] $Arm) {
    $where = "$CaseName/$Arm"
    $dir = Join-Path $Root "runs/$where"
    $file = Join-Path $dir 'report.json'
    if (-not (Test-Path -LiteralPath $file)) {
        $file = Join-Path $dir "cases/$CaseName/report.json"
    }
    # Hash the same bytes that are parsed. The archived reports predate
    # input_kind. Match those exact originals before reusing verified metadata.
    $bytes = [IO.File]::ReadAllBytes([IO.Path]::GetFullPath($file))
    $digest = [Convert]::ToHexString([Security.Cryptography.SHA256]::HashData($bytes)).ToLowerInvariant()
    $r = [Text.Encoding]::UTF8.GetString($bytes) | ConvertFrom-Json -AsHashtable
    $historical = !$r.Contains('input_kind')
    if ($historical) {
        $archive = Get-Content -LiteralPath (Join-Path $PSScriptRoot "$Arm.json") -Raw | ConvertFrom-Json -AsHashtable
        $verified = @($archive.cases | Where-Object {
            $_.case -ceq $CaseName -and $_.report_sha256 -ceq $digest -and
            $_.base -ceq $r.base -and $_.head -ceq $r.head
        })
        if ($verified.Count -ne 1) { throw "Unverified historical input for $where" }
        foreach ($key in 'input_kind','merge_base','reviewed_files','coverage') {
            $r[$key] = $verified[0][$key]
        }
    }
    if ($r.case -cne $CaseName -or $r.model -cne $model -or $r.effort -cne 'low' -or
        $r.plan -cne 'survey' -or !$r.base -or !$r.head -or !$r.verdict -or
        $r.input_kind -cne 'git' -or !$r.merge_base -or $r.patch_sha256 -or
        $r.coverage -cne 'complete' -or $r.reviewed_files -le 0 -or
        $null -eq $r.duration_ms -or $r.duration_ms -lt 0 -or
        $r.error -or $r.timed_out -or $r.incomplete_directions.Count -or $r.failures.Count -or
        $r.filter_report.error -or !$r.evidence_check -or !$r.agents.Count) {
        throw "Unexpected settings or incomplete result for $where"
    }
    if (($r.experiments | ConvertTo-Json -Compress) -cne ($arms[$Arm] | ConvertTo-Json -Compress) -or
        [bool]$r.filter_report.enabled -ne ($Arm -eq 'filter')) {
        throw "Unexpected experiment for $where"
    }
    $log = [IO.Path]::GetFullPath($r.log_dir)
    $cache = [IO.Path]::GetFullPath((Join-Path $Root "state/$CaseName/cache/margo/logs"))
    if ([IO.Path]::GetDirectoryName($log) -ne $cache) { throw "Unexpected log directory for $where" }
    $manifest = Get-Content -LiteralPath (Join-Path $log 'manifest.json') -Raw | ConvertFrom-Json -AsHashtable
    $metrics = Get-Content -LiteralPath (Join-Path $log 'metrics.json') -Raw | ConvertFrom-Json -AsHashtable
    $usage = Get-Content -LiteralPath (Join-Path $log 'usage.json') -Raw | ConvertFrom-Json -AsHashtable
    if ($manifest.status -cne 'complete' -or $manifest.coverage.selected.Count -ne $r.reviewed_files -or
        $metrics.agents.Count -ne $r.agents.Count -or
        'planner' -cnotin $r.agents.kind -or 'reviewer' -cnotin $r.agents.kind -or 'survey' -cnotin $r.agents.kind) {
        throw "Coverage or agent mismatch for $where"
    }
    $zeroUsageTurns = 0
    foreach ($a in $metrics.agents) {
        if ("magpie/$($a.model)" -cne $model -or $a.effort -cne 'low') { throw "Agent settings drift for $where" }
        if ($null -eq $a.zero_usage_turns -or $a.zero_usage_turns -ne 0) { throw "Incomplete agent usage for $where" }
        $zeroUsageTurns += $a.zero_usage_turns
    }
    if (!$historical -and ($null -eq $r.zero_usage_turns -or $r.zero_usage_turns -ne $zeroUsageTurns)) {
        throw "Missing or inconsistent usage coverage for $where"
    }
    foreach ($key in 'uncached_input','cache_read','cache_write','output','reasoning') {
        if ($null -eq $r.usage[$key] -or $r.usage[$key] -lt 0 -or $r.usage[$key] -ne $usage.total[$key]) { throw "Usage mismatch for $where" }
    }

    $total = $r.usage.uncached_input + $r.usage.cache_read + $r.usage.cache_write + $r.usage.output
    if ($total -le 0 -or $total -ne $r.total_tokens) { throw "Invalid token total for $where" }

    $row = [ordered]@{}
    foreach ($key in 'case','base','head','input_kind','merge_base','reviewed_files','model','effort','plan','experiments','verdict','duration_ms',
                     'matched_expected','total_expected','total_actual','known_false_total','usage') {
        $row[$key] = $r[$key]
    }
    $row.expected = @(foreach ($label in $r.expected) {
        $item = [ordered]@{id=$label.id; path=$label.path; start_line=$label.start_line; end_line=$label.end_line}
        if ($label.matched) {
            $item.matched = [ordered]@{id=$label.matched.id; start_line=$label.matched.start_line; end_line=$label.matched.end_line}
        }
        $item
    })
    $row.known_false_hits = @(foreach ($hit in $r.known_false_hits) {
        if ([string]::IsNullOrWhiteSpace($hit.known_id)) { throw "Missing known negative ID for $where" }
        [ordered]@{known_id=$hit.known_id; actual_id=$hit.actual_id}
    })
    $row.unmatched_actual = @(foreach ($actual in $r.unmatched_actual) { @{id=$actual.id} })
    if ($row.expected.Count -ne $r.total_expected -or @($row.expected | Where-Object { $_.matched }).Count -ne $r.matched_expected -or
        $row.unmatched_actual.Count + $row.known_false_hits.Count + $r.matched_expected -ne $r.total_actual) {
        throw "Finding count mismatch for $where"
    }
    $ids = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
    $actualIDs = @(
        foreach ($label in $row.expected) { if ($label.matched) { $label.matched.id } }
        foreach ($hit in $row.known_false_hits) { $hit.actual_id }
        foreach ($actual in $row.unmatched_actual) { $actual.id }
    )
    foreach ($id in $actualIDs) {
        if ([string]::IsNullOrWhiteSpace($id) -or !$ids.Add($id)) { throw "Invalid finding ID for $where" }
    }
    if ($ids.Count -ne $r.total_actual) { throw "Missing finding ID for $where" }
    $row.agents = @(foreach ($a in $r.agents) {
        if ($a.failed -or $a.stats.failed -or $a.error -or !$a.kind -or $a.stats.turns -le 0) { throw "Failed or unmeasured agent for $where" }
        $stats = [ordered]@{turns=$a.stats.turns}
        foreach ($key in 'search_checkpoint_fired','stop_reason','stream_drops') {
            if ($a.stats[$key]) { $stats[$key] = $a.stats[$key] }
        }
        [ordered]@{kind=$a.kind; stats=$stats}
    })
    $row.evidence_check = [ordered]@{
        total_refs=$r.evidence_check.total_refs
        verified_refs=$r.evidence_check.verified_refs
    }
    if ($r.filter_report) {
        $f = $r.filter_report
        if ($null -eq $f.evaluated_count -or $null -eq $f.kept_count -or $f.kept_count -ne $r.total_actual -or
            $f.evaluated_count -ne ($f.kept_count + $f.removed.Count) -or
            ($f.evaluated_count -gt 0) -ne ('filter' -cin $r.agents.kind)) {
            throw "Filter measurement mismatch for $where"
        }
        $row.filter_report = [ordered]@{enabled=$f.enabled; evaluated_count=$f.evaluated_count; kept_count=$f.kept_count}
        foreach ($key in 'removed','downgraded','vetoed') {
            $row.filter_report[$key] = @(foreach ($record in $f[$key]) { @{ground=$record.ground} })
        }
        if ($f.evaluated_count) {
            $row.filter_usage = $usage.agents['conservative-filter'].usage
            if (!$row.filter_usage) { throw "Missing filter usage for $where" }
        }
    }
    $row.coverage = $manifest.status
    $row.report_sha256 = $digest
    $row.zero_usage_turns = $zeroUsageTurns
    # Hash the ordered reference fields before discarding the comment text.
    # The model's matches and per-arm status are intentionally excluded.
    $labels = @(foreach ($label in $r.expected) {
        $ref = [ordered]@{}
        foreach ($key in 'id','kind','path','start_line','end_line','summary','source') {
            if ($null -eq $label[$key]) { throw "Missing reference field $key for $where" }
            $ref[$key] = $label[$key]
        }
        $ref
    })
    $json = ConvertTo-Json -InputObject $labels -Compress -Depth 4
    $hash = [Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($json))
    $row.expected_sha256 = [Convert]::ToHexString($hash).ToLowerInvariant()
    return $row
}

if (!$Cases.Count -or @($Cases | Sort-Object -Unique).Count -ne $Cases.Count) { throw 'Use distinct case IDs' }
$files = @{}
$references = @{}
foreach ($arm in $arms.Keys) {
    $lines = foreach ($id in $Cases) {
        if ($id -cnotmatch '^[a-z0-9-]+$') { throw 'Invalid case ID' }
        $row = Read-Measurement $id $arm
        if ($references.ContainsKey($id) -and $references[$id] -cne $row.expected_sha256) {
            throw "Reference labels differ for $id/$arm"
        }
        $references[$id] = $row.expected_sha256
        $row | ConvertTo-Json -Compress -Depth 12
    }
    $header = [ordered]@{dataset='paired-368'; model=$model; effort='low'; plan='survey'; experiments=$arms[$arm]}
    $headerJSON = $header | ConvertTo-Json -Compress
    $prefix = $headerJSON.Substring(0, $headerJSON.Length - 1)
    $files[$arm] = $prefix + ',"cases":[' + [char]10 + ($lines -join (',' + [char]10)) + [char]10 + ']}'
}
New-Item -ItemType Directory -Path $Out -Force | Out-Null
foreach ($arm in $arms.Keys) {
    Set-Content -LiteralPath (Join-Path $Out "$arm.json") -Value ($files[$arm] + [char]10) -Encoding utf8NoBOM -NoNewline
}
