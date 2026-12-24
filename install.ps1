<#
.SYNOPSIS
    安裝 APK 到選定的 Android 裝置並啟動 App。

.DESCRIPTION
    adb 同時連到模擬器與實機時，不帶 -s 的 adb install 會回
    "error: more than one device/emulator"。這支腳本會列出目前 online
    的裝置讓你選，再把 -s 帶到每一條 adb 指令。

    支援三種用法：
      - 互動選擇：直接執行，列出編號後輸入數字（或貼上裝置序號）。
      - 指定裝置：-Device emulator-5554 或 -Device <序號>。
      - 非互動：-NoPrompt 時只有一台 online 裝置才會自動繼續，多台會要求
        明確指定 -Device，避免猜錯裝到別台。

.PARAMETER ApkPath
    相對於專案根目錄的 APK 路徑。

.PARAMETER Device
    要安裝的 adb 裝置序號（例如 emulator-5554）。省略時會詢問。

.PARAMETER NoPrompt
    不詢問；僅在只有一台 online 裝置時自動選它。

.EXAMPLE
    ./install.ps1

.EXAMPLE
    ./install.ps1 -Device emulator-5554

.EXAMPLE
    ./install.ps1 -Device 192.168.137.188:41731 -ApkPath frontend\android\app\build\outputs\apk\release\app-release.apk
#>
[CmdletBinding()]
param(
    [string]$ApkPath = 'frontend\android\app\build\outputs\apk\debug\app-debug.apk',

    [string]$Device,

    [switch]$NoPrompt
)

# 本檔以 UTF-8 with BOM 儲存：Windows PowerShell 5.1 讀沒有 BOM 的
# UTF-8 腳本會用系統 ANSI 碼頁解碼，中文會變亂碼並造成語法錯誤。
$ErrorActionPreference = 'Stop'

$root = Split-Path -Parent $MyInvocation.MyCommand.Path
$apk = Join-Path $root $ApkPath
if (-not (Test-Path -LiteralPath $apk -PathType Leaf)) {
    throw "APK 不存在：$apk"
}

$adb = 'C:\Program Files (x86)\Android\android-sdk\platform-tools\adb.exe'
if (-not (Test-Path -LiteralPath $adb)) {
    $adb = 'C:\Program Files\platform-tools\adb.exe'
}
if (-not (Test-Path -LiteralPath $adb)) {
    $cmd = Get-Command adb -ErrorAction SilentlyContinue
    if ($cmd) { $adb = $cmd.Source }
}
if (-not (Test-Path -LiteralPath $adb)) {
    throw '找不到 adb。請安裝 Android SDK platform-tools，或把 adb 加入 PATH。'
}

function Get-AdbDevices {
    $lines = @(& $adb devices 2>$null | ForEach-Object { $_.ToString() })
    $found = @()
    foreach ($line in $lines) {
        # adb devices 每列格式：<序號><空白><狀態>；跳過標題與空列。
        if ($line -match '^(\S+)\s+(device|recovery|sideload)\s*$') {
            $found += $Matches[1]
        }
    }
    return $found
}

function Invoke-Adb {
    param([Parameter(Mandatory = $true)][string[]]$Arguments)

    & $adb -s $Device @Arguments
    if ($LASTEXITCODE -ne 0) {
        throw "adb $($Arguments -join ' ') 失敗（exit $LASTEXITCODE）"
    }
}

function Invoke-AdbOptional {
    param([Parameter(Mandatory = $true)][string[]]$Arguments)

    & $adb -s $Device @Arguments 2>$null
    if ($LASTEXITCODE -ne 0) {
        Write-Warning "adb $($Arguments -join ' ') 未成功，繼續嘗試安裝（exit $LASTEXITCODE）。"
    }
}

$devices = @(Get-AdbDevices)
if (-not [string]::IsNullOrWhiteSpace($Device)) {
    if ($devices -notcontains $Device) {
        throw "找不到裝置 $Device。目前可用：$($devices -join ', ')"
    }
} elseif ($NoPrompt) {
    if ($devices.Count -eq 0) {
        throw '沒有已連接且可用的 Android 裝置。請先連接裝置或啟動模擬器。'
    }
    if ($devices.Count -gt 1) {
        throw "偵測到多台裝置（$($devices -join ', ')）。-NoPrompt 不會猜測，請用 -Device 指定。"
    }
    $Device = $devices[0]
} else {
    if ($devices.Count -eq 0) {
        throw '沒有已連接且可用的 Android 裝置。請先連接裝置或啟動模擬器。'
    }
    Write-Host '可用的 Android 裝置：'
    for ($index = 0; $index -lt $devices.Count; $index++) {
        Write-Host ("  [{0}] {1}" -f ($index + 1), $devices[$index])
    }
    $answer = (Read-Host '請輸入裝置編號或序號').Trim()
    if ($answer -match '^\d+$') {
        $selected = [int]$answer - 1
        if ($selected -lt 0 -or $selected -ge $devices.Count) {
            throw "編號超出範圍：$answer"
        }
        $Device = $devices[$selected]
    } elseif ($devices -contains $answer) {
        $Device = $answer
    } else {
        throw "未知的裝置：$answer"
    }
}

Write-Host "目標裝置：$Device"
Write-Host "APK：$apk"

# 有些 OEM 系統（例如小米／HyperOS）在 App 未安裝或殘留資料時，adb uninstall
# 會回 DELETE_FAILED_INTERNAL_ERROR；install -r 反而能直接覆蓋安裝，所以
# 卸載失敗不該讓整個流程停下來。
Invoke-AdbOptional @('uninstall', 'com.forum.app')
Invoke-Adb @('install', '-r', $apk)
Invoke-Adb @('shell', 'monkey', '-p', 'com.forum.app', '-c', 'android.intent.category.LAUNCHER', '1')
