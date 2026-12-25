# 在桌面放一个「MergeDrive Studio」快捷方式，双击即开图形界面。
# 用法：右键此文件 → 使用 PowerShell 运行
#       （若被阻止：powershell -ExecutionPolicy Bypass -File .\创建桌面图标.ps1）
$ErrorActionPreference = "Stop"
$here = Split-Path -Parent $MyInvocation.MyCommand.Path

# 优先用 GUI 版（双击不弹黑窗、带图标）：MergeDrive-Studio*.exe
$exe = $null
foreach ($n in @("MergeDrive-Studio.exe","MergeDrive-Studio-amd64.exe","MergeDrive-Studio-arm64.exe","mdrive.exe")) {
    $p = Join-Path $here $n
    if (Test-Path $p) { $exe = $p; break }
}
if (-not $exe) {
    $hit = Get-ChildItem -Path $here -Filter "MergeDrive*.exe" -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($hit) { $exe = $hit.FullName }
}
if (-not $exe) { Write-Host "没找到 MergeDrive-Studio.exe，请把 exe 和这个脚本放在同一个文件夹"; Read-Host "回车退出"; exit 1 }

$desktop = [Environment]::GetFolderPath("Desktop")
$lnkPath = Join-Path $desktop "MergeDrive Studio.lnk"
$ws = New-Object -ComObject WScript.Shell
$sc = $ws.CreateShortcut($lnkPath)
$sc.TargetPath = $exe
# GUI 版自己就会开界面，不需要参数；命令行版才要 ui
if ((Split-Path $exe -Leaf) -like "mdrive*") { $sc.Arguments = "ui" }
$sc.WorkingDirectory = $here
$sc.IconLocation = "$exe,0"
$sc.Description = "MergeDrive Studio — 跨系统文件卷图形界面"
$sc.Save()
Write-Host "已创建：$lnkPath"
Read-Host "回车退出"
