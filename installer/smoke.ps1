# Installs the program, checks that it opens its own window, takes a picture of it and uninstalls.
$ErrorActionPreference = 'Stop'
New-Item shots -ItemType Directory -Force | Out-Null
Add-Type -AssemblyName System.Windows.Forms, System.Drawing
Add-Type @'
using System; using System.Runtime.InteropServices; using System.Text; using System.Collections.Generic;
public static class W {
  delegate bool P(IntPtr h, IntPtr l);
  [DllImport("user32.dll")] static extern bool EnumWindows(P p, IntPtr l);
  [DllImport("user32.dll")] static extern bool EnumChildWindows(IntPtr h, P p, IntPtr l);
  [DllImport("user32.dll")] static extern bool IsWindowVisible(IntPtr h);
  [DllImport("user32.dll", CharSet=CharSet.Unicode)] static extern int GetWindowText(IntPtr h, StringBuilder s, int n);
  [DllImport("user32.dll", CharSet=CharSet.Unicode)] static extern int GetClassName(IntPtr h, StringBuilder s, int n);
  [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr h);
  [DllImport("user32.dll")] public static extern bool PostMessage(IntPtr h, uint m, IntPtr w, IntPtr l);
  static string D(IntPtr h) { var t=new StringBuilder(200); var c=new StringBuilder(200); GetWindowText(h,t,200); GetClassName(h,c,200); return h.ToInt64()+"|"+c+"|"+t; }
  public static List<string> Top() { var o=new List<string>(); EnumWindows((h,l)=>{ if(IsWindowVisible(h)) o.Add(D(h)); return true; }, IntPtr.Zero); return o; }
  public static List<string> Children(long p) { var o=new List<string>(); EnumChildWindows(new IntPtr(p),(h,l)=>{ o.Add(D(h)); return true; }, IntPtr.Zero); return o; }
}
'@
function Shot($name) {
  $b = [System.Windows.Forms.Screen]::PrimaryScreen.Bounds
  $bmp = New-Object System.Drawing.Bitmap $b.Width, $b.Height
  $g = [System.Drawing.Graphics]::FromImage($bmp)
  $g.CopyFromScreen($b.Location, [System.Drawing.Point]::Empty, $b.Size)
  $bmp.Save("$PWD\shots\$name.png")
  $m = New-Object System.IO.MemoryStream
  $bmp.Save($m, [System.Drawing.Imaging.ImageFormat]::Jpeg)
  "JPEG:" + [Convert]::ToBase64String($m.ToArray()) | Out-Host
}
$consoles = @([W]::Top() | Where-Object { $_ -match '\|(ConsoleWindowClass|CASCADIA_HOSTING_WINDOW_CLASS)\|' }).Count

$setup = (Get-ChildItem installer\Output\*.exe)[0].FullName
# Silent, as when the program updates itself: it must open again at the end.
$p = Start-Process $setup '/VERYSILENT /NORESTART /LOG=shots\setup.log' -PassThru
if (-not $p.WaitForExit(120000)) { throw 'the installer hung' }
if ($p.ExitCode) { throw "installer: $($p.ExitCode)" }
$exe = "$env:ProgramFiles\Partition Manual\PartitionManual.exe"
if (-not (Test-Path $exe)) { throw 'not installed' }

$win = $null
foreach ($i in 1..60) {
  $win = [W]::Top() | Where-Object { $_ -match '\|Partition Manual' } | Select-Object -First 1
  if ($win) { break }
  Start-Sleep 1
}
[W]::Top()
if (-not $win) { Shot 'sem-janela'; throw 'the window did not open' }
$h = [long]($win -split '\|')[0]
[W]::SetForegroundWindow([IntPtr]$h) | Out-Null
Start-Sleep 12
Shot 'janela'
$kids = [W]::Children($h)
$kids
if (-not ($kids -match 'Chrome_WidgetWin')) { throw 'the interface is not inside the window' }
if (@([W]::Top() | Where-Object { $_ -match '\|(ConsoleWindowClass|CASCADIA_HOSTING_WINDOW_CLASS)\|' }).Count -gt $consoles) { throw 'a console window is showing' }

# A second start only brings the first window forward.
Start-Process $exe
Start-Sleep 5
if (@(Get-Process PartitionManual).Count -ne 1) { throw 'two copies are running' }

[W]::PostMessage([IntPtr]$h, 0x10, [IntPtr]::Zero, [IntPtr]::Zero) | Out-Null
foreach ($i in 1..15) { if (-not (Get-Process PartitionManual -ErrorAction SilentlyContinue)) { break }; Start-Sleep 1 }
if (Get-Process PartitionManual -ErrorAction SilentlyContinue) { throw 'still running after closing the window' }

$u = Start-Process "$env:ProgramFiles\Partition Manual\unins000.exe" '/VERYSILENT /NORESTART' -PassThru -Wait
Start-Sleep 3
if (Test-Path $exe) { throw 'still there after uninstalling' }
'ok'
