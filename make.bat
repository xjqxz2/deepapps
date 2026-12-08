@echo off
REM deepapps Windows 构建脚本（与 Makefile 等价，给没有 make 的环境用）
setlocal

if "%APP%"=="" set APP=deepapps
if "%BIN_DIR%"=="" set BIN_DIR=bin
set CGO_ENABLED=0
set GOFLAGS=-trimpath

if "%GOPROXY%"=="" set GOPROXY=https://goproxy.cn,direct
if "%GOSUMDB%"=="" set GOSUMDB=sum.golang.google.cn

if "%~1"=="" goto build
if "%~1"=="build" goto build
if "%~1"=="test" goto test
if "%~1"=="vet" goto vet
if "%~1"=="fmt" goto fmt
if "%~1"=="build-all" goto buildall
echo 未知目标: %~1
exit /b 1

:build
if not exist %BIN_DIR% mkdir %BIN_DIR%
go build %GOFLAGS% -o %BIN_DIR%\%APP%.exe .\cmd\deepapps
goto end

:test
go test ./...
goto end

:vet
go vet ./...
goto end

:fmt
gofmt -w .\cmd .\apis .\bootstrap .\internal .\pkg .\migrations
goto end

:buildall
if not exist %BIN_DIR% mkdir %BIN_DIR%
set CGO_ENABLED=0
set GOOS=linux
set GOARCH=amd64
go build %GOFLAGS% -o %BIN_DIR%\%APP%-linux-amd64.exe .\cmd\deepapps
set GOOS=windows
set GOARCH=amd64
go build %GOFLAGS% -o %BIN_DIR%\%APP%-windows-amd64.exe .\cmd\deepapps
set GOOS=darwin
set GOARCH=arm64
go build %GOFLAGS% -o %BIN_DIR%\%APP%-darwin-arm64 .\cmd\deepapps
goto end

:end
endlocal
