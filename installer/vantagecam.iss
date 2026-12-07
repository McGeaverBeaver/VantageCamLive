; VantageCam Live for Windows - Inno Setup script.
;
; Built by .github/workflows/windows-build.yml, which puts these files in
; ..\dist before running ISCC:
;   vantagecam.exe       console build: CLI and the Windows service
;   vantagecam-app.exe   windowless build: app window and tray icon
;   ffmpeg.exe, ffprobe.exe, mediamtx.exe, MicrosoftEdgeWebview2Setup.exe
;   licenses\*           third-party license texts
;
; ISCC /DAppVersion=1.2.3 installer\vantagecam.iss

#ifndef AppVersion
  #define AppVersion "0.0.0-dev"
#endif

[Setup]
AppId={{6B1E3C1A-7C55-4F0B-9C77-5E1A0D4C2B91}
AppName=VantageCam Live
AppVersion={#AppVersion}
AppVerName=VantageCam Live {#AppVersion}
AppPublisher=Cook's Bay Labs
AppPublisherURL=https://cooksbaylabs.dev
AppCopyright=Copyright (c) 2025 Cook's Bay Labs
AppSupportURL=https://github.com/McGeaverBeaver/VantageCamLive/issues
DefaultDirName={autopf}\VantageCam Live
DefaultGroupName=VantageCam Live
DisableProgramGroupPage=yes
PrivilegesRequired=admin
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
MinVersion=10.0
SetupIconFile=vantagecam.ico
UninstallDisplayIcon={app}\vantagecam-app.exe
WizardStyle=modern
Compression=lzma2/max
SolidCompression=yes
OutputDir=..\dist
OutputBaseFilename=VantageCamLive-Setup-{#AppVersion}
LicenseFile=..\LICENSE
CloseApplications=no
SourceDir=.

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "Create a desktop shortcut"; GroupDescription: "Shortcuts:"
Name: "tray"; Description: "Show the tray icon when I sign in to Windows"; GroupDescription: "Shortcuts:"

[Dirs]
; Settings, secrets, logs and state. Kept on uninstall unless the user says
; otherwise (see the code below). The access list is set in [Run].
Name: "{commonappdata}\VantageCamLive"; Flags: uninsneveruninstall

[Files]
Source: "..\dist\vantagecam.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\dist\vantagecam-app.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\dist\ffmpeg.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\dist\ffprobe.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\dist\mediamtx.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\dist\licenses\*"; DestDir: "{app}\licenses"; Flags: ignoreversion recursesubdirs
Source: "..\LICENSE"; DestDir: "{app}\licenses"; DestName: "VantageCamLive-LICENSE.txt"; Flags: ignoreversion
Source: "THIRD_PARTY.txt"; DestDir: "{app}\licenses"; Flags: ignoreversion
Source: "..\dist\MicrosoftEdgeWebview2Setup.exe"; DestDir: "{tmp}"; Flags: deleteafterinstall; Check: NeedsWebView2

[Icons]
Name: "{group}\VantageCam Live"; Filename: "{app}\vantagecam-app.exe"; Parameters: "window"
Name: "{group}\VantageCam Live setup wizard"; Filename: "{app}\vantagecam-app.exe"; Parameters: "window setup"
Name: "{group}\VantageCam Live data folder"; Filename: "{commonappdata}\VantageCamLive"
Name: "{group}\VantageCam Live help and guides"; Filename: "https://github.com/McGeaverBeaver/VantageCamLive/blob/main/docs/windows.md"
Name: "{group}\Uninstall VantageCam Live"; Filename: "{uninstallexe}"
Name: "{autodesktop}\VantageCam Live"; Filename: "{app}\vantagecam-app.exe"; Parameters: "window"; Tasks: desktopicon
Name: "{commonstartup}\VantageCam Live tray"; Filename: "{app}\vantagecam-app.exe"; Parameters: "tray"; Tasks: tray

[Run]
; WebView2 runtime for the app window (Windows 11 has it; some Windows 10 PCs do not).
Filename: "{tmp}\MicrosoftEdgeWebview2Setup.exe"; Parameters: "/silent /install"; StatusMsg: "Installing the Microsoft Edge WebView2 Runtime..."; Flags: waituntilterminated; Check: NeedsWebView2
; Data folder: SYSTEM and Administrators full control, ordinary users read
; only (settings and logs). secrets.json gets its own stricter list from the program.
Filename: "{sys}\icacls.exe"; Parameters: """{commonappdata}\VantageCamLive"" /inheritance:r /grant:r *S-1-5-18:(OI)(CI)F *S-1-5-32-544:(OI)(CI)F *S-1-5-32-545:(OI)(CI)RX"; StatusMsg: "Protecting the data folder..."; Flags: runhidden waituntilterminated
Filename: "{app}\vantagecam.exe"; Parameters: "service install"; StatusMsg: "Installing the VantageCam Live service..."; Flags: runhidden waituntilterminated
Filename: "{app}\vantagecam.exe"; Parameters: "firewall apply {code:FirewallMode}"; StatusMsg: "Updating firewall rules..."; Flags: runhidden waituntilterminated
Filename: "{app}\vantagecam.exe"; Parameters: "service start"; StatusMsg: "Starting VantageCam Live..."; Flags: runhidden waituntilterminated
Filename: "{app}\vantagecam-app.exe"; Parameters: "tray"; Flags: nowait runasoriginaluser; Tasks: tray
Filename: "{app}\vantagecam-app.exe"; Parameters: "{code:FirstPage}"; Description: "Open VantageCam Live"; Flags: postinstall nowait runasoriginaluser skipifsilent

[UninstallRun]
Filename: "{sys}\taskkill.exe"; Parameters: "/F /IM vantagecam-app.exe"; Flags: runhidden; RunOnceId: "KillApp"
Filename: "{app}\vantagecam.exe"; Parameters: "service uninstall"; Flags: runhidden waituntilterminated; RunOnceId: "RemoveService"
Filename: "{app}\vantagecam.exe"; Parameters: "firewall remove"; Flags: runhidden waituntilterminated; RunOnceId: "RemoveFirewall"

[Code]
const
  WebView2Key = 'SOFTWARE\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}';

function WebView2Version(): String;
var
  v: String;
begin
  Result := '';
  if RegQueryStringValue(HKLM32, WebView2Key, 'pv', v) and (v <> '') and (v <> '0.0.0.0') then
    Result := v
  else if RegQueryStringValue(HKLM64, WebView2Key, 'pv', v) and (v <> '') and (v <> '0.0.0.0') then
    Result := v
  else if RegQueryStringValue(HKCU, WebView2Key, 'pv', v) and (v <> '') and (v <> '0.0.0.0') then
    Result := v;
end;

function NeedsWebView2(): Boolean;
begin
  Result := WebView2Version() = '';
end;

function DataDir(): String;
begin
  Result := ExpandConstant('{commonappdata}\VantageCamLive');
end;

// A first install opens the setup wizard; an upgrade opens the admin page.
function FirstPage(Param: String): String;
begin
  if FileExists(DataDir() + '\setup_state.json') then
    Result := 'window'
  else
    Result := 'window setup';
end;

// Keep the firewall choice made in the setup wizard across upgrades.
function FirewallMode(Param: String): String;
var
  lines: TArrayOfString;
  i: Integer;
  line: String;
begin
  Result := 'local';
  if LoadStringsFromFile(DataDir() + '\settings.env', lines) then
    for i := 0 to GetArrayLength(lines) - 1 do
    begin
      line := Trim(lines[i]);
      if Pos('FIREWALL_MODE=', line) = 1 then
      begin
        line := Copy(line, 15, Length(line));
        if (line = 'lan') or (line = 'internet') then
          Result := line;
      end;
    end;
end;

// Stop the running service and app before files are replaced.
function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  code: Integer;
begin
  Result := '';
  Exec(ExpandConstant('{sys}\taskkill.exe'), '/F /IM vantagecam-app.exe', '', SW_HIDE, ewWaitUntilTerminated, code);
  if FileExists(ExpandConstant('{app}\vantagecam.exe')) then
    Exec(ExpandConstant('{app}\vantagecam.exe'), 'service stop', '', SW_HIDE, ewWaitUntilTerminated, code)
  else
    Exec(ExpandConstant('{sys}\sc.exe'), 'stop VantageCamLive', '', SW_HIDE, ewWaitUntilTerminated, code);
  Sleep(1500);
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if (CurUninstallStep = usPostUninstall) and DirExists(DataDir()) and not UninstallSilent() then
    if MsgBox('Also delete your VantageCam Live settings, keys, logs and overlays in' + #13#10 +
              DataDir() + '?' + #13#10#13#10 +
              'Choose No to keep them for a later install.', mbConfirmation, MB_YESNO or MB_DEFBUTTON2) = IDYES then
      DelTree(DataDir(), True, True, True);
end;
