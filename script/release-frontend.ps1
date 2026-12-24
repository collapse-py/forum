<#
.SYNOPSIS
    自動遞增前台版本號、commit、建立 frontend-v* 標籤並推送，觸發 GitHub Release。

.DESCRIPTION
    Android App 的前台 HTML/JS/CSS 更新走 GitHub Release 的 frontend-dist.zip
    （見 docs/ANDROID_UPDATE.md）。這個流程有三個地方必須一致：

      1. frontend/package.json 的 version
      2. frontend/package-lock.json 的版本（根層與 packages[""] 兩處）
      3. git 標籤 frontend-v<版本>

    手動改很容易只改到第 1 項，或改了版本卻忘了打標籤，症狀是 CI 檢查失敗、
    或 App 端永遠比不到新版本。這支腳本把四件事一次做完：

      改版號 → commit → 建立 annotated 標籤 → 推送分支與標籤

    推送標籤後 .github/workflows/frontend-release.yml 會建置 frontend/dist、
    打包成 frontend-dist.zip 並建立 GitHub Release；App 下次啟動時查到
    版本比目前新才會下載，沒新版就繼續用本機快取。

    為什麼預設要求工作樹乾淨
    ------------------------
    Release 建置的是「標籤指向的那個 commit」。如果工作樹還有其他未提交的
    修改，它們不會進到 Release，症狀是「明明改了卻沒生效」。所以預設遇到
    其他變更就停下來，請先 commit（或 stash）再執行；真的確定要這樣發才加
    -AllowDirty。

    為什麼只改前台版本，不動 Android 的 versionCode / versionName
    ---------------------------------------------------------------
    那是原生殼（APK）的版本，只有重新發 APK 時才需要動；前台 OTA 只看
    frontend/package.json 的 version。

.PARAMETER Part
    要遞增哪一段：patch（預設，1.1.0 → 1.1.1）、minor（1.1.0 → 1.2.0）、
    major（1.1.0 → 2.0.0）。

.PARAMETER DryRun
    只計算並印出新版本，不改任何檔案、不 commit、不建標籤、不推送。

.PARAMETER Message
    commit 訊息。預設 "chore(frontend): 發佈前台 v<新版本>"。

.PARAMETER NoPush
    改檔、commit、建立標籤，但不推送。適合想先檢查再自己 push 的情況；
    沒有推送標籤就不會觸發 Release。

.PARAMETER AllowDirty
    工作樹有其他未提交變更時仍然繼續（那些變更不會被包含在這次 Release）。

.EXAMPLE
    ./script/release-frontend.ps1 -DryRun
    先看 patch 會把 1.1.0 變成什麼，不改任何東西。

.EXAMPLE
    ./script/release-frontend.ps1
    遞增 patch、commit、建立 frontend-v1.1.1 標籤並推送，觸發 Release。

.EXAMPLE
    ./script/release-frontend.ps1 -Part minor -Message "feat: 新版首頁"
    遞增 minor，並使用自訂 commit 訊息。
#>
# 本檔案必須以「UTF-8 with BOM」儲存：Windows PowerShell 5.1 讀沒有 BOM 的
# UTF-8 腳本時會用系統 ANSI 碼頁解碼，中文註解與字串會變亂碼並造成語法錯誤。
# 編輯器若把開頭的 BOM 去掉，請存回去。
[CmdletBinding()]
param(
    [ValidateSet('patch', 'minor', 'major')]
    [string]$Part = 'patch',

    [switch]$DryRun,

    [string]$Message,

    [switch]$NoPush,

    [switch]$AllowDirty
)

$ErrorActionPreference = 'Stop'

# 與 Android FrontendUpdater 的下載來源一致（見 docs/ANDROID_UPDATE.md）。
$GitHubRepo = 'collapse-py/forum'

$repoRoot = Split-Path -Parent $PSScriptRoot
$packageJsonPath = Join-Path $repoRoot 'frontend\package.json'
$packageLockPath = Join-Path $repoRoot 'frontend\package-lock.json'
$utf8NoBom = New-Object System.Text.UTF8Encoding($false)

function Invoke-Git {
    param([Parameter(Mandatory = $true)][string[]]$Arguments)

    # git 的進度與錯誤都寫在 stderr。Windows PowerShell 5.1 在
    # $ErrorActionPreference = 'Stop' 下把 2>&1 的 stderr 當成終止錯誤，
    # 因此這裡暫時放寬，改由 $LASTEXITCODE 判斷成敗。
    $previous = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $output = & git -C $repoRoot @Arguments 2>&1
        $exitCode = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $previous
    }
    $lines = @($output | Where-Object { $null -ne $_ } | ForEach-Object { $_.ToString() })
    if ($exitCode -ne 0) {
        throw "git $($Arguments -join ' ') 失敗（exit $exitCode）：`n$($lines -join "`n")"
    }
    return $lines
}

function Get-VersionFromText {
    param(
        [string]$Text,
        [string]$Pattern,
        [string]$Label
    )
    $match = [regex]::Match($Text, $Pattern)
    if (-not $match.Success) {
        throw "$Label 找不到版本欄位，無法自動遞增。"
    }
    return $match.Groups[2].Value
}

function Set-VersionInText {
    param(
        [string]$Text,
        [string]$Pattern,
        [string]$NewVersion,
        [string]$Label
    )
    $match = [regex]::Match($Text, $Pattern)
    if (-not $match.Success) {
        throw "$Label 找不到版本欄位，無法自動遞增。"
    }
    # 只換掉版本值本身，其餘位元組（縮排、CRLF、key 順序）原樣保留。
    return $Text.Substring(0, $match.Index) +
        $match.Groups[1].Value + $NewVersion + $match.Groups[3].Value +
        $Text.Substring($match.Index + $match.Length)
}

# ---------------------------------------------------------------------------
# 讀取目前版本
# ---------------------------------------------------------------------------

if (-not (Test-Path -LiteralPath $packageJsonPath)) {
    throw "找不到 $packageJsonPath"
}
if (-not (Test-Path -LiteralPath $packageLockPath)) {
    throw "找不到 $packageLockPath"
}

# package.json 的第一個 "version" 就是頂層版本（它排在 dependencies 之前）。
$topVersionPattern = '("version"\s*:\s*")([^"]+)(")'
# package-lock 的 packages[""] 是根套件自己，裡面第一個 "version" 就是它。
$lockRootPackagePattern = '(?s)("packages"\s*:\s*\{\s*""\s*:\s*\{.*?"version"\s*:\s*")([^"]+)(")'

$packageText = [IO.File]::ReadAllText($packageJsonPath, [Text.Encoding]::UTF8)
$lockText = [IO.File]::ReadAllText($packageLockPath, [Text.Encoding]::UTF8)

$currentVersion = Get-VersionFromText -Text $packageText -Pattern $topVersionPattern -Label 'frontend/package.json'
if ($currentVersion -notmatch '^(\d+)\.(\d+)\.(\d+)$') {
    throw "frontend/package.json 的版本 '$currentVersion' 不是 X.Y.Z 格式，無法自動遞增。"
}
$major = [int]$Matches[1]
$minor = [int]$Matches[2]
$patch = [int]$Matches[3]

switch ($Part) {
    'major' { $major++; $minor = 0; $patch = 0 }
    'minor' { $minor++; $patch = 0 }
    'patch' { $patch++ }
}
$newVersion = "$major.$minor.$patch"
$tag = "frontend-v$newVersion"

# package-lock 的兩個版本欄位必須跟 package.json 一致，否則 npm ci 會抱怨
# 或 lock 內的根版本與實際發佈版本不同步。
$lockTopVersion = Get-VersionFromText -Text $lockText -Pattern $topVersionPattern -Label 'frontend/package-lock.json'
$lockRootVersion = Get-VersionFromText -Text $lockText -Pattern $lockRootPackagePattern -Label 'frontend/package-lock.json 的 packages[""]'
if ($lockTopVersion -ne $currentVersion -or $lockRootVersion -ne $currentVersion) {
    Write-Warning "package-lock.json 的版本（$lockTopVersion / $lockRootVersion）與 package.json（$currentVersion）不一致，這次會一併校正為 $newVersion。"
}

Write-Host "前台版本：$currentVersion -> $newVersion（$Part）"
Write-Host "標籤：    $tag"

if ($DryRun) {
    Write-Host ''
    Write-Host '-DryRun：沒有修改任何檔案，也沒有 commit、標籤或推送。'
    return
}

# ---------------------------------------------------------------------------
# 前置檢查：在改任何檔案之前先確認可以安全發佈
# ---------------------------------------------------------------------------

$inside = @(Invoke-Git @('rev-parse', '--is-inside-work-tree'))
if ($inside.Count -eq 0 -or $inside[0] -ne 'true') {
    throw "$repoRoot 不是 git 工作目錄。"
}

$branchLines = @(Invoke-Git @('rev-parse', '--abbrev-ref', 'HEAD'))
$branch = $branchLines[0]
if ([string]::IsNullOrWhiteSpace($branch) -or $branch -eq 'HEAD') {
    throw '目前是 detached HEAD，請先切到要發佈的分支（例如 main）再執行。'
}

$existingTag = @(Invoke-Git @('tag', '--list', $tag))
if ($existingTag.Count -gt 0) {
    throw "本機已經有標籤 $tag。版本號只能往前遞增，請確認 frontend/package.json 是否已被改過。"
}
$remoteTag = @(Invoke-Git @('ls-remote', '--tags', 'origin', "refs/tags/$tag"))
if ($remoteTag.Count -gt 0) {
    throw "遠端 origin 已經有標籤 $tag。請先確認是否已發佈過，避免重複發佈。"
}

# 腳本自己若尚未被 commit（第一次使用時很常見）不算髒污；其他任何變更都算。
$selfPath = $PSCommandPath
if ($selfPath) {
    $selfFull = [IO.Path]::GetFullPath($selfPath)
    $rootFull = [IO.Path]::GetFullPath($repoRoot).TrimEnd('\') + '\'
    if ($selfFull.StartsWith($rootFull, [StringComparison]::OrdinalIgnoreCase)) {
        $selfRelative = $selfFull.Substring($rootFull.Length).Replace('\', '/')
    }
}
$dirty = @(
    Invoke-Git @('status', '--porcelain') | Where-Object {
        if (-not $selfRelative) { return $true }
        # porcelain 格式：XY<空白>路徑，路徑可能含 rename 的 "old -> new"。
        $path = $_.Substring(3).Trim('"')
        return ($path -ne $selfRelative)
    }
)
if ($dirty.Count -gt 0 -and -not $AllowDirty) {
    throw @"
工作樹還有其他未提交的變更，Release 會少了這些修改：
$($dirty -join "`n")

請先 commit（或 git stash）再執行，或加 -AllowDirty 明確表示只發目前已提交的內容。
"@
}

# ---------------------------------------------------------------------------
# 改版號（package.json 與 package-lock.json）
# ---------------------------------------------------------------------------

$newPackageText = Set-VersionInText -Text $packageText -Pattern $topVersionPattern -NewVersion $newVersion -Label 'frontend/package.json'
$newLockText = Set-VersionInText -Text $lockText -Pattern $topVersionPattern -NewVersion $newVersion -Label 'frontend/package-lock.json'
$newLockText = Set-VersionInText -Text $newLockText -Pattern $lockRootPackagePattern -NewVersion $newVersion -Label 'frontend/package-lock.json 的 packages[""]'

$committed = $false
try {
    [IO.File]::WriteAllText($packageJsonPath, $newPackageText, $utf8NoBom)
    [IO.File]::WriteAllText($packageLockPath, $newLockText, $utf8NoBom)

    # 寫回後立刻讀檔驗證，避免格式意外造成版本沒改到。
    $verifyPackage = [IO.File]::ReadAllText($packageJsonPath, [Text.Encoding]::UTF8)
    $verifyLock = [IO.File]::ReadAllText($packageLockPath, [Text.Encoding]::UTF8)
    $gotPackage = Get-VersionFromText -Text $verifyPackage -Pattern $topVersionPattern -Label 'frontend/package.json'
    $gotLockTop = Get-VersionFromText -Text $verifyLock -Pattern $topVersionPattern -Label 'frontend/package-lock.json'
    $gotLockRoot = Get-VersionFromText -Text $verifyLock -Pattern $lockRootPackagePattern -Label 'frontend/package-lock.json 的 packages[""]'
    if ($gotPackage -ne $newVersion -or $gotLockTop -ne $newVersion -or $gotLockRoot -ne $newVersion) {
        throw "版本寫回驗證失敗：package.json=$gotPackage、lock 根層=$gotLockTop、lock 根套件=$gotLockRoot，預期都是 $newVersion。"
    }

    if (-not $Message) {
        $Message = "chore(frontend): 發佈前台 v$newVersion"
    }

    Invoke-Git @('add', '--', 'frontend/package.json', 'frontend/package-lock.json') | Out-Null
    Invoke-Git @('commit', '-m', $Message, '--', 'frontend/package.json', 'frontend/package-lock.json') | Out-Null
    $committed = $true
    Invoke-Git @('tag', '-a', $tag, '-m', "Frontend v$newVersion") | Out-Null
} catch {
    if (-not $committed) {
        # 還沒 commit 成功就把兩個檔案還原，不留下改到一半的版本號。
        # 一定要指定 HEAD：前面的 git add 已經把新版本放進 index，
        # 只寫 checkout -- 會從 index 還原成「還是改過的版本」。
        try {
            & git -C $repoRoot checkout HEAD -- frontend/package.json frontend/package-lock.json 2>$null | Out-Null
        } catch {
            # 還原失敗不覆蓋原始錯誤。
        }
    }
    throw
}

Write-Host "已 commit：$Message"
Write-Host "已建立標籤：$tag"

if ($NoPush) {
    Write-Host ''
    Write-Host '-NoPush：尚未推送。推送後才會觸發 GitHub Release：'
    Write-Host "  git push origin $branch"
    Write-Host "  git push origin $tag"
    return
}

Invoke-Git @('push', 'origin', $branch) | Out-Null
Invoke-Git @('push', 'origin', $tag) | Out-Null

Write-Host ''
Write-Host "已推送 $branch 與 $tag，GitHub Actions 會建置並建立 Release："
Write-Host "  https://github.com/$GitHubRepo/releases/tag/$tag"
Write-Host "查看建置進度：gh run watch -R $GitHubRepo"
Write-Host 'App 下次啟動時查到新版本才會背景下載 frontend-dist.zip，沒新版就繼續用本機快取。'
