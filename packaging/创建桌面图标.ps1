# 在桌面放一个「MergeXFS Studio」快捷方式，双击即可打开图形界面。
# 用法：右键此文件 -> 使用 PowerShell 运行
$ErrorActionPreference = "Stop"
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$exe  = Join-Path $here "mxfs.exe"
if (-not (Test-Path $exe)) {
    $cand = @(
        (Join-Path $here "dist\mxfs-windows-amd64.exe"),
        (Join-Path $here "dist\mxfs-windows-arm64.exe")
    ) + @(Get-ChildItem -Path $here -Filter "mxfs*.exe" -ErrorAction SilentlyContinue | ForEach-Object { $_.FullName })
    $hit = $cand | Where-Object { $_ -and (Test-Path $_) } | Select-Object -First 1
    if ($hit) { $exe = $hit } else { Write-Host "没找到 mxfs*.exe，请把 exe 与这个脚本放在同一个文件夹"; Read-Host "回车退出"; exit 1 }
}
if (-not (Test-Path $exe)) { Write-Host "没找到 mxfs*.exe"; Read-Host "回车退出"; exit 1 }
$desktop = [Environment]::GetFolderPath("Desktop")
$lnkPath = Join-Path $desktop "MergeXFS Studio.lnk"
$ws = New-Object -ComObject WScript.Shell
$sc = $ws.CreateShortcut($lnkPath)
$sc.TargetPath = $exe
$sc.Arguments = "ui"
$sc.WorkingDirectory = $here
$sc.Description = "MergeXFS Studio — 跨系统文件卷图形界面"
$sc.Save()
Write-Host "已创建：$lnkPath"
Read-Host "回车退出"
