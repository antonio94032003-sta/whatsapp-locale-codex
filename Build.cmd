@echo off
setlocal
set "GOOS=windows"
set "GOARCH=amd64"
set "GOAMD64=v1"
set "CGO_ENABLED=0"
set "project=%~dp0"
set "bin=%project%plugins\whatsapp-locale\bin"
where.exe go.exe >nul 2>nul
if errorlevel 1 (
    echo Install Go 1.26 or later and reopen the terminal.
    exit /b 1
)
if not exist "%bin%" mkdir "%bin%"
if errorlevel 1 exit /b 1

call :buildModule whatsapp-bridge whatsapp-bridge.exe
if errorlevel 1 exit /b 1
call :buildModule whatsapp-mcp-server whatsapp-mcp.exe
if errorlevel 1 exit /b 1
go build -trimpath -buildvcs=false -o "%bin%\whatsapp-locale.exe" "%project%src\launcher.go"
if errorlevel 1 exit /b 1
echo Build complete. See README.md for installation.
exit /b 0

:buildModule
pushd "%project%src\%~1" || exit /b 1
go build -mod=readonly -trimpath -buildvcs=false -o "%bin%\%~2" .
set "result=%errorlevel%"
popd
exit /b %result%
