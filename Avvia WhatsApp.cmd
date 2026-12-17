@echo off
title WhatsApp Locale per Codex
"%~dp0plugins\whatsapp-locale\bin\whatsapp-locale.exe" bridge
if errorlevel 1 pause
