[CmdletBinding()]
param([switch] $AliTokenPlan, [switch] $CheckLocal)

& (Join-Path $PSScriptRoot 'run_multiturn_acceptance.ps1') -Suite prd56 @PSBoundParameters
exit $LASTEXITCODE
