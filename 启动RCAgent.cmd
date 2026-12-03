@echo off
setlocal EnableExtensions DisableDelayedExpansion

set "RCAgentUiDir=%~dp0frontend"
set "RCAgentUiOutput=%RCAgentUiDir%\build\RCAgent.html"
where.exe node.exe >nul 2>&1
if errorlevel 1 (
    echo Node.js was not found on PATH. Install Node.js and launch again. 1>&2
    goto failed
)

node.exe "%RCAgentUiDir%\build-ui.cjs" "%RCAgentUiDir%\RCAgent.html" "%RCAgentUiOutput%" || goto failed

if /i "%~1"=="--build-only" exit /b 0
node.exe "%RCAgentUiDir%\launch-ui.cjs" %* || goto failed
exit /b 0

:failed
if "%~1"=="" pause
exit /b 1
