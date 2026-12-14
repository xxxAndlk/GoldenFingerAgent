; 金手指管家 桌面版安装向导（NSIS 3）
Unicode true
Name "金手指管家"
OutFile "D:\WebData\github\GoldenFingerAgent\desktop\dist\GoldenFinger-Setup.exe"
InstallDir "$LOCALAPPDATA\Programs\GoldenFinger"
InstallDirRegKey HKCU "Software\GoldenFinger" "InstallDir"
RequestExecutionLevel user
SetCompressor /SOLID lzma

!include "MUI2.nsh"
!include "FileFunc.nsh"
!include "LogicLib.nsh"

!define APP_NAME "金手指管家"
!define APP_VERSION "0.1.0"
!define UNINST_KEY "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoldenFinger"
!define REG_KEY "Software\GoldenFinger"

!define MUI_ICON "D:\WebData\github\GoldenFingerAgent\desktop\app-icon.ico"
!define MUI_UNICON "D:\WebData\github\GoldenFingerAgent\desktop\app-icon.ico"
!define MUI_ABORTWARNING
!define MUI_FINISHPAGE_RUN "$INSTDIR\GoldenFinger.exe"
!define MUI_FINISHPAGE_RUN_TEXT "立即启动金手指管家"

!insertmacro MUI_PAGE_WELCOME
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH

!insertmacro MUI_UNPAGE_WELCOME
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_UNPAGE_FINISH

!insertmacro MUI_LANGUAGE "SimpChinese"
!insertmacro MUI_LANGUAGE "English"

Section "主程序" SecMain
  ; 覆盖安装前先结束正在运行的桌面端与服务端，否则 Windows 会锁定
  ; GoldenFinger.exe / goldenfinger-server.exe，NSIS 可能静默跳过旧文件。
  nsExec::Exec 'taskkill /IM GoldenFinger.exe /F'
  nsExec::Exec 'taskkill /IM goldenfinger-server.exe /F'
  Sleep 800

  SetOutPath "$INSTDIR"
  File /r "D:\WebData\github\GoldenFingerAgent\desktop\dist\GoldenFinger-win\*.*"
  WriteUninstaller "$INSTDIR\uninstall.exe"

  WriteRegStr HKCU "${REG_KEY}" "InstallDir" "$INSTDIR"
  WriteRegStr HKCU "${REG_KEY}" "Version" "${APP_VERSION}"
  WriteRegStr HKCU "${UNINST_KEY}" "DisplayName" "${APP_NAME}"
  WriteRegStr HKCU "${UNINST_KEY}" "DisplayVersion" "${APP_VERSION}"
  WriteRegStr HKCU "${UNINST_KEY}" "Publisher" "GoldenFinger"
  WriteRegStr HKCU "${UNINST_KEY}" "DisplayIcon" "$INSTDIR\GoldenFinger.exe"
  WriteRegStr HKCU "${UNINST_KEY}" "UninstallString" '"$INSTDIR\uninstall.exe"'
  WriteRegDWORD HKCU "${UNINST_KEY}" "NoModify" 1
  WriteRegDWORD HKCU "${UNINST_KEY}" "NoRepair" 1
  WriteRegDWORD HKCU "${UNINST_KEY}" "EstimatedSize" 450000

  CreateDirectory "$SMPROGRAMS\${APP_NAME}"
  CreateShortcut "$SMPROGRAMS\${APP_NAME}\${APP_NAME}.lnk" "$INSTDIR\GoldenFinger.exe"
  CreateShortcut "$SMPROGRAMS\${APP_NAME}\卸载${APP_NAME}.lnk" "$INSTDIR\uninstall.exe"
  CreateShortcut "$DESKTOP\${APP_NAME}.lnk" "$INSTDIR\GoldenFinger.exe"
SectionEnd

Section "Uninstall"
  nsExec::Exec 'taskkill /IM GoldenFinger.exe /F'
  nsExec::Exec 'taskkill /IM goldenfinger-server.exe /F'
  Sleep 800
  Delete "$DESKTOP\${APP_NAME}.lnk"
  RMDir /r "$SMPROGRAMS\${APP_NAME}"
  DeleteRegKey HKCU "${UNINST_KEY}"
  DeleteRegKey HKCU "${REG_KEY}"
  RMDir /r "$INSTDIR"
SectionEnd
