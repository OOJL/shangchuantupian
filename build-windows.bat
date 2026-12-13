@echo off
cd /d "%~dp0"
go test ./... || exit /b 1
go build -trimpath -ldflags="-s -w -H=windowsgui" -o CatboxBatchManager.exe . || exit /b 1
echo Built CatboxBatchManager.exe
pause
