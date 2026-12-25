@echo off
chcp 65001 >nul
rem ============================================================
rem  双击这个文件就能打开 MergeXFS Studio（Windows）
rem  第一次会在  %USERPROFILE%\MergeXFS\studio.mxfs  建一个 256 MiB 的新卷，
rem  之后每次都用同一个卷。
rem ============================================================
setlocal
cd /d "%~dp0"

set "EXE="
if exist "%~dp0mxfs.exe" set "EXE=%~dp0mxfs.exe"
if not defined EXE if exist "%~dp0dist\mxfs-windows-amd64.exe" set "EXE=%~dp0dist\mxfs-windows-amd64.exe"
if not defined EXE if exist "%~dp0dist\mxfs-windows-amd64" set "EXE=%~dp0dist\mxfs-windows-amd64"
rem 也接受从 Release 下载来、名字带版本或架构的 exe（mxfs-windows-amd64.exe / mxfs.exe 等）
if not defined EXE for %%f in ("%~dp0mxfs*.exe") do if not defined EXE set "EXE=%%~ff"
if not defined EXE for %%f in ("%~dp0dist\mxfs*.exe") do if not defined EXE set "EXE=%%~ff"

if not defined EXE (
  echo 没找到 mxfs.exe。请把这个 .cmd 和 mxfs.exe 放在同一个文件夹里。
  pause
  exit /b 1
)

echo 正在启动 MergeXFS Studio（浏览器会自动打开）……
echo 关闭这个窗口即停止服务。
"%EXE%" ui
if errorlevel 1 pause
