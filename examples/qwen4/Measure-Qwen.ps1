[CmdletBinding()]
param(
    [ValidateRange(4096, 262144)] [int[]] $Context = @(262144),
    [ValidateRange(32, 4096)] [int[]] $Batch = @(256, 512, 1024),
    [ValidateRange(1, 20)] [int] $Runs = 3,
    [ValidateRange(1, 20000)] [int] $Rows = 512
)

$ErrorActionPreference = 'Stop'
$api = 'http://127.0.0.1:11434/api'
$model = 'llmgw-qwen4:262k'
$records = (1..$Rows | ForEach-Object { "Record $_ has status OK and latency $($_ % 97) ms." }) -join "`n"

function Invoke-Sample([int] $Window, [int] $BatchSize, [string] $Prompt, [int] $Tokens) {
    $body = @{
        model = $model
        stream = $false
        prompt = $Prompt
        options = @{ num_ctx = $Window; num_batch = $BatchSize; num_predict = $Tokens; seed = 42 }
    } | ConvertTo-Json -Depth 4
    Invoke-RestMethod -Method Post -Uri "$api/generate" -Body $body -ContentType 'application/json' -MaximumRedirection 0 -TimeoutSec 1800
}

foreach ($window in $Context) {
    foreach ($batchSize in $Batch) {
        $null = Invoke-Sample $window $batchSize 'Warm up.' 1
        $loaded = (Invoke-RestMethod -Uri "$api/ps" -MaximumRedirection 0).models | Where-Object name -eq $model
        if ($loaded.context_length -ne $window) {
            throw "Requested $window tokens, but Ollama reports '$($loaded.context_length)'. Check ollama ps and the server log."
        }

        foreach ($run in 1..$Runs) {
            $prompt = "$([guid]::NewGuid())`n$records`nList the 100 slowest records and explain the ranking."
            $result = Invoke-Sample $window $batchSize $prompt 256
            if ($result.prompt_eval_duration -le 0 -or $result.eval_duration -le 0 -or $result.prompt_eval_count -le 0 -or $result.eval_count -le 0) {
                throw 'Ollama did not return usable token timings.'
            }

            if ($result.prompt_eval_count + $result.eval_count -ge $window) {
                Write-Warning 'Sample reached the context limit. Reduce -Rows before comparing timings.'
            }

            [pscustomobject]@{
                Context = $window
                Batch = $batchSize
                Run = $run
                VRAMGiB = [math]::Round($loaded.size_vram / 1GB, 2)
                InputTokens = $result.prompt_eval_count
                PrefillTPS = [math]::Round(1e9 * $result.prompt_eval_count / $result.prompt_eval_duration, 1)
                OutputTokens = $result.eval_count
                DecodeTPS = [math]::Round(1e9 * $result.eval_count / $result.eval_duration, 1)
            }
        }
    }
}