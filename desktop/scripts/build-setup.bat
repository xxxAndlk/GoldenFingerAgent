@echo off
rem 金手指管家 桌面版 安装包构建脚本（绿色目录 + NSIS 安装向导）
cd /d "%~dp0..\.."

echo [1/2] 构建绿色目录（pack-win.js）...
cd desktop
node scripts/pack-win.js
if errorlevel 1 (
  echo [错误] 绿色目录构建失败
  exit /b 1
)

echo [2/2] 编译 NSIS 安装向导...
"C:\Program Files (x86)\NSIS\makensis.exe" scripts\nsis-installer.nsi
if errorlevel 1 (
  echo [错误] 安装包编译失败
  exit /b 1
)

echo.
echo 完成：desktop\dist\GoldenFinger-Setup.exe
