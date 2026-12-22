; Built by the workflows with:
;   ISCC /DAppVersion=1.4.0 /DDist=<folder with amd64\ and 386\> installer\partition-manual.iss
#ifndef AppVersion
  #define AppVersion "0.0.0"
#endif
#ifndef Dist
  #define Dist "..\dist"
#endif

[Setup]
AppId={{6B0C2B0E-3A3E-4B52-9F0B-6D3B0C5B7A41}
AppName=Partition Manual
AppVersion={#AppVersion}
AppVerName=Partition Manual {#AppVersion}
AppPublisher=Partition Manual
AppPublisherURL=https://github.com/vhd-kilim/Partition_Manual
DefaultDirName={autopf}\Partition Manual
DefaultGroupName=Partition Manual
DisableProgramGroupPage=yes
DisableDirPage=yes
UsePreviousAppDir=no
PrivilegesRequired=admin
MinVersion=10.0
ArchitecturesInstallIn64BitMode=x64compatible
OutputBaseFilename=PartitionManual-Setup-v{#AppVersion}
SetupIconFile=..\cmd\partition-manual\res\icon.ico
UninstallDisplayIcon={app}\PartitionManual.exe
UninstallDisplayName=Partition Manual
WizardStyle=modern
Compression=lzma2
SolidCompression=yes
CloseApplications=yes
RestartApplications=no

[Languages]
Name: "en"; MessagesFile: "compiler:Default.isl"
Name: "pt"; MessagesFile: "compiler:Languages\BrazilianPortuguese.isl"

[Tasks]
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; GroupDescription: "{cm:AdditionalIcons}"

[Files]
Source: "{#Dist}\amd64\PartitionManual.exe"; DestDir: "{app}"; Flags: ignoreversion; Check: IsX64Compatible
Source: "{#Dist}\386\PartitionManual.exe"; DestDir: "{app}"; Flags: ignoreversion; Check: not IsX64Compatible

[Icons]
Name: "{autoprograms}\Partition Manual"; Filename: "{app}\PartitionManual.exe"
Name: "{autodesktop}\Partition Manual"; Filename: "{app}\PartitionManual.exe"; Tasks: desktopicon

[Run]
; Also after a silent installation: that is how the program updates itself.
Filename: "{app}\PartitionManual.exe"; Description: "{cm:LaunchProgram,Partition Manual}"; Flags: nowait postinstall runascurrentuser

[UninstallDelete]
Type: filesandordirs; Name: "{app}\Update"
